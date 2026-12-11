package join

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// DefaultDir is where the join service keeps its certificate and keys.
const DefaultDir = "/var/lib/unpack-join"

var (
	// ErrNotSetUp means the join service has never run on this machine: it has no certificate.
	ErrNotSetUp = errors.New("the join service isn't set up on this machine")
	// ErrNoSuchKey is returned when revoking a key that doesn't exist.
	ErrNoSuchKey = errors.New("no such key")
)

// OptionError is returned for invalid key options.
type OptionError struct{ msg string }

func (e *OptionError) Error() string { return e.msg }

// Key describes a join key. Its secret is never stored, so it can't be shown again.
type Key struct {
	ID string
	// Name is the machine name a node joining with the key gets. Empty means the node's hostname.
	Name    string
	Uses    int
	Expires time.Time
	// Machines are the IDs of the machines that joined with the key.
	Machines []string
}

// KeyOptions are the settings of a new join key.
type KeyOptions struct {
	// URL is the address nodes use to reach the join service, e.g. https://203.0.113.10:8443.
	URL  string
	Name string
	Uses int
	TTL  time.Duration
}

// SetUp reports whether the join service has run in dir, so keys can be created there.
func SetUp(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "tls.pem"))
	return err == nil
}

// ListKeys returns the keys in dir, oldest first.
func ListKeys(dir string) ([]Key, error) {
	if !SetUp(dir) {
		return nil, ErrNotSetUp
	}
	var keys []Key
	err := withKeys(dir, func(s *keyStore, _ func() error) error {
		for _, k := range s.Keys {
			keys = append(keys, k.public())
		}
		return nil
	})
	return keys, err
}

// CreateKey creates a key in dir and returns it with its join string, which can't be recovered later.
func CreateKey(dir string, o KeyOptions) (string, Key, error) {
	if !SetUp(dir) {
		return "", Key{}, ErrNotSetUp
	}
	return createKey(dir, o)
}

func createKey(dir string, o KeyOptions) (string, Key, error) {
	if o.Name != "" && !validName(o.Name) {
		return "", Key{}, &OptionError{"the machine name must be a lowercase DNS label, like node-1"}
	}
	if o.Name != "" && o.Uses != 1 {
		return "", Key{}, &OptionError{"a key with a machine name can be used only once"}
	}
	if o.Uses < 1 || o.TTL <= 0 {
		return "", Key{}, &OptionError{"uses and TTL must be positive"}
	}
	_, pin, err := certificate(dir)
	if err != nil {
		return "", Key{}, err
	}
	url := strings.TrimRight(o.URL, "/")
	if _, _, _, err := parseJoin(url + "#" + pin + ".x"); err != nil {
		return "", Key{}, &OptionError{"the URL must look like https://203.0.113.10:8443"}
	}
	var joinString string
	var key Key
	err = withKeys(dir, func(s *keyStore, save func() error) error {
		secret, k := s.create(o.Name, o.Uses, o.TTL)
		if err := save(); err != nil {
			return err
		}
		joinString, key = url+"#"+pin+"."+secret, k.public()
		return nil
	})
	return joinString, key, err
}

// RevokeKey deletes a key, so no more nodes can join with it. Machines that joined with it stay.
func RevokeKey(dir, id string) error {
	if !SetUp(dir) {
		return ErrNotSetUp
	}
	return withKeys(dir, func(s *keyStore, save func() error) error {
		n := len(s.Keys)
		s.Keys = slices.DeleteFunc(s.Keys, func(k *joinKey) bool { return k.ID == id })
		if len(s.Keys) == n {
			return ErrNoSuchKey
		}
		return save()
	})
}

func (k *joinKey) public() Key {
	machines := make([]string, 0, len(k.Nodes))
	for _, id := range k.Nodes {
		machines = append(machines, id)
	}
	slices.Sort(machines)
	return Key{ID: k.ID, Name: k.Name, Uses: k.Uses, Expires: k.Expires, Machines: machines}
}
