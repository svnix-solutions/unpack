package snapshot

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"net"
	"os"
	"path"
	"strings"
	"time"

	"github.com/pkg/sftp"
	"golang.org/x/crypto/ssh"
)

// sftpDialTimeout bounds connecting and the SSH handshake.
const sftpDialTimeout = 20 * time.Second

// sftpStore keeps snapshots in a directory on an SFTP server. It connects for each operation: snapshots are rare, and
// a long-lived connection would need keeping alive. Keys are paths under the target's directory without a leading
// slash, so they read like S3 keys.
type sftpStore struct {
	cfg *SFTPConfig
	// base is the target's directory as a key prefix, without slashes at either end.
	base string
	// absolute says the directory starts at the root, not at the user's login directory.
	absolute bool
}

func newSFTPStore(cfg *SFTPConfig) (*sftpStore, error) {
	if cfg.HostKey == "" {
		return nil, errors.New("the SFTP target has no pinned host key: add it again to pin one")
	}
	return &sftpStore{
		cfg:      cfg,
		base:     strings.Trim(path.Clean("/"+cfg.Path), "/"),
		absolute: strings.HasPrefix(cfg.Path, "/"),
	}, nil
}

func (s *sftpStore) key(p string) string {
	if s.base == "" {
		return p
	}
	return path.Join(s.base, p)
}

// remote returns the path on the server for a key.
func (s *sftpStore) remote(key string) string {
	if s.absolute {
		return "/" + key
	}
	if key == "" {
		return "."
	}
	return key
}

// sftpConn is an SFTP session and the SSH connection under it.
type sftpConn struct {
	*sftp.Client
	ssh *ssh.Client
	// stop unregisters closing the connection when the caller's context ends.
	stop func() bool
}

func (c *sftpConn) Close() error {
	c.stop()
	err := c.Client.Close()
	c.ssh.Close()
	return err
}

// dialSFTP connects with the target's credentials. hostKey checks the key the server shows.
func dialSFTP(ctx context.Context, cfg *SFTPConfig, hostKey ssh.HostKeyCallback) (*sftpConn, error) {
	var auth []ssh.AuthMethod
	if cfg.PrivateKey != "" {
		signer, err := ssh.ParsePrivateKey([]byte(cfg.PrivateKey))
		if err != nil {
			return nil, fmt.Errorf("SFTP private key: %w", err)
		}
		auth = append(auth, ssh.PublicKeys(signer))
	}
	if cfg.Password != "" {
		pw := cfg.Password
		auth = append(auth, ssh.Password(pw), ssh.KeyboardInteractive(
			func(_, _ string, questions []string, _ []bool) ([]string, error) {
				answers := make([]string, len(questions))
				for i := range answers {
					answers[i] = pw
				}
				return answers, nil
			}))
	}
	dctx, cancel := context.WithTimeout(ctx, sftpDialTimeout)
	defer cancel()
	conn, err := (&net.Dialer{}).DialContext(dctx, "tcp", cfg.addr())
	if err != nil {
		return nil, fmt.Errorf("connect to %s: %w", cfg.addr(), err)
	}
	if deadline, ok := dctx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	c, chans, reqs, err := ssh.NewClientConn(conn, cfg.addr(), &ssh.ClientConfig{
		User: cfg.User, Auth: auth, HostKeyCallback: hostKey, Timeout: sftpDialTimeout,
	})
	if err != nil {
		conn.Close()
		return nil, fmt.Errorf("SSH to %s: %w", cfg.addr(), err)
	}
	_ = conn.SetDeadline(time.Time{})
	sc := ssh.NewClient(c, chans, reqs)
	// Stop a stuck transfer when the caller gives up.
	stop := context.AfterFunc(ctx, func() { sc.Close() })
	client, err := sftp.NewClient(sc, sftp.UseConcurrentWrites(true))
	if err != nil {
		stop()
		sc.Close()
		return nil, fmt.Errorf("SFTP on %s: %w", cfg.addr(), err)
	}
	return &sftpConn{Client: client, ssh: sc, stop: stop}, nil
}

func pinnedHostKey(authorized string) (ssh.HostKeyCallback, error) {
	key, _, _, _, err := ssh.ParseAuthorizedKey([]byte(authorized))
	if err != nil {
		return nil, fmt.Errorf("pinned SFTP host key: %w", err)
	}
	return func(hostname string, remote net.Addr, k ssh.PublicKey) error {
		if !bytes.Equal(k.Marshal(), key.Marshal()) {
			return fmt.Errorf("the server's host key changed: it shows %s, the target has %s pinned. If the server "+
				"really changed, add the target again to pin the new key", ssh.FingerprintSHA256(k),
				ssh.FingerprintSHA256(key))
		}
		return nil
	}, nil
}

func (s *sftpStore) connect(ctx context.Context) (*sftpConn, error) {
	cb, err := pinnedHostKey(s.cfg.HostKey)
	if err != nil {
		return nil, err
	}
	return dialSFTP(ctx, s.cfg, cb)
}

func (s *sftpStore) put(ctx context.Context, key string, r io.Reader, _ string) error {
	c, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	dst := s.remote(key)
	if err = c.MkdirAll(path.Dir(dst)); err != nil {
		return fmt.Errorf("create %s: %w", path.Dir(dst), err)
	}
	// Write beside it and rename, so a failed upload never leaves a partial file under the snapshot's name.
	tmp := dst + ".part"
	f, err := c.Create(tmp)
	if err != nil {
		return fmt.Errorf("create %s: %w", tmp, err)
	}
	if _, err = f.ReadFrom(r); err != nil {
		f.Close()
		_ = c.Remove(tmp)
		return fmt.Errorf("upload %s: %w", dst, err)
	}
	if err = f.Close(); err != nil {
		_ = c.Remove(tmp)
		return fmt.Errorf("upload %s: %w", dst, err)
	}
	if err = c.PosixRename(tmp, dst); err != nil {
		// Without the posix-rename extension, a plain rename fails when the name is taken.
		_ = c.Remove(dst)
		if err = c.Rename(tmp, dst); err != nil {
			_ = c.Remove(tmp)
			return fmt.Errorf("rename %s: %w", tmp, err)
		}
	}
	return nil
}

// sftpFile closes the connection with the file.
type sftpFile struct {
	*sftp.File
	c *sftpConn
}

func (f *sftpFile) Close() error {
	err := f.File.Close()
	f.c.Close()
	return err
}

func (s *sftpStore) get(ctx context.Context, key string) (io.ReadCloser, error) {
	c, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	f, err := c.Open(s.remote(key))
	if err != nil {
		c.Close()
		if errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%s: %w", key, errNotFound)
		}
		return nil, fmt.Errorf("download %s: %w", key, err)
	}
	return &sftpFile{File: f, c: c}, nil
}

func (s *sftpStore) list(ctx context.Context, prefix string) ([]string, error) {
	c, err := s.connect(ctx)
	if err != nil {
		return nil, err
	}
	defer c.Close()
	// Walk from the deepest directory the prefix names.
	dir := prefix
	if i := strings.LastIndex(prefix, "/"); i >= 0 {
		dir = prefix[:i]
	} else {
		dir = ""
	}
	root := s.remote(dir)
	var keys []string
	w := c.Walk(root)
	for w.Step() {
		if err := w.Err(); err != nil {
			if w.Path() == root && (errors.Is(err, fs.ErrNotExist) || errors.Is(err, os.ErrNotExist)) {
				return nil, nil
			}
			return nil, fmt.Errorf("list %s: %w", w.Path(), err)
		}
		if w.Stat().IsDir() {
			continue
		}
		key := strings.TrimPrefix(w.Path(), "/")
		if !s.absolute {
			key = strings.TrimPrefix(key, "./")
		}
		if strings.HasPrefix(key, prefix) {
			keys = append(keys, key)
		}
	}
	return keys, nil
}

func (s *sftpStore) remove(ctx context.Context, key string) error {
	c, err := s.connect(ctx)
	if err != nil {
		return err
	}
	defer c.Close()
	if err = c.Remove(s.remote(key)); err != nil && !errors.Is(err, fs.ErrNotExist) && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete %s: %w", key, err)
	}
	return nil
}

// testSFTP connects to an SFTP target, checks its directory can be written, and returns the host key the server
// showed. If the target has a pinned key, the server must show that one.
func testSFTP(ctx context.Context, cfg *SFTPConfig) (string, error) {
	var shown ssh.PublicKey
	pinned := ssh.HostKeyCallback(nil)
	if cfg.HostKey != "" {
		var err error
		if pinned, err = pinnedHostKey(cfg.HostKey); err != nil {
			return "", err
		}
	}
	c, err := dialSFTP(ctx, cfg, func(hostname string, remote net.Addr, k ssh.PublicKey) error {
		shown = k
		if pinned != nil {
			return pinned(hostname, remote, k)
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	defer c.Close()
	st := &sftpStore{cfg: cfg, base: strings.Trim(path.Clean("/"+cfg.Path), "/"), absolute: strings.HasPrefix(cfg.Path, "/")}
	dir := st.remote(st.base)
	if err = c.MkdirAll(dir); err != nil {
		return "", fmt.Errorf("create %s on the server: %w", dir, err)
	}
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	probe := path.Join(dir, ".unpack-test-"+hex.EncodeToString(b))
	f, err := c.Create(probe)
	if err != nil {
		return "", fmt.Errorf("can't write in %s: %w", dir, err)
	}
	f.Close()
	if err = c.Remove(probe); err != nil {
		return "", fmt.Errorf("can't delete in %s: %w", dir, err)
	}
	return strings.TrimSpace(string(ssh.MarshalAuthorizedKey(shown))), nil
}
