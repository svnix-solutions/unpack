// Package storetest provides an in-memory cluster store keyspace for tests.
package storetest

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// Keyspace is an in-memory keyspace with the methods of store.Keyspace that components use.
type Keyspace struct {
	mu sync.Mutex
	m  map[string][]byte
}

// NewKeyspace returns an empty keyspace.
func NewKeyspace() *Keyspace { return &Keyspace{m: map[string][]byte{}} }

// Get returns the record at key, or store.ErrKeyNotFound.
func (k *Keyspace) Get(_ context.Context, key string) (store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: slices.Clone(v), UpdatedAt: time.Now()}, nil
}

// Put stores value at key.
func (k *Keyspace) Put(_ context.Context, key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = slices.Clone(value)
	return nil
}

// Delete deletes key, or every key starting with it with opts.Prefix.
func (k *Keyspace) Delete(_ context.Context, key string, opts store.KeyspaceDeleteOptions) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	for kk := range k.m {
		if kk == key || (opts.Prefix && strings.HasPrefix(kk, key)) {
			delete(k.m, kk)
		}
	}
	return nil
}

// List returns the records whose keys start with prefix, ordered by key.
func (k *Keyspace) List(_ context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []store.Record
	for key, v := range k.m {
		if strings.HasPrefix(key, prefix) {
			r := store.Record{Key: key, UpdatedAt: time.Now()}
			if !opts.KeysOnly {
				r.Value = slices.Clone(v)
			}
			out = append(out, r)
		}
	}
	slices.SortFunc(out, func(a, b store.Record) int { return strings.Compare(a.Key, b.Key) })
	return out, nil
}

// Raw returns the stored value at key as it is.
func (k *Keyspace) Raw(key string) ([]byte, bool) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	return slices.Clone(v), ok
}
