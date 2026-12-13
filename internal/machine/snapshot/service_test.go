package snapshot

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/errdefs"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/store"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/types/known/emptypb"
)

// memKeyspace is the cluster store, in memory.
type memKeyspace struct {
	mu sync.Mutex
	m  map[string][]byte
}

func (k *memKeyspace) Get(_ context.Context, key string) (store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	v, ok := k.m[key]
	if !ok {
		return store.Record{}, store.ErrKeyNotFound
	}
	return store.Record{Key: key, Value: v}, nil
}

func (k *memKeyspace) Put(_ context.Context, key string, value []byte) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	k.m[key] = value
	return nil
}

func (k *memKeyspace) Delete(_ context.Context, key string, _ store.KeyspaceDeleteOptions) error {
	k.mu.Lock()
	defer k.mu.Unlock()
	delete(k.m, key)
	return nil
}

func (k *memKeyspace) List(_ context.Context, prefix string, _ store.KeyspaceListOptions) ([]store.Record, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	var recs []store.Record
	for key, v := range k.m {
		if strings.HasPrefix(key, prefix) {
			recs = append(recs, store.Record{Key: key, Value: v})
		}
	}
	slices.SortFunc(recs, func(a, b store.Record) int { return strings.Compare(a.Key, b.Key) })
	return recs, nil
}

// memStore is a bucket, in memory.
type memStore struct {
	mu      sync.Mutex
	objects map[string][]byte
	putErr  error
}

func (s *memStore) key(p string) string { return path.Join("pre", p) }

func (s *memStore) put(_ context.Context, key string, r io.Reader, _ string) error {
	b, err := io.ReadAll(r)
	if err != nil {
		return err
	}
	if s.putErr != nil {
		return s.putErr
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.objects[key] = b
	return nil
}

func (s *memStore) get(_ context.Context, key string) (io.ReadCloser, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	b, ok := s.objects[key]
	if !ok {
		return nil, errNotFound
	}
	return io.NopCloser(bytes.NewReader(b)), nil
}

func (s *memStore) list(_ context.Context, prefix string) ([]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var keys []string
	for k := range s.objects {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	return keys, nil
}

func (s *memStore) remove(_ context.Context, key string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.objects, key)
	return nil
}

// fakeDocker keeps volumes as directories under root, as Docker does, and records container stops and starts.
type fakeDocker struct {
	root string
	mu   sync.Mutex
	vols map[string]bool
	// containers mounting each volume, all running.
	mounts map[string][]string
	calls  []string
}

func (d *fakeDocker) mountpoint(name string) string { return filepath.Join(d.root, name, "_data") }

func (d *fakeDocker) addVolume(t *testing.T, name string, files map[string]string) {
	t.Helper()
	dir := d.mountpoint(name)
	require.NoError(t, os.MkdirAll(dir, 0o755))
	for f, content := range files {
		require.NoError(t, os.WriteFile(filepath.Join(dir, f), []byte(content), 0o644))
	}
	d.vols[name] = true
}

func (d *fakeDocker) VolumeInspect(_ context.Context, name string) (volume.Volume, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.vols[name] {
		return volume.Volume{}, errdefs.NotFound(errors.New("no such volume"))
	}
	return volume.Volume{Name: name, Driver: "local", Mountpoint: d.mountpoint(name)}, nil
}

func (d *fakeDocker) VolumeCreate(_ context.Context, o volume.CreateOptions) (volume.Volume, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if err := os.MkdirAll(d.mountpoint(o.Name), 0o755); err != nil {
		return volume.Volume{}, err
	}
	d.vols[o.Name] = true
	d.calls = append(d.calls, "create "+o.Name)
	return volume.Volume{Name: o.Name, Driver: "local", Mountpoint: d.mountpoint(o.Name)}, nil
}

func (d *fakeDocker) VolumeRemove(_ context.Context, name string, _ bool) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.vols, name)
	d.calls = append(d.calls, "remove "+strings.Split(name, "-restore-")[0]+suffixMark(name))
	return os.RemoveAll(filepath.Join(d.root, name))
}

func suffixMark(name string) string {
	if strings.Contains(name, "-restore-") {
		return "-restore-*"
	}
	return ""
}

func (d *fakeDocker) ContainerList(_ context.Context, o container.ListOptions) ([]container.Summary, error) {
	var ctrs []container.Summary
	names := []string{}
	if vols := o.Filters.Get("volume"); len(vols) > 0 {
		names = d.mounts[vols[0]]
	} else {
		for _, ns := range d.mounts {
			for _, n := range ns {
				if !slices.Contains(names, n) {
					names = append(names, n)
				}
			}
		}
	}
	for _, name := range names {
		ctrs = append(ctrs, container.Summary{ID: name + "-id-0123456789", Names: []string{"/" + name},
			Labels: map[string]string{"unpack.service.name": strings.Split(name, "-")[0]}})
	}
	return ctrs, nil
}

func (d *fakeDocker) ContainerStop(_ context.Context, id string, _ container.StopOptions) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "stop "+strings.TrimSuffix(id, "-id-0123456789"))
	return nil
}

func (d *fakeDocker) ContainerStart(_ context.Context, id string, _ container.StartOptions) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	d.calls = append(d.calls, "start "+strings.TrimSuffix(id, "-id-0123456789"))
	return nil
}

func (d *fakeDocker) ContainerExecCreate(context.Context, string, container.ExecOptions) (container.ExecCreateResponse,
	error,
) {
	return container.ExecCreateResponse{}, errdefs.NotFound(errors.New("no such container"))
}

func (d *fakeDocker) ContainerExecAttach(context.Context, string, container.ExecAttachOptions) (types.HijackedResponse,
	error,
) {
	return types.HijackedResponse{}, errors.New("not used")
}

func (d *fakeDocker) ContainerExecInspect(context.Context, string) (container.ExecInspect, error) {
	return container.ExecInspect{}, errors.New("not used")
}

func (d *fakeDocker) takeCalls() []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	c := d.calls
	d.calls = nil
	return c
}

type env struct {
	client pb.SnapshotsClient
	srv    *Server
	docker *fakeDocker
	bucket *memStore
	key    string // the private key
	runs   *RunsDB
	// clock is the server's time, which tests move.
	clock *fakeClock
}

type fakeClock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *fakeClock) set(t time.Time) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.t = t
}

func newEnv(t *testing.T) *env {
	t.Helper()
	d := &fakeDocker{root: t.TempDir(), vols: map[string]bool{}, mounts: map[string][]string{}}
	bucket := &memStore{objects: map[string][]byte{}}
	runs, err := OpenRunsDB(filepath.Join(t.TempDir(), RunsDBFileName))
	require.NoError(t, err)
	t.Cleanup(func() { runs.Close() })
	s := NewServer(d, &memKeyspace{m: map[string][]byte{}}, runs, func() string { return "m1-id" },
		func() string { return "node1" })
	s.newStore = func(Target) (objectStore, error) { return bucket, nil }
	clock := &fakeClock{t: time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)}
	s.now = clock.now

	lis := bufconn.Listen(1 << 20)
	gs := grpc.NewServer()
	pb.RegisterSnapshotsServer(gs, s)
	go func() { _ = gs.Serve(lis) }()
	t.Cleanup(gs.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet", grpc.WithTransportCredentials(insecure.NewCredentials()),
		grpc.WithContextDialer(func(context.Context, string) (net.Conn, error) { return lis.Dial() }))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })

	e := &env{client: pb.NewSnapshotsClient(conn), srv: s, docker: d, bucket: bucket, runs: runs, clock: clock}
	key := newKey(t)
	e.key = key.String()
	ctx := context.Background()
	_, err = e.client.SetPublicKey(ctx, &pb.SetSnapshotPublicKeyRequest{PublicKey: key.Recipient().String()})
	require.NoError(t, err)
	_, err = e.client.PutTarget(ctx, &pb.SnapshotTarget{Name: "s3", Kind: &pb.SnapshotTarget_S3{S3: &pb.S3Target{
		Endpoint: "minio:9000", Bucket: "b", AccessKeyId: "id", SecretAccessKey: "secret",
	}}})
	require.NoError(t, err)
	return e
}

// snapshot runs a snapshot and returns its result and the streamed bytes, if any.
func (e *env) snapshot(t *testing.T, req *pb.SnapshotRequest) (*pb.SnapshotManifest, []byte, error) {
	t.Helper()
	stream, err := e.client.Snapshot(context.Background(), req)
	require.NoError(t, err)
	var data []byte
	for {
		ev, err := stream.Recv()
		if err != nil {
			return nil, data, err
		}
		if d := ev.GetData(); d != nil {
			data = append(data, d...)
		}
		if r := ev.GetResult(); r != nil {
			return r, data, nil
		}
	}
}

func (e *env) restore(t *testing.T, start *pb.RestoreStart, data []byte) (*pb.RestoreResult, error) {
	t.Helper()
	start.Identity = e.key
	stream, err := e.client.Restore(context.Background())
	require.NoError(t, err)
	require.NoError(t, stream.Send(&pb.RestoreRequest{Request: &pb.RestoreRequest_Start{Start: start}}))
	for len(data) > 0 {
		n := min(len(data), 100_000)
		require.NoError(t, stream.Send(&pb.RestoreRequest{Request: &pb.RestoreRequest_Data{Data: data[:n]}}))
		data = data[n:]
	}
	require.NoError(t, stream.CloseSend())
	for {
		ev, err := stream.Recv()
		if err != nil {
			return nil, err
		}
		if r := ev.GetResult(); r != nil {
			return r, nil
		}
	}
}

func readVol(t *testing.T, d *fakeDocker, name, file string) string {
	t.Helper()
	b, err := os.ReadFile(filepath.Join(d.mountpoint(name), file))
	require.NoError(t, err)
	return string(b)
}

func TestSnapshotToTargetAndRestore(t *testing.T) {
	e := newEnv(t)
	e.docker.addVolume(t, "pgdata", map[string]string{"db": "version 1"})
	e.docker.mounts["pgdata"] = []string{"db-a1b2"}

	m, _, err := e.snapshot(t, &pb.SnapshotRequest{
		Volume: "pgdata", Target: "s3", Consistency: pb.SnapshotConsistency_STOP,
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"stop db-a1b2", "start db-a1b2"}, e.docker.takeCalls())
	assert.Regexp(t, `^pre/node1/pgdata/\d{8}T\d{6}Z\.tar\.zst\.age$`, m.Key)
	assert.Equal(t, []string{"db"}, m.Services)
	assert.Equal(t, uint64(9), m.VolumeBytes)
	assert.Equal(t, uint64(len(e.bucket.objects[m.Key])), m.Size)
	assert.Contains(t, string(e.bucket.objects[m.Key+".json"]), `"volume": "pgdata"`)

	list, err := e.client.ListSnapshots(context.Background(), &pb.ListSnapshotsRequest{Target: "s3", Volume: "pgdata"})
	require.NoError(t, err)
	require.Len(t, list.Snapshots, 1)
	assert.Equal(t, m.Key, list.Snapshots[0].Key)
	assert.Equal(t, m.Sha256, list.Snapshots[0].Sha256)

	ref := &pb.RestoreStart_Object{Object: &pb.SnapshotRef{Target: "s3", Key: m.Key}}
	t.Run("into a new volume", func(t *testing.T) {
		res, err := e.restore(t, &pb.RestoreStart{Source: ref, Volume: "pgdata-copy"}, nil)
		require.NoError(t, err)
		assert.True(t, res.Created)
		assert.Equal(t, "version 1", readVol(t, e.docker, "pgdata-copy", "db"))
		assert.Equal(t, []string{"create pgdata-copy"}, e.docker.takeCalls())
	})
	t.Run("not over an existing volume unless asked", func(t *testing.T) {
		_, err := e.restore(t, &pb.RestoreStart{Source: ref, Volume: "pgdata"}, nil)
		assert.Equal(t, codes.AlreadyExists, status.Code(err))
	})
	t.Run("over the original", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(e.docker.mountpoint("pgdata"), "db"), []byte("version 2"), 0o644))
		res, err := e.restore(t, &pb.RestoreStart{Source: ref, Volume: "pgdata", Replace: true}, nil)
		require.NoError(t, err)
		assert.False(t, res.Created)
		assert.Equal(t, []string{"db-a1b2"}, res.RestartedContainers)
		assert.Equal(t, "version 1", readVol(t, e.docker, "pgdata", "db"))
		calls := e.docker.takeCalls()
		assert.Len(t, calls, 4)
		assert.Equal(t, []string{"stop db-a1b2", "start db-a1b2", "remove pgdata-restore-*"}, calls[1:],
			"the temporary volume, now holding the old contents, is removed")
	})
	t.Run("a bad snapshot leaves the original as it was", func(t *testing.T) {
		require.NoError(t, os.WriteFile(filepath.Join(e.docker.mountpoint("pgdata"), "db"), []byte("version 3"), 0o644))
		_, err := e.restore(t, &pb.RestoreStart{Source: ref, Volume: "pgdata", Replace: true, Sha256: strings.Repeat("0", 64)}, nil)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "SHA-256")
		assert.Equal(t, "version 3", readVol(t, e.docker, "pgdata", "db"))
		calls := e.docker.takeCalls()
		assert.NotContains(t, calls, "stop db-a1b2", "containers aren't stopped before the snapshot checks out")
		assert.Contains(t, calls, "remove pgdata-restore-*")
	})

	_, err = e.client.DeleteSnapshot(context.Background(), &pb.DeleteSnapshotRequest{
		Snapshot: &pb.SnapshotRef{Target: "s3", Key: m.Key},
	})
	require.NoError(t, err)
	assert.Empty(t, e.bucket.objects)
}

func TestSnapshotStreamAndUpload(t *testing.T) {
	e := newEnv(t)
	e.docker.addVolume(t, "files", map[string]string{"a": "alpha", "b": "beta"})

	m, data, err := e.snapshot(t, &pb.SnapshotRequest{Volume: "files", Consistency: pb.SnapshotConsistency_LIVE})
	require.NoError(t, err)
	assert.Empty(t, m.Key)
	assert.Equal(t, uint64(len(data)), m.Size)
	assert.Empty(t, e.docker.takeCalls(), "a live snapshot stops nothing")

	res, err := e.restore(t, &pb.RestoreStart{Source: &pb.RestoreStart_Stream{Stream: true}, Volume: "files2",
		Sha256: m.Sha256}, data)
	require.NoError(t, err)
	assert.Equal(t, uint64(9), res.VolumeBytes)
	assert.Equal(t, "beta", readVol(t, e.docker, "files2", "b"))

	_, err = e.restore(t, &pb.RestoreStart{Source: &pb.RestoreStart_Stream{Stream: true}, Volume: "files3"},
		data[:len(data)/2])
	require.Error(t, err, "a cut-off upload fails")
	_, err = e.docker.VolumeInspect(context.Background(), "files3")
	assert.True(t, errdefs.IsNotFound(err), "and the volume it created is removed")
}

func TestSnapshotStartsContainersWhenTheUploadFails(t *testing.T) {
	e := newEnv(t)
	e.docker.addVolume(t, "v", map[string]string{"f": "x"})
	e.docker.mounts["v"] = []string{"app-1", "app-2"}
	e.bucket.putErr = errors.New("bucket is full")

	_, _, err := e.snapshot(t, &pb.SnapshotRequest{Volume: "v", Target: "s3", Consistency: pb.SnapshotConsistency_STOP})
	require.ErrorContains(t, err, "bucket is full")
	assert.Equal(t, []string{"stop app-1", "stop app-2", "start app-1", "start app-2"}, e.docker.takeCalls())
}

func TestSnapshotRefusals(t *testing.T) {
	e := newEnv(t)
	e.docker.addVolume(t, "v", map[string]string{"f": "x"})
	e.docker.mounts["v"] = []string{"app-1"}

	_, _, err := e.snapshot(t, &pb.SnapshotRequest{Volume: "v", Target: "s3", Consistency: pb.SnapshotConsistency_STOP,
		Before: &pb.SnapshotHook{Container: "gone", Command: []string{"true"}}})
	assert.Equal(t, codes.Aborted, status.Code(err))
	assert.Empty(t, e.docker.takeCalls(), "a failed before hook stops nothing")

	_, _, err = e.snapshot(t, &pb.SnapshotRequest{Volume: "missing", Consistency: pb.SnapshotConsistency_LIVE})
	assert.Equal(t, codes.NotFound, status.Code(err))

	_, _, err = e.snapshot(t, &pb.SnapshotRequest{Volume: "v", Target: "nope", Consistency: pb.SnapshotConsistency_LIVE})
	assert.Equal(t, codes.NotFound, status.Code(err))

	_, _, err = e.snapshot(t, &pb.SnapshotRequest{Volume: "v"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err))
}

func TestSettingsHideSecrets(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	got, err := e.client.GetSettings(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.NotEmpty(t, got.PublicKey)
	require.Len(t, got.Targets, 1)
	assert.Empty(t, got.Targets[0].GetS3().SecretAccessKey)
	assert.True(t, got.Targets[0].GetS3().HasSecret)

	// An update without the secret keeps it.
	_, err = e.client.PutTarget(ctx, &pb.SnapshotTarget{Name: "s3", Kind: &pb.SnapshotTarget_S3{S3: &pb.S3Target{
		Endpoint: "other:9000", Bucket: "b2", AccessKeyId: "id",
	}}})
	require.NoError(t, err)
	got, err = e.client.GetSettings(ctx, &emptypb.Empty{})
	require.NoError(t, err)
	assert.Equal(t, "other:9000", got.Targets[0].GetS3().Endpoint)
	assert.True(t, got.Targets[0].GetS3().HasSecret)

	_, err = e.client.SetPublicKey(ctx, &pb.SetSnapshotPublicKeyRequest{PublicKey: "AGE-SECRET-KEY-1NOPE"})
	assert.Equal(t, codes.InvalidArgument, status.Code(err), "a private key isn't accepted as the public key")
	_, err = e.client.DeleteTarget(ctx, &pb.DeleteSnapshotTargetRequest{Name: "s3"})
	require.NoError(t, err)
	_, err = e.client.DeleteTarget(ctx, &pb.DeleteSnapshotTargetRequest{Name: "s3"})
	assert.Equal(t, codes.NotFound, status.Code(err))
}

func TestHookContainerByNameOrService(t *testing.T) {
	d := &fakeDocker{mounts: map[string][]string{"pgdata": {"db-a1b2", "db-c3d4"}, "other": {"web-x9"}}}
	ctx := context.Background()
	got, err := hookContainer(ctx, d, "web-x9")
	require.NoError(t, err)
	assert.Equal(t, "web-x9", got, "a container's own name")
	got, err = hookContainer(ctx, d, "db")
	require.NoError(t, err)
	assert.Equal(t, "db-a1b2", got, "a service name picks one of its containers")
	_, err = hookContainer(ctx, d, "cache")
	assert.ErrorContains(t, err, `no running container or service named "cache"`)
}
