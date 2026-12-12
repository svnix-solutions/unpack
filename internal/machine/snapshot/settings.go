package snapshot

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"filippo.io/age"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// Namespace is where the snapshot settings live in the cluster store, so every machine sees them.
const Namespace = "snapshots"

const (
	publicKeyKey  = "public_key"
	targetsPrefix = "target/"
)

// SettingsStore is the cluster store's keyspace for snapshot settings.
type SettingsStore interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Target is where snapshots are uploaded. Only S3-compatible storage for now.
type Target struct {
	Name string    `json:"name"`
	S3   *S3Config `json:"s3,omitempty"`
}

// S3Config is an S3-compatible bucket.
type S3Config struct {
	Endpoint        string `json:"endpoint"`
	Region          string `json:"region,omitempty"`
	Bucket          string `json:"bucket"`
	Prefix          string `json:"prefix,omitempty"`
	AccessKeyID     string `json:"access_key_id"`
	SecretAccessKey string `json:"secret_access_key"`
	Insecure        bool   `json:"insecure,omitempty"`
}

var targetName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_-]{0,62}$`)

// Validate checks a target before it's stored.
func (t Target) Validate() error {
	if !targetName.MatchString(t.Name) {
		return fmt.Errorf("target name %q: use letters, digits, '-' and '_', at most 63", t.Name)
	}
	if t.S3 == nil {
		return errors.New("a target needs S3 settings")
	}
	s := t.S3
	switch {
	case s.Endpoint == "":
		return errors.New("S3 endpoint is required")
	case strings.Contains(s.Endpoint, "://") || strings.Contains(s.Endpoint, "/"):
		return errors.New("S3 endpoint is a host and optional port, without a scheme or path")
	case s.Bucket == "":
		return errors.New("S3 bucket is required")
	case s.AccessKeyID == "" || s.SecretAccessKey == "":
		return errors.New("S3 access key ID and secret are required")
	}
	if strings.Contains(s.Prefix, "..") {
		return errors.New("S3 prefix must not contain '..'")
	}
	return nil
}

type settings struct {
	s SettingsStore
}

// publicKey returns the cluster's age recipient, or nil when none is set.
func (s settings) publicKey(ctx context.Context) (*age.X25519Recipient, error) {
	rec, err := s.s.Get(ctx, publicKeyKey)
	if errors.Is(err, store.ErrKeyNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	r, err := age.ParseX25519Recipient(strings.TrimSpace(string(rec.Value)))
	if err != nil {
		return nil, fmt.Errorf("stored snapshot public key: %w", err)
	}
	return r, nil
}

func (s settings) setPublicKey(ctx context.Context, key string) error {
	r, err := age.ParseX25519Recipient(strings.TrimSpace(key))
	if err != nil {
		return fmt.Errorf("public key: %w", err)
	}
	return s.s.Put(ctx, publicKeyKey, []byte(r.String()))
}

func (s settings) target(ctx context.Context, name string) (Target, error) {
	rec, err := s.s.Get(ctx, targetsPrefix+name)
	if errors.Is(err, store.ErrKeyNotFound) {
		return Target{}, fmt.Errorf("no snapshot target %q", name)
	}
	if err != nil {
		return Target{}, err
	}
	var t Target
	if err = json.Unmarshal(rec.Value, &t); err != nil {
		return Target{}, fmt.Errorf("parse target %q: %w", name, err)
	}
	return t, nil
}

func (s settings) targets(ctx context.Context) ([]Target, error) {
	recs, err := s.s.List(ctx, targetsPrefix, store.KeyspaceListOptions{})
	if err != nil {
		return nil, err
	}
	targets := make([]Target, 0, len(recs))
	for _, rec := range recs {
		var t Target
		if err = json.Unmarshal(rec.Value, &t); err != nil {
			return nil, fmt.Errorf("parse target %s: %w", rec.Key, err)
		}
		targets = append(targets, t)
	}
	return targets, nil
}

// putTarget stores a target. An empty secret keeps the one already stored under the same name.
func (s settings) putTarget(ctx context.Context, t Target) error {
	if t.S3 != nil && t.S3.SecretAccessKey == "" {
		if old, err := s.target(ctx, t.Name); err == nil && old.S3 != nil {
			t.S3.SecretAccessKey = old.S3.SecretAccessKey
		}
	}
	if err := t.Validate(); err != nil {
		return err
	}
	b, err := json.Marshal(t)
	if err != nil {
		return err
	}
	return s.s.Put(ctx, targetsPrefix+t.Name, b)
}

func (s settings) deleteTarget(ctx context.Context, name string) error {
	if _, err := s.target(ctx, name); err != nil {
		return err
	}
	return s.s.Delete(ctx, targetsPrefix+name, store.KeyspaceDeleteOptions{})
}
