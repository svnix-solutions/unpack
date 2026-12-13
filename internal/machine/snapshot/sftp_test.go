package snapshot

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/pem"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/pkg/sftp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"golang.org/x/crypto/ssh"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// sftpServer is an SSH server on localhost with the SFTP subsystem, serving the real filesystem from home.
type sftpServer struct {
	addr    string
	port    int
	home    string
	hostKey ssh.Signer
	// clientKey is a private key the server accepts, in OpenSSH PEM.
	clientKey string
}

const sftpTestPassword = "test password"

func newSFTPServer(t *testing.T, hostKey ssh.Signer) *sftpServer {
	t.Helper()
	_, clientPriv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	clientSigner, err := ssh.NewSignerFromKey(clientPriv)
	require.NoError(t, err)
	block, err := ssh.MarshalPrivateKey(clientPriv, "")
	require.NoError(t, err)

	cfg := &ssh.ServerConfig{
		PasswordCallback: func(_ ssh.ConnMetadata, pw []byte) (*ssh.Permissions, error) {
			if string(pw) == sftpTestPassword {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
		PublicKeyCallback: func(_ ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
			if string(k.Marshal()) == string(clientSigner.PublicKey().Marshal()) {
				return nil, nil
			}
			return nil, os.ErrPermission
		},
	}
	cfg.AddHostKey(hostKey)
	lis, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { lis.Close() })
	home := t.TempDir()
	go func() {
		for {
			conn, err := lis.Accept()
			if err != nil {
				return
			}
			go serveSFTP(conn, cfg, home)
		}
	}()
	return &sftpServer{
		addr: lis.Addr().String(), port: lis.Addr().(*net.TCPAddr).Port, home: home, hostKey: hostKey,
		clientKey: string(pem.EncodeToMemory(block)),
	}
}

func serveSFTP(conn net.Conn, cfg *ssh.ServerConfig, home string) {
	_, chans, reqs, err := ssh.NewServerConn(conn, cfg)
	if err != nil {
		conn.Close()
		return
	}
	go ssh.DiscardRequests(reqs)
	for nc := range chans {
		if nc.ChannelType() != "session" {
			_ = nc.Reject(ssh.UnknownChannelType, "only sessions")
			continue
		}
		ch, requests, err := nc.Accept()
		if err != nil {
			continue
		}
		go func() {
			for req := range requests {
				ok := req.Type == "subsystem" && len(req.Payload) > 4 && string(req.Payload[4:]) == "sftp"
				_ = req.Reply(ok, nil)
				if ok {
					srv, err := sftp.NewServer(ch, sftp.WithServerWorkingDirectory(home))
					if err == nil {
						_ = srv.Serve()
					}
					ch.Close()
					return
				}
			}
		}()
	}
}

func newHostKey(t *testing.T) ssh.Signer {
	t.Helper()
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	require.NoError(t, err)
	s, err := ssh.NewSignerFromKey(priv)
	require.NoError(t, err)
	return s
}

func sftpTarget(srv *sftpServer, path string) *pb.SnapshotTarget {
	return &pb.SnapshotTarget{Name: "box", Kind: &pb.SnapshotTarget_Sftp{Sftp: &pb.SFTPTarget{
		Host: "127.0.0.1", Port: uint32(srv.port), User: "backup", Path: path, PrivateKey: srv.clientKey,
	}}}
}

// useSFTP makes the env's server use real SFTP targets.
func (e *env) useSFTP() {
	bucket := e.bucket
	e.srv.newStore = func(t Target) (objectStore, error) {
		if t.SFTP != nil {
			return newSFTPStore(t.SFTP)
		}
		return bucket, nil
	}
}

func TestSFTPTargetPinsTheHostKeyAndRoundTrips(t *testing.T) {
	e := newEnv(t)
	e.useSFTP()
	ctx := context.Background()
	srv := newSFTPServer(t, newHostKey(t))
	dir := filepath.Join(srv.home, "backups")

	test, err := e.client.TestTarget(ctx, sftpTarget(srv, dir))
	require.NoError(t, err)
	assert.Equal(t, ssh.FingerprintSHA256(srv.hostKey.PublicKey()), test.HostKeyFingerprint)
	assert.True(t, strings.HasPrefix(test.HostKey, "ssh-ed25519 "))

	// Added without a host key, it pins the one the server shows.
	_, err = e.client.PutTarget(ctx, sftpTarget(srv, dir))
	require.NoError(t, err)
	settings, err := e.client.GetSettings(ctx, nil)
	require.NoError(t, err)
	var box *pb.SFTPTarget
	for _, tg := range settings.Targets {
		if tg.Name == "box" {
			box = tg.GetSftp()
		}
	}
	require.NotNil(t, box)
	assert.Equal(t, test.HostKey, box.HostKey)
	assert.True(t, box.HasSecret)
	assert.Empty(t, box.PrivateKey, "the secret is never returned")

	e.docker.addVolume(t, "pgdata", map[string]string{"a.txt": "hello", "b.txt": "world"})
	m, _, err := e.snapshot(t, &pb.SnapshotRequest{Volume: "pgdata", Target: "box",
		Consistency: pb.SnapshotConsistency_LIVE})
	require.NoError(t, err)
	assert.False(t, strings.HasPrefix(m.Key, "/"), "keys have no leading slash: %s", m.Key)
	_, err = os.Stat("/" + m.Key)
	require.NoError(t, err, "the file is in the target's directory")
	_, err = os.Stat("/" + m.Key + ".part")
	assert.True(t, os.IsNotExist(err), "no partial file is left")

	list, err := e.client.ListSnapshots(ctx, &pb.ListSnapshotsRequest{Target: "box", Volume: "pgdata"})
	require.NoError(t, err)
	require.Len(t, list.Snapshots, 1)
	assert.Equal(t, m.Key, list.Snapshots[0].Key)

	res, err := e.restore(t, &pb.RestoreStart{Volume: "copy", Identity: e.key,
		Source: &pb.RestoreStart_Object{Object: &pb.SnapshotRef{Target: "box", Key: m.Key}}}, nil)
	require.NoError(t, err)
	assert.True(t, res.Created)
	assert.Equal(t, "world", readVol(t, e.docker, "copy", "b.txt"))

	_, err = e.client.DeleteSnapshot(ctx, &pb.DeleteSnapshotRequest{Snapshot: &pb.SnapshotRef{Target: "box", Key: m.Key}})
	require.NoError(t, err)
	list, err = e.client.ListSnapshots(ctx, &pb.ListSnapshotsRequest{Target: "box"})
	require.NoError(t, err)
	assert.Empty(t, list.Snapshots)

	// Saving the target again without a key or host key keeps both.
	again := sftpTarget(srv, dir)
	again.GetSftp().PrivateKey = ""
	_, err = e.client.PutTarget(ctx, again)
	require.NoError(t, err)
	_, _, err = e.snapshot(t, &pb.SnapshotRequest{Volume: "pgdata", Target: "box",
		Consistency: pb.SnapshotConsistency_LIVE})
	require.NoError(t, err)
}

func TestSFTPRefusesAChangedHostKey(t *testing.T) {
	e := newEnv(t)
	e.useSFTP()
	ctx := context.Background()
	srv := newSFTPServer(t, newHostKey(t))
	other := newHostKey(t)
	tg := sftpTarget(srv, filepath.Join(srv.home, "b"))
	tg.GetSftp().HostKey = strings.TrimSpace(string(ssh.MarshalAuthorizedKey(other.PublicKey())))
	_, err := e.client.PutTarget(ctx, tg)
	require.NoError(t, err, "a given host key is stored as it is")

	e.docker.addVolume(t, "v", map[string]string{"a": "1"})
	_, _, err = e.snapshot(t, &pb.SnapshotRequest{Volume: "v", Target: "box", Consistency: pb.SnapshotConsistency_LIVE})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "host key changed")

	_, err = e.client.TestTarget(ctx, tg)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
}

func TestSFTPPasswordAndBadCredentials(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	srv := newSFTPServer(t, newHostKey(t))
	tg := sftpTarget(srv, "rel/dir")
	tg.GetSftp().PrivateKey = ""
	tg.GetSftp().Password = sftpTestPassword
	_, err := e.client.TestTarget(ctx, tg)
	require.NoError(t, err)
	_, err = os.Stat(filepath.Join(srv.home, "rel/dir"))
	assert.NoError(t, err, "a relative path starts at the login directory")

	tg.GetSftp().Password = "wrong"
	_, err = e.client.TestTarget(ctx, tg)
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	_, err = e.client.PutTarget(ctx, tg)
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a target that can't be reached isn't stored")

	for name, change := range map[string]func(*pb.SFTPTarget){
		"no host":    func(s *pb.SFTPTarget) { s.Host = "" },
		"scheme":     func(s *pb.SFTPTarget) { s.Host = "sftp://x" },
		"no user":    func(s *pb.SFTPTarget) { s.User = "" },
		"no secret":  func(s *pb.SFTPTarget) { s.Password = "" },
		"bad key":    func(s *pb.SFTPTarget) { s.Password, s.PrivateKey = "", "not a key" },
		"dots":       func(s *pb.SFTPTarget) { s.Path = "../etc" },
		"bad pinned": func(s *pb.SFTPTarget) { s.HostKey = "nonsense" },
	} {
		bad := sftpTarget(srv, "x")
		bad.GetSftp().PrivateKey, bad.GetSftp().Password = "", sftpTestPassword
		change(bad.GetSftp())
		_, err = e.client.PutTarget(ctx, bad)
		assert.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}
}
