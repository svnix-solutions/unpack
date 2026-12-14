// Package clusterkey holds the cluster key that seals secrets and credentials stored in the cluster store.
//
// The key is a random 32-byte AES-256 key shared by every machine in the cluster. It lives in a file in each machine's
// data directory and is never written to the cluster store. A sealed value records the ID of the key that sealed it
// and is bound to the name of the record that holds it, so a sealed value copied to another record doesn't open.
package clusterkey

import (
	"bytes"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sync"
)

const (
	// FileName is the name of the key file in the machine's data directory.
	FileName = "cluster.key"
	// sealedPrefix starts every sealed value, so sealed and plain values can be told apart during migration.
	sealedPrefix = "unpack-sealed:v1:"
	keySize      = 32
)

var (
	// ErrNoKey is returned when the machine doesn't have the cluster key yet.
	ErrNoKey = errors.New("this machine doesn't have the cluster key yet")
	// ErrNotSealed is returned by Open for a value that isn't sealed.
	ErrNotSealed = errors.New("the value is not sealed")

	idPattern = regexp.MustCompile(`^[0-9a-f]{16}$`)
)

// Key is a cluster key.
type Key struct {
	// ID identifies the key in sealed values. It is not secret.
	ID string `json:"id"`
	// Bytes is the AES-256 key.
	Bytes []byte `json:"key"`
}

// Generate returns a new random key.
func Generate() (Key, error) {
	id := make([]byte, 8)
	if _, err := rand.Read(id); err != nil {
		return Key{}, err
	}
	b := make([]byte, keySize)
	if _, err := rand.Read(b); err != nil {
		return Key{}, err
	}
	return Key{ID: hex.EncodeToString(id), Bytes: b}, nil
}

// Validate checks the key's ID and length.
func (k Key) Validate() error {
	if !idPattern.MatchString(k.ID) {
		return fmt.Errorf("invalid cluster key ID %q", k.ID)
	}
	if len(k.Bytes) != keySize {
		return fmt.Errorf("invalid cluster key: %d bytes, want %d", len(k.Bytes), keySize)
	}
	return nil
}

func (k Key) aead() (cipher.AEAD, error) {
	block, err := aes.NewCipher(k.Bytes)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}

func (k Key) additionalData(record string) []byte {
	return []byte(k.ID + "\x00" + record)
}

// Seal encrypts plaintext for the record named record. The result is printable ASCII.
func (k Key) Seal(record string, plaintext []byte) ([]byte, error) {
	aead, err := k.aead()
	if err != nil {
		return nil, err
	}
	nonce := make([]byte, aead.NonceSize())
	if _, err = rand.Read(nonce); err != nil {
		return nil, err
	}
	ct := aead.Seal(nonce, nonce, plaintext, k.additionalData(record))
	out := make([]byte, 0, len(sealedPrefix)+len(k.ID)+1+base64.RawStdEncoding.EncodedLen(len(ct)))
	out = append(out, sealedPrefix...)
	out = append(out, k.ID...)
	out = append(out, ':')
	return base64.RawStdEncoding.AppendEncode(out, ct), nil
}

// Open decrypts a value sealed for the record named record.
func (k Key) Open(record string, sealed []byte) ([]byte, error) {
	id, ct, err := parseSealed(sealed)
	if err != nil {
		return nil, err
	}
	if id != k.ID {
		return nil, fmt.Errorf("the value was sealed with cluster key %s, but this machine has key %s", id, k.ID)
	}
	aead, err := k.aead()
	if err != nil {
		return nil, err
	}
	if len(ct) < aead.NonceSize() {
		return nil, errors.New("sealed value is too short")
	}
	plain, err := aead.Open(nil, ct[:aead.NonceSize()], ct[aead.NonceSize():], k.additionalData(record))
	if err != nil {
		return nil, fmt.Errorf("open sealed value for %q: %w", record, err)
	}
	return plain, nil
}

// IsSealed reports whether value looks like a sealed value.
func IsSealed(value []byte) bool {
	return bytes.HasPrefix(value, []byte(sealedPrefix))
}

// SealedKeyID returns the ID of the key that sealed value.
func SealedKeyID(value []byte) (string, bool) {
	id, _, err := parseSealed(value)
	return id, err == nil
}

func parseSealed(value []byte) (string, []byte, error) {
	rest, ok := bytes.CutPrefix(value, []byte(sealedPrefix))
	if !ok {
		return "", nil, ErrNotSealed
	}
	id, enc, ok := bytes.Cut(rest, []byte(":"))
	if !ok || !idPattern.Match(id) {
		return "", nil, errors.New("malformed sealed value")
	}
	ct, err := base64.RawStdEncoding.DecodeString(string(enc))
	if err != nil {
		return "", nil, fmt.Errorf("malformed sealed value: %w", err)
	}
	return string(id), ct, nil
}

// Load reads the key file in dataDir. It returns ErrNoKey when the file doesn't exist.
func Load(dataDir string) (Key, error) {
	data, err := os.ReadFile(filepath.Join(dataDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return Key{}, ErrNoKey
	}
	if err != nil {
		return Key{}, fmt.Errorf("read cluster key: %w", err)
	}
	var k Key
	if err = json.Unmarshal(data, &k); err != nil {
		return Key{}, fmt.Errorf("parse cluster key file: %w", err)
	}
	if err = k.Validate(); err != nil {
		return Key{}, err
	}
	return k, nil
}

// Save writes the key file in dataDir with mode 0600, replacing it atomically.
func Save(dataDir string, k Key) error {
	if err := k.Validate(); err != nil {
		return err
	}
	data, err := json.Marshal(k)
	if err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dataDir, FileName+".tmp-*")
	if err != nil {
		return fmt.Errorf("write cluster key: %w", err)
	}
	defer os.Remove(tmp.Name())
	if err = tmp.Chmod(0o600); err == nil {
		_, err = tmp.Write(data)
	}
	if err == nil {
		err = tmp.Sync()
	}
	if cerr := tmp.Close(); err == nil {
		err = cerr
	}
	if err != nil {
		return fmt.Errorf("write cluster key: %w", err)
	}
	if err = os.Rename(tmp.Name(), filepath.Join(dataDir, FileName)); err != nil {
		return fmt.Errorf("write cluster key: %w", err)
	}
	return nil
}

// Remove deletes the key file in dataDir, if any.
func Remove(dataDir string) error {
	err := os.Remove(filepath.Join(dataDir, FileName))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Holder holds the machine's cluster key, which may arrive after the machine starts.
type Holder struct {
	mu    sync.RWMutex
	key   Key
	ok    bool
	ready chan struct{}
}

// NewHolder returns an empty holder.
func NewHolder() *Holder {
	return &Holder{ready: make(chan struct{})}
}

// Set stores the key. Only the first call has an effect.
func (h *Holder) Set(k Key) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.ok {
		return
	}
	h.key, h.ok = k, true
	close(h.ready)
}

// Reset forgets the key, for a machine that leaves its cluster.
func (h *Holder) Reset() {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.ok {
		return
	}
	h.key, h.ok = Key{}, false
	h.ready = make(chan struct{})
}

// Get returns the key, or ErrNoKey.
func (h *Holder) Get() (Key, error) {
	h.mu.RLock()
	defer h.mu.RUnlock()
	if !h.ok {
		return Key{}, ErrNoKey
	}
	return h.key, nil
}

// Ready returns a channel that is closed once the key is set.
func (h *Holder) Ready() <-chan struct{} {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.ready
}

// Seal seals plaintext with the held key.
func (h *Holder) Seal(record string, plaintext []byte) ([]byte, error) {
	k, err := h.Get()
	if err != nil {
		return nil, err
	}
	return k.Seal(record, plaintext)
}

// Open opens a sealed value with the held key. A value that isn't sealed is returned as it is, so records written
// before sealing was turned on still read.
func (h *Holder) Open(record string, value []byte) ([]byte, error) {
	if !IsSealed(value) {
		return value, nil
	}
	k, err := h.Get()
	if err != nil {
		return nil, err
	}
	return k.Open(record, value)
}
