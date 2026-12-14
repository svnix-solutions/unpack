package secrets

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/clusterkey"
	"github.com/svnix-solutions/unpack/internal/machine/sealing"
	"github.com/svnix-solutions/unpack/internal/machine/store/storetest"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

type containers struct {
	mu   sync.Mutex
	list []Container
}

func (c *containers) get(context.Context) ([]Container, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]Container(nil), c.list...), nil
}

func (c *containers) set(list ...Container) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.list = list
}

func newServer(t *testing.T, ready bool) (*Server, *storetest.Keyspace, *containers) {
	t.Helper()
	members := []sealing.Member{{ID: "a", Name: "node-a"}}
	if !ready {
		members = append(members, sealing.Member{ID: "b", Name: "node-b"})
	}
	k, err := clusterkey.Generate()
	require.NoError(t, err)
	h := clusterkey.NewHolder()
	h.Set(k)
	seal := sealing.New(h, storetest.NewKeyspace(),
		func(context.Context) ([]sealing.Member, error) { return members, nil }, func() string { return "a" })
	require.NoError(t, seal.Publish(context.Background()))

	kv := storetest.NewKeyspace()
	ctrs := &containers{}
	return NewServer(kv, seal, ctrs.get), kv, ctrs
}

func withSecrets(env map[string]string, mounts []string, refs ...api.SecretRef) api.ContainerSpec {
	c := api.ContainerSpec{Image: "nginx", SecretEnv: env, Secrets: refs}
	for _, m := range mounts {
		c.SecretMounts = append(c.SecretMounts, api.SecretMount{Secret: m})
	}
	return c
}

func TestPutListValue(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, kv, _ := newServer(t, true)

	info, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: "shop/prod/db", Value: []byte("hunter2")})
	require.NoError(t, err)
	assert.Equal(t, int64(7), info.Size)
	assert.NotEmpty(t, info.Revision)

	// The stored record is sealed.
	raw, ok := kv.Raw("value/shop/prod/db")
	require.True(t, ok)
	assert.NotContains(t, string(raw), "hunter2")

	v, rev, err := s.Value(ctx, "shop/prod/db")
	require.NoError(t, err)
	assert.Equal(t, "hunter2", string(v))
	assert.Equal(t, info.Revision, rev)

	// Replacing it changes the revision.
	info2, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: "shop/prod/db", Value: []byte("new")})
	require.NoError(t, err)
	assert.NotEqual(t, info.Revision, info2.Revision)

	list, err := s.ListSecrets(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, list.Secrets, 1)
	assert.Equal(t, "shop/prod/db", list.Secrets[0].Name)
	assert.Equal(t, int64(3), list.Secrets[0].Size)
	assert.True(t, list.Sealing.Ready)

	_, _, err = s.Value(ctx, "missing")
	assert.ErrorIs(t, err, ErrNotFound)
}

func TestPutValidation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, _ := newServer(t, true)
	for _, name := range []string{"", "/abs", "a//b", "a/../b", "-x", strings.Repeat("a", 129), "a b"} {
		_, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: name, Value: []byte("v")})
		assert.Equal(t, codes.InvalidArgument, status.Code(err), name)
	}
	_, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: "big", Value: make([]byte, api.MaxSecretSize+1)})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestPutRefusedUntilSealingReady(t *testing.T) {
	t.Parallel()
	s, _, _ := newServer(t, false)
	_, err := s.PutSecret(context.Background(), &pb.PutSecretRequest{Name: "db", Value: []byte("v")})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.ErrorContains(t, err, "node-b")
}

func TestUsersAndNeedsRedeploy(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	s, _, ctrs := newServer(t, true)

	info, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: "db", Value: []byte("v1")})
	require.NoError(t, err)
	ctrs.set(
		Container{ServiceID: "s1", ServiceName: "web", Spec: withSecrets(map[string]string{"DB": "db"}, nil,
			api.SecretRef{Name: "db", Revision: info.Revision})},
		Container{ServiceID: "s2", ServiceName: "worker", Spec: withSecrets(nil, []string{"db"},
			api.SecretRef{Name: "db", Revision: info.Revision})},
		Container{ServiceID: "s3", ServiceName: "plain", Spec: api.ContainerSpec{Image: "nginx"}},
	)

	list, err := s.ListSecrets(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	require.Len(t, list.Secrets[0].UsedBy, 2)
	for _, u := range list.Secrets[0].UsedBy {
		assert.False(t, u.NeedsRedeploy, u.ServiceName)
	}

	// A new value marks both services, until they're deployed with the new revision.
	info2, err := s.PutSecret(ctx, &pb.PutSecretRequest{Name: "db", Value: []byte("v2")})
	require.NoError(t, err)
	require.Len(t, info2.UsedBy, 2)
	assert.True(t, info2.UsedBy[0].NeedsRedeploy)
	assert.True(t, info2.UsedBy[1].NeedsRedeploy)

	ctrs.set(Container{ServiceID: "s1", ServiceName: "web", Spec: withSecrets(map[string]string{"DB": "db"}, nil,
		api.SecretRef{Name: "db", Revision: info2.Revision})},
		Container{ServiceID: "s2", ServiceName: "worker", Spec: withSecrets(nil, []string{"db"},
			api.SecretRef{Name: "db", Revision: info.Revision})})
	list, err = s.ListSecrets(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	got := map[string]bool{}
	for _, u := range list.Secrets[0].UsedBy {
		got[u.ServiceName] = u.NeedsRedeploy
	}
	assert.Equal(t, map[string]bool{"web": false, "worker": true}, got)

	// A secret in use isn't deleted without force.
	_, err = s.DeleteSecret(ctx, &pb.DeleteSecretRequest{Name: "db"})
	assert.Equal(t, codes.FailedPrecondition, status.Code(err))
	assert.ErrorContains(t, err, "web, worker")
	_, err = s.DeleteSecret(ctx, &pb.DeleteSecretRequest{Name: "db", Force: true})
	require.NoError(t, err)
	_, err = s.DeleteSecret(ctx, &pb.DeleteSecretRequest{Name: "db"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}
