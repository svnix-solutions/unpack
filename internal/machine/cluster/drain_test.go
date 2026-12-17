package cluster

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type memDrains struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memDrains) Get(_ context.Context, key string) (store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (k *memDrains) Put(_ context.Context, key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = value
	return nil
}

func (k *memDrains) Delete(_ context.Context, key string, _ store.KeyspaceDeleteOptions) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, key)
	return nil
}

func (k *memDrains) List(_ context.Context, prefix string, _ store.KeyspaceListOptions) ([]store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var out []store.Record
	for key, v := range k.m {
		if strings.HasPrefix(key, prefix) {
			out = append(out, store.Record{Key: key, Value: v})
		}
	}
	return out, nil
}

func TestMachineDrain(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	ready := make(chan struct{})
	close(ready)
	c := NewCluster(nil, nil, nil, ready)
	c.drainStore = &memDrains{m: map[string][]byte{}}
	now := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	c.now = func() time.Time { return now }

	_, err := c.PutMachineDrain(ctx, &pb.MachineDrain{})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	d, err := c.PutMachineDrain(ctx, &pb.MachineDrain{MachineId: "m1"})
	require.NoError(t, err)
	assert.Equal(t, now, d.Since.AsTime())

	// Updating it keeps since, and the paused jobs are sorted without duplicates.
	now = now.Add(time.Hour)
	d, err = c.PutMachineDrain(ctx, &pb.MachineDrain{MachineId: "m1", PausedJobs: []string{"b", "a", "b"},
		StoppedContainers: []*pb.DrainedContainer{{ServiceId: "s", ServiceName: "db", ContainerId: "c"}}})
	require.NoError(t, err)
	assert.Equal(t, now.Add(-time.Hour), d.Since.AsTime())
	assert.Equal(t, []string{"a", "b"}, d.PausedJobs)

	_, err = c.PutMachineDrain(ctx, &pb.MachineDrain{MachineId: "m1",
		StoppedContainers: []*pb.DrainedContainer{{ServiceName: "db"}}})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))

	drains := c.machineDrains(ctx)
	require.Contains(t, drains, "m1")
	assert.Equal(t, "c", drains["m1"].StoppedContainers[0].ContainerId)

	_, err = c.RemoveMachineDrain(ctx, &pb.RemoveMachineDrainRequest{MachineId: "m1"})
	require.NoError(t, err)
	assert.Empty(t, c.machineDrains(ctx))
	_, err = c.RemoveMachineDrain(ctx, &pb.RemoveMachineDrainRequest{MachineId: "m1"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
