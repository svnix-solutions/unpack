package join

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"time"
)

// joinKey allows a limited number of nodes to join. Only its hash is stored.
type joinKey struct {
	ID      string            `json:"id"`
	Hash    string            `json:"hash"`
	Name    string            `json:"name,omitempty"`
	Uses    int               `json:"uses"`
	Expires time.Time         `json:"expires"`
	Nodes   map[string]string `json:"nodes"` // WireGuard public key -> machine ID
}

type keyStore struct{ Keys []*joinKey }

func hashKey(secret string) string {
	h := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(h[:])
}

func (s *keyStore) find(secret string) *joinKey {
	h := hashKey(secret)
	for _, k := range s.Keys {
		if k.Hash == h {
			return k
		}
	}
	return nil
}

func (s *keyStore) create(name string, uses int, ttl time.Duration) (string, *joinKey) {
	b := make([]byte, 36)
	rand.Read(b)
	secret := base64.RawURLEncoding.EncodeToString(b[:32])
	k := &joinKey{ID: hex.EncodeToString(b[32:]), Hash: hashKey(secret), Name: name, Uses: uses,
		Expires: time.Now().Add(ttl).UTC().Truncate(time.Second), Nodes: map[string]string{}}
	s.Keys = append(s.Keys, k)
	return secret, k
}

// withKeys runs fn while holding an exclusive lock shared by the service and
// the key commands. fn calls save to persist changes.
func withKeys(dir string, fn func(s *keyStore, save func() error) error) error {
	lock, err := os.OpenFile(filepath.Join(dir, "lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer lock.Close()
	if err := matchOwner(dir, lock.Name()); err != nil {
		return err
	}
	if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
		return err
	}

	path := filepath.Join(dir, "keys.json")
	var s keyStore
	b, err := os.ReadFile(path)
	if err == nil {
		err = json.Unmarshal(b, &s)
	}
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("read %s: %w", path, err)
	}
	return fn(&s, func() error {
		b, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		return writeFile(dir, path, b)
	})
}

// writeFile replaces path atomically.
func writeFile(dir, path string, b []byte) error {
	tmp := path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(b)
	if err := errors.Join(err, f.Sync(), f.Close()); err != nil {
		return err
	}
	if err := matchOwner(dir, tmp); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// matchOwner gives a file created by root to the owner of the data directory,
// so "sudo unpackd join key create" doesn't lock out the service user.
func matchOwner(dir, path string) error {
	if os.Geteuid() != 0 {
		return nil
	}
	fi, err := os.Stat(dir)
	if err != nil {
		return err
	}
	st := fi.Sys().(*syscall.Stat_t)
	return os.Lchown(path, int(st.Uid), int(st.Gid))
}
