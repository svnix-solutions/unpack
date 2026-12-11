package build

import (
	"archive/tar"
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	dockerbuild "github.com/docker/docker/api/types/build"
	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/client"
	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	controlapi "github.com/moby/buildkit/api/services/control"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"golang.org/x/crypto/ssh"
	"golang.org/x/crypto/ssh/knownhosts"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"
	"google.golang.org/grpc/test/bufconn"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// testRepo is a git repository on disk with two commits: the first on main, tagged v1; the second on main too.
// Branch "dev" points at the first commit.
type testRepo struct {
	url     string
	first   string
	second  string
	dirPath string
}

func newTestRepo(t *testing.T) testRepo {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)

	commit := func(files map[string]string, msg string) plumbing.Hash {
		for name, content := range files {
			p := filepath.Join(dir, name)
			require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
			require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
			_, err := wt.Add(name)
			require.NoError(t, err)
		}
		h, err := wt.Commit(msg, &git.CommitOptions{
			Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
		})
		require.NoError(t, err)
		return h
	}

	first := commit(map[string]string{
		"app/Dockerfile":    "FROM scratch\nCOPY . /\n",
		"app/main.txt":      "first\n",
		"app/.dockerignore": "secret.txt\n",
		"app/secret.txt":    "keep out\n",
	}, "first")
	_, err = repo.CreateTag("v1", first, nil)
	require.NoError(t, err)
	require.NoError(t, repo.Storer.SetReference(plumbing.NewHashReference(plumbing.NewBranchReferenceName("dev"), first)))
	second := commit(map[string]string{"app/main.txt": "second\n"}, "second")

	return testRepo{url: "file://" + dir, first: first.String(), second: second.String(), dirPath: dir}
}

// fakeDocker records the build and push calls the server makes.
type fakeDocker struct {
	client.APIClient

	mu         sync.Mutex
	buildOpts  dockerbuild.ImageBuildOptions
	files      map[string]string
	buildBody  string
	buildBlock chan struct{}
	tagged     []string
	pushed     []string
	removed    []string
	// pushLimit, if set, makes pushes fail once that many succeeded.
	pushLimit int
}

func (f *fakeDocker) ImageBuild(ctx context.Context, buildContext io.Reader, opts dockerbuild.ImageBuildOptions) (
	dockerbuild.ImageBuildResponse, error,
) {
	files := map[string]string{}
	tr := tar.NewReader(buildContext)
	for {
		h, err := tr.Next()
		if err != nil {
			break
		}
		if h.Typeflag == tar.TypeReg {
			b, _ := io.ReadAll(tr)
			files[h.Name] = string(b)
		}
	}
	f.mu.Lock()
	f.buildOpts, f.files = opts, files
	block := f.buildBlock
	f.mu.Unlock()
	if block != nil {
		select {
		case <-block:
		case <-ctx.Done():
			return dockerbuild.ImageBuildResponse{}, ctx.Err()
		}
	}
	return dockerbuild.ImageBuildResponse{Body: io.NopCloser(strings.NewReader(f.buildBody))}, nil
}

func (f *fakeDocker) ImageTag(_ context.Context, source, target string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.tagged = append(f.tagged, source+" -> "+target)
	return nil
}

func (f *fakeDocker) ImagePush(_ context.Context, ref string, opts image.PushOptions) (io.ReadCloser, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if opts.RegistryAuth == "" {
		return nil, errors.New("missing registry auth")
	}
	if f.pushLimit > 0 && len(f.pushed) >= f.pushLimit {
		return nil, errors.New("connection refused")
	}
	f.pushed = append(f.pushed, ref)
	return io.NopCloser(strings.NewReader(`{"status":"Pushed"}`)), nil
}

func (f *fakeDocker) ImageRemove(_ context.Context, ref string, _ image.RemoveOptions) ([]image.DeleteResponse, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.removed = append(f.removed, ref)
	return nil, nil
}

// buildkitOutput is a build response body: a step with output, then the image ID.
func buildkitOutput(t *testing.T) string {
	t.Helper()
	start := timestamppb.New(time.Unix(100, 0))
	end := timestamppb.New(time.Unix(102, 0))
	trace := func(sr *controlapi.StatusResponse) string {
		data, err := proto.Marshal(sr)
		require.NoError(t, err)
		aux, err := json.Marshal(data)
		require.NoError(t, err)
		return `{"id":"moby.buildkit.trace","aux":` + string(aux) + "}\n"
	}
	return trace(&controlapi.StatusResponse{
		Vertexes: []*controlapi.Vertex{{Digest: "sha256:a", Name: "[1/2] FROM scratch", Cached: true}},
	}) + trace(&controlapi.StatusResponse{
		Vertexes: []*controlapi.Vertex{{Digest: "sha256:b", Name: "[2/2] COPY . /", Started: start}},
		Logs:     []*controlapi.VertexLog{{Vertex: "sha256:b", Msg: []byte("copying\npart")}},
	}) + trace(&controlapi.StatusResponse{
		Vertexes: []*controlapi.Vertex{{Digest: "sha256:b", Name: "[2/2] COPY . /", Started: start, Completed: end}},
	}) + `{"id":"moby.image.id","aux":{"ID":"sha256:feed"}}` + "\n"
}

type harness struct {
	docker  *fakeDocker
	server  *Server
	client  pb.BuildClient
	targets map[string]Target
}

func newHarness(t *testing.T) *harness {
	t.Helper()
	h := &harness{
		docker: &fakeDocker{buildBody: buildkitOutput(t)},
		targets: map[string]Target{
			"m2": {ID: "m2", Name: "machine-2", UnregistryAddr: "10.210.1.1:51500"},
			"m3": {ID: "m3", Name: "machine-3", UnregistryAddr: "10.210.2.1:51500"},
		},
	}
	h.server = NewServer(h.docker, func() string { return "m1" }, func(_ context.Context, ids []string) ([]Target, error) {
		var out []Target
		for _, id := range ids {
			tg, ok := h.targets[id]
			if !ok {
				return nil, errors.New("no machine with ID " + id)
			}
			out = append(out, tg)
		}
		return out, nil
	})
	h.server.allowLocalRepos = true
	h.server.workDir = t.TempDir()

	lis := bufconn.Listen(1 << 20)
	srv := grpc.NewServer()
	pb.RegisterBuildServer(srv, h.server)
	go srv.Serve(lis)
	t.Cleanup(srv.Stop)
	conn, err := grpc.NewClient("passthrough:///bufnet",
		grpc.WithContextDialer(func(ctx context.Context, _ string) (net.Conn, error) { return lis.DialContext(ctx) }),
		grpc.WithTransportCredentials(insecure.NewCredentials()))
	require.NoError(t, err)
	t.Cleanup(func() { conn.Close() })
	h.client = pb.NewBuildClient(conn)
	return h
}

// run sends the request and collects the events until the stream ends.
func (h *harness) run(ctx context.Context, req *pb.BuildImageRequest) ([]*pb.BuildImageEvent, error) {
	stream, err := h.client.BuildImage(ctx, req)
	if err != nil {
		return nil, err
	}
	var events []*pb.BuildImageEvent
	for {
		ev, err := stream.Recv()
		if errors.Is(err, io.EOF) {
			return events, nil
		}
		if err != nil {
			return events, err
		}
		events = append(events, ev)
	}
}

func logs(events []*pb.BuildImageEvent) []string {
	var out []string
	for _, e := range events {
		if l, ok := e.Event.(*pb.BuildImageEvent_Log); ok {
			out = append(out, l.Log)
		}
	}
	return out
}

func TestBuildImage(t *testing.T) {
	repo := newTestRepo(t)

	t.Run("default branch, pushed to another machine", func(t *testing.T) {
		h := newHarness(t)
		events, err := h.run(context.Background(), &pb.BuildImageRequest{
			RepoUrl:        repo.url,
			ContextPath:    "app",
			Image:          "acme/app",
			ExtraTag:       "latest",
			BuildArgs:      map[string]string{"MODE": "prod"},
			PushMachineIds: []string{"m1", "m2", "m2"},
		})
		require.NoError(t, err)

		result := events[len(events)-1].GetResult()
		require.NotNil(t, result)
		short := repo.second[:12]
		assert.Equal(t, repo.second, result.Commit)
		assert.Equal(t, "sha256:feed", result.ImageId)
		assert.Equal(t, []string{"acme/app:" + short, "acme/app:latest"}, result.Tags)
		assert.Equal(t, []string{"m2"}, result.PushedMachineIds, "this machine and duplicates are skipped")
		assert.Empty(t, result.HostKey)

		var phases []string
		for _, e := range events {
			if p := e.GetPhase(); p != nil {
				phases = append(phases, p.Phase.String()+p.MachineId)
			}
		}
		assert.Equal(t, []string{"CLONING", "BUILDING", "PUSHINGm2"}, phases)

		out := strings.Join(logs(events), "\n")
		assert.Contains(t, out, "Checked out main at "+repo.second)
		assert.Contains(t, out, "#1 [1/2] FROM scratch\n#1 CACHED")
		assert.Contains(t, out, "#2 [2/2] COPY . /\n#2 copying\n#2 part\n#2 DONE 2.0s")
		assert.Contains(t, out, "Pushed acme/app:latest to machine-2")

		o := h.docker.buildOpts
		assert.Equal(t, dockerbuild.BuilderBuildKit, o.Version)
		assert.Equal(t, "Dockerfile", o.Dockerfile)
		assert.Equal(t, result.Tags, o.Tags)
		require.NotNil(t, o.BuildArgs["MODE"])
		assert.Equal(t, "prod", *o.BuildArgs["MODE"])
		assert.Equal(t, repo.second, o.Labels["org.opencontainers.image.revision"])

		var names []string
		for n := range h.docker.files {
			names = append(names, n)
		}
		sort.Strings(names)
		assert.Equal(t, []string{".dockerignore", "Dockerfile", "main.txt"}, names, ".dockerignore applies")
		assert.Equal(t, "second\n", h.docker.files["main.txt"])

		require.Len(t, h.docker.pushed, 2)
		for _, p := range h.docker.pushed {
			assert.Regexp(t, `^127\.0\.0\.1:\d+/acme/app:`, p)
		}
		assert.ElementsMatch(t, h.docker.pushed, h.docker.removed, "temporary push tags are removed")

		entries, err := os.ReadDir(h.server.workDir)
		require.NoError(t, err)
		assert.Empty(t, entries, "the checkout is removed")
	})

	t.Run("refs", func(t *testing.T) {
		for ref, want := range map[string]string{
			"dev":          repo.first,
			"v1":           repo.first,
			"main":         repo.second,
			repo.first:     repo.first,
			repo.second:    repo.second,
			"refs/tags/v1": repo.first,
		} {
			h := newHarness(t)
			events, err := h.run(context.Background(), &pb.BuildImageRequest{
				RepoUrl: repo.url, Ref: ref, ContextPath: "app", Image: "app",
			})
			require.NoError(t, err, ref)
			assert.Equal(t, want, events[len(events)-1].GetResult().GetCommit(), ref)
			want := map[string]string{repo.first: "first\n", repo.second: "second\n"}[want]
			assert.Equal(t, want, h.docker.files["main.txt"], ref)
		}
	})

	t.Run("unknown ref", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.run(context.Background(), &pb.BuildImageRequest{RepoUrl: repo.url, Ref: "nope", Image: "app"})
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.ErrorContains(t, err, `no branch or tag named "nope"`)
	})

	t.Run("missing Dockerfile", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.run(context.Background(), &pb.BuildImageRequest{RepoUrl: repo.url, Image: "app"})
		assert.Equal(t, codes.Aborted, status.Code(err))
		assert.ErrorContains(t, err, `Dockerfile "Dockerfile" not found`)
	})

	t.Run("a failed push reports the machines pushed before it", func(t *testing.T) {
		h := newHarness(t)
		h.docker.pushLimit = 1 // One tag: the push to m2 works, the one to m3 fails.
		events, err := h.run(context.Background(), &pb.BuildImageRequest{
			RepoUrl: repo.url, ContextPath: "app", Image: "app", PushMachineIds: []string{"m2", "m3"},
		})
		require.Error(t, err)
		assert.Contains(t, err.Error(), "push to machine 'machine-3'")
		var pushed []string
		for _, e := range events {
			if id := e.GetPushedMachineId(); id != "" {
				pushed = append(pushed, id)
			}
			assert.Nil(t, e.GetResult())
		}
		assert.Equal(t, []string{"m2"}, pushed)
	})

	t.Run("unknown push machine", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.run(context.Background(), &pb.BuildImageRequest{
			RepoUrl: repo.url, ContextPath: "app", Image: "app", PushMachineIds: []string{"m9"},
		})
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
		assert.Nil(t, h.docker.files, "nothing was built")
	})

	t.Run("build error", func(t *testing.T) {
		h := newHarness(t)
		h.docker.buildBody = `{"stream":"Step 1\n"}` + "\n" + `{"errorDetail":{"message":"boom"},"error":"boom"}` + "\n"
		events, err := h.run(context.Background(), &pb.BuildImageRequest{RepoUrl: repo.url, ContextPath: "app", Image: "app"})
		assert.Equal(t, codes.Aborted, status.Code(err))
		assert.ErrorContains(t, err, "build failed: boom")
		assert.Contains(t, logs(events), "Step 1")
	})

	t.Run("one build at a time", func(t *testing.T) {
		h := newHarness(t)
		h.docker.buildBlock = make(chan struct{})
		req := &pb.BuildImageRequest{RepoUrl: repo.url, ContextPath: "app", Image: "app"}

		done := make(chan error, 1)
		go func() {
			_, err := h.run(context.Background(), req)
			done <- err
		}()
		require.Eventually(t, func() bool {
			h.docker.mu.Lock()
			defer h.docker.mu.Unlock()
			return h.docker.files != nil
		}, 10*time.Second, 10*time.Millisecond)

		_, err := h.run(context.Background(), req)
		assert.Equal(t, codes.ResourceExhausted, status.Code(err))

		close(h.docker.buildBlock)
		require.NoError(t, <-done)
		_, err = h.run(context.Background(), req)
		assert.NoError(t, err, "the slot is free again")
	})

	t.Run("cancelled", func(t *testing.T) {
		h := newHarness(t)
		h.docker.buildBlock = make(chan struct{})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			_, err := h.run(ctx, &pb.BuildImageRequest{RepoUrl: repo.url, ContextPath: "app", Image: "app"})
			done <- err
		}()
		require.Eventually(t, func() bool {
			h.docker.mu.Lock()
			defer h.docker.mu.Unlock()
			return h.docker.files != nil
		}, 10*time.Second, 10*time.Millisecond)
		cancel()
		assert.Equal(t, codes.Canceled, status.Code(<-done))
		require.Eventually(t, func() bool {
			entries, _ := os.ReadDir(h.server.workDir)
			return len(entries) == 0
		}, 10*time.Second, 10*time.Millisecond, "the checkout is removed")
	})
}

func TestInsideDir(t *testing.T) {
	base := t.TempDir()
	outside := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(base, "sub"), 0o755))
	require.NoError(t, os.Symlink(outside, filepath.Join(base, "escape")))
	require.NoError(t, os.Symlink("sub", filepath.Join(base, "inner")))

	_, err := insideDir(base, "sub")
	assert.NoError(t, err)
	_, err = insideDir(base, "inner")
	assert.NoError(t, err, "a symlink within the repository is fine")
	_, err = insideDir(base, "escape")
	assert.ErrorContains(t, err, "leaves the repository")
	_, err = insideDir(base, "missing")
	assert.ErrorContains(t, err, "not found")
}

func TestHostKeyCheck(t *testing.T) {
	newKey := func() ssh.PublicKey {
		pub, _, err := ed25519.GenerateKey(rand.Reader)
		require.NoError(t, err)
		k, err := ssh.NewPublicKey(pub)
		require.NoError(t, err)
		return k
	}
	trusted, other := newKey(), newKey()
	addr := &net.TCPAddr{IP: net.ParseIP("192.0.2.1"), Port: 22}

	t.Run("trust on first use records the key", func(t *testing.T) {
		seen := &seenHostKey{}
		require.NoError(t, seen.record(nil)("git.example.com:22", addr, other))
		assert.Equal(t, knownhosts.Line([]string{"git.example.com"}, other), seen.line())
	})

	t.Run("known hosts", func(t *testing.T) {
		file := filepath.Join(t.TempDir(), "known_hosts")
		line := knownhosts.Line([]string{"git.example.com"}, trusted)
		require.NoError(t, os.WriteFile(file, []byte(line+"\n"), 0o600))
		check, err := knownhosts.New(file)
		require.NoError(t, err)

		seen := &seenHostKey{}
		cb := seen.record(check)
		assert.NoError(t, cb("git.example.com:22", addr, trusted))
		err = cb("git.example.com:22", addr, other)
		assert.ErrorContains(t, err, "doesn't match the trusted key")
	})
}

func TestTraceRendererFlushesPartialLines(t *testing.T) {
	r := newTraceRenderer()
	data, err := proto.Marshal(&controlapi.StatusResponse{
		Logs: []*controlapi.VertexLog{{Vertex: "sha256:x", Msg: []byte("no newline")}},
	})
	require.NoError(t, err)
	lines, err := r.render(data)
	require.NoError(t, err)
	assert.Empty(t, lines)
	assert.Equal(t, []string{"#1 no newline"}, r.flush())
	assert.Empty(t, r.flush())
}

func TestReadPushOutput(t *testing.T) {
	assert.NoError(t, readPushOutput(bytes.NewBufferString(`{"status":"ok"}`)))
	assert.EqualError(t, readPushOutput(bytes.NewBufferString(`{"errorDetail":{"message":"denied"},"error":"denied"}`)),
		"denied")
}
