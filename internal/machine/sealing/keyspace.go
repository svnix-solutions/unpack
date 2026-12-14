package sealing

import (
	"context"
	"fmt"

	"github.com/svnix-solutions/unpack/internal/clusterkey"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// Inner is the cluster store keyspace a Keyspace wraps.
type Inner interface {
	Get(ctx context.Context, key string) (store.Record, error)
	Put(ctx context.Context, key string, value []byte) error
	Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error
	List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error)
}

// Keyspace seals the values of the records that hold credentials when they're written, and opens sealed values when
// they're read. Values that aren't sealed, written before sealing was ready, are read as they are.
type Keyspace struct {
	inner     Inner
	sealer    Sealer
	namespace string
	match     func(key string) bool
}

// NewKeyspace wraps inner, the keyspace for namespace. match selects the keys whose values are sealed.
func NewKeyspace(inner Inner, sealer Sealer, namespace string, match func(key string) bool) *Keyspace {
	return &Keyspace{inner: inner, sealer: sealer, namespace: namespace, match: match}
}

func (k *Keyspace) record(key string) string {
	return k.namespace + "/" + key
}

// Get returns the record at key with its value opened.
func (k *Keyspace) Get(ctx context.Context, key string) (store.Record, error) {
	r, err := k.inner.Get(ctx, key)
	if err != nil {
		return r, err
	}
	if r.Value, err = k.sealer.Open(k.record(key), r.Value); err != nil {
		return store.Record{}, err
	}
	return r, nil
}

// Put stores value at key, sealed if the key holds credentials and sealing is ready.
func (k *Keyspace) Put(ctx context.Context, key string, value []byte) error {
	if k.match(key) {
		var err error
		if value, err = k.sealer.Seal(ctx, k.record(key), value); err != nil {
			return fmt.Errorf("seal %s: %w", key, err)
		}
	}
	return k.inner.Put(ctx, key, value)
}

// Delete deletes key.
func (k *Keyspace) Delete(ctx context.Context, key string, opts store.KeyspaceDeleteOptions) error {
	return k.inner.Delete(ctx, key, opts)
}

// List returns the records whose keys start with prefix, with their values opened.
func (k *Keyspace) List(ctx context.Context, prefix string, opts store.KeyspaceListOptions) ([]store.Record, error) {
	recs, err := k.inner.List(ctx, prefix, opts)
	if err != nil || opts.KeysOnly {
		return recs, err
	}
	for i := range recs {
		if recs[i].Value, err = k.sealer.Open(k.record(recs[i].Key), recs[i].Value); err != nil {
			return nil, err
		}
	}
	return recs, nil
}

// Migrate seals the values of matching records that were written before sealing was ready. It returns the number of
// records it sealed, and does nothing while sealing isn't ready.
func (k *Keyspace) Migrate(ctx context.Context) (int, error) {
	recs, err := k.inner.List(ctx, "", store.KeyspaceListOptions{})
	if err != nil {
		return 0, err
	}
	n := 0
	for _, r := range recs {
		if !k.match(r.Key) || clusterkey.IsSealed(r.Value) {
			continue
		}
		sealed, err := k.sealer.Seal(ctx, k.record(r.Key), r.Value)
		if err != nil {
			return n, fmt.Errorf("seal %s: %w", r.Key, err)
		}
		if !clusterkey.IsSealed(sealed) {
			// Sealing isn't ready.
			return n, nil
		}
		if err = k.inner.Put(ctx, r.Key, sealed); err != nil {
			return n, fmt.Errorf("store sealed %s: %w", r.Key, err)
		}
		n++
	}
	return n, nil
}
