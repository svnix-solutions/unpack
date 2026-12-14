package sealing

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/internal/clusterkey"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"github.com/svnix-solutions/unpack/internal/machine/store/storetest"
)

type cluster struct {
	mu      sync.Mutex
	members []Member
}

func (c *cluster) list(context.Context) ([]Member, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Member(nil), c.members...), nil
}

// newMachine returns the sealing of a machine with id in a cluster whose holder records are in kv.
func newMachine(t *testing.T, id string, kv *storetest.Keyspace, c *cluster, k *clusterkey.Key) *Sealing {
	h := clusterkey.NewHolder()
	if k != nil {
		h.Set(*k)
	}
	s := New(h, kv, c.list, func() string { return id })
	return s
}

func TestStatusWaitsForEveryMachine(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	kv := storetest.NewKeyspace()
	c := &cluster{members: []Member{{ID: "a", Name: "node-a"}, {ID: "b", Name: "node-b"}}}
	k, err := clusterkey.Generate()
	require.NoError(t, err)

	a := newMachine(t, "a", kv, c, &k)
	b := newMachine(t, "b", kv, c, nil)

	require.NoError(t, a.Publish(ctx))
	st, err := a.Status(ctx)
	require.NoError(t, err)
	assert.False(t, st.Ready)
	assert.Equal(t, []string{"node-b"}, st.Waiting)

	// Until every machine holds the key, credentials are written as they are, and secrets are refused.
	v, err := a.Seal(ctx, "r", []byte("pw"))
	require.NoError(t, err)
	assert.Equal(t, "pw", string(v))
	_, err = a.SealRequired(ctx, "r", []byte("pw"))
	assert.ErrorIs(t, err, ErrNotReady)

	// Machine b gets the key and records it.
	b.Key().Set(k)
	require.NoError(t, b.Publish(ctx))
	a.Invalidate()
	st, err = a.Status(ctx)
	require.NoError(t, err)
	assert.True(t, st.Ready)
	assert.Equal(t, k.ID, st.KeyID)

	sealed, err := a.SealRequired(ctx, "r", []byte("pw"))
	require.NoError(t, err)
	assert.True(t, clusterkey.IsSealed(sealed))
	plain, err := b.Open("r", sealed)
	require.NoError(t, err)
	assert.Equal(t, "pw", string(plain))
}

func TestStatusNotReadyWithDifferentKeys(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	kv := storetest.NewKeyspace()
	c := &cluster{members: []Member{{ID: "a", Name: "node-a"}, {ID: "b", Name: "node-b"}}}
	k1, _ := clusterkey.Generate()
	k2, _ := clusterkey.Generate()
	a := newMachine(t, "a", kv, c, &k1)
	b := newMachine(t, "b", kv, c, &k2)
	require.NoError(t, a.Publish(ctx))
	require.NoError(t, b.Publish(ctx))

	st, err := a.Status(ctx)
	require.NoError(t, err)
	assert.False(t, st.Ready)
	assert.Equal(t, []string{"node-b"}, st.Waiting)
}

func TestKeyspaceSealsAndMigrates(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	holders := storetest.NewKeyspace()
	c := &cluster{members: []Member{{ID: "a", Name: "node-a"}}}
	k, _ := clusterkey.Generate()
	s := newMachine(t, "a", holders, c, &k)

	inner := storetest.NewKeyspace()
	ks := NewKeyspace(inner, s, "alerts", func(key string) bool { return strings.HasPrefix(key, "channel/") })

	// Before this machine records its key, nothing is sealed.
	require.NoError(t, ks.Put(ctx, "channel/old", []byte(`{"password":"pw"}`)))
	require.NoError(t, ks.Put(ctx, "settings", []byte(`{"cpu":90}`)))
	raw, _ := inner.Raw("channel/old")
	assert.False(t, clusterkey.IsSealed(raw))

	require.NoError(t, s.Publish(ctx))

	// New credentials are sealed; other records aren't.
	require.NoError(t, ks.Put(ctx, "channel/new", []byte(`{"password":"pw2"}`)))
	raw, _ = inner.Raw("channel/new")
	assert.True(t, clusterkey.IsSealed(raw))

	// Reads open sealed and plain values alike.
	r, err := ks.Get(ctx, "channel/new")
	require.NoError(t, err)
	assert.Equal(t, `{"password":"pw2"}`, string(r.Value))
	recs, err := ks.List(ctx, "channel/", store.KeyspaceListOptions{})
	require.NoError(t, err)
	require.Len(t, recs, 2)
	assert.Equal(t, `{"password":"pw2"}`, string(recs[0].Value))
	assert.Equal(t, `{"password":"pw"}`, string(recs[1].Value))

	// The migration seals the old record only.
	n, err := ks.Migrate(ctx)
	require.NoError(t, err)
	assert.Equal(t, 1, n)
	raw, _ = inner.Raw("channel/old")
	assert.True(t, clusterkey.IsSealed(raw))
	raw, _ = inner.Raw("settings")
	assert.Equal(t, `{"cpu":90}`, string(raw))
	r, err = ks.Get(ctx, "channel/old")
	require.NoError(t, err)
	assert.Equal(t, `{"password":"pw"}`, string(r.Value))

	n, err = ks.Migrate(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
}

func TestMigrateWaitsForSealing(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	c := &cluster{members: []Member{{ID: "a", Name: "node-a"}, {ID: "b", Name: "node-b"}}}
	k, _ := clusterkey.Generate()
	s := newMachine(t, "a", storetest.NewKeyspace(), c, &k)
	require.NoError(t, s.Publish(ctx))

	inner := storetest.NewKeyspace()
	require.NoError(t, inner.Put(ctx, "target/s3", []byte("creds")))
	ks := NewKeyspace(inner, s, "snapshots", func(key string) bool { return strings.HasPrefix(key, "target/") })
	n, err := ks.Migrate(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	raw, _ := inner.Raw("target/s3")
	assert.Equal(t, "creds", string(raw))
}
