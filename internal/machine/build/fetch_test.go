package build

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-git/go-git/v5"
	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/durationpb"
)

// newFetchRepo makes a repository with Compose files and symlinks. The first commit is tagged v1; the second
// changes compose.yaml and is the head of main.
func newFetchRepo(t *testing.T) (url, first, second string) {
	t.Helper()
	dir := t.TempDir()
	repo, err := git.PlainInitWithOptions(dir, &git.PlainInitOptions{
		InitOptions: git.InitOptions{DefaultBranch: plumbing.NewBranchReferenceName("main")},
	})
	require.NoError(t, err)
	wt, err := repo.Worktree()
	require.NoError(t, err)

	commit := func(msg string) plumbing.Hash {
		require.NoError(t, wt.AddWithOptions(&git.AddOptions{All: true}))
		h, err := wt.Commit(msg, &git.CommitOptions{
			Author: &object.Signature{Name: "test", Email: "test@example.com", When: time.Now()},
		})
		require.NoError(t, err)
		return h
	}
	write := func(name, content string) {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	}
	link := func(name, target string) {
		p := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.Symlink(target, p))
	}

	write("compose.yaml", "services:\n  web:\n    image: web:v1\n")
	write("deploy/compose.prod.yaml", "services:\n  web:\n    environment:\n      MODE: prod\n")
	write("big.bin", strings.Repeat("x", MaxFetchFileSize+1))
	for i := range 4 {
		write(filepath.Join("parts", string(rune('a'+i))+".bin"), strings.Repeat("y", MaxFetchFileSize-1))
	}
	link("prod.yaml", "deploy/compose.prod.yaml")
	link("current", "deploy")
	link("deploy/up.yaml", "../compose.yaml")
	link("escape.yaml", "../outside.yaml")
	link("absolute.yaml", "/etc/hostname")
	link("loop-a", "loop-b")
	link("loop-b", "loop-a")
	link("dirlink", "deploy/..")
	h1 := commit("first")
	_, err = repo.CreateTag("v1", h1, nil)
	require.NoError(t, err)

	write("compose.yaml", "services:\n  web:\n    image: web:v2\n")
	h2 := commit("second")
	return "file://" + dir, h1.String(), h2.String()
}

func TestFetchFiles(t *testing.T) {
	url, first, second := newFetchRepo(t)
	fetchReq := func(ref string, paths ...string) *pb.FetchFilesRequest {
		return &pb.FetchFilesRequest{RepoUrl: url, Ref: ref, Paths: paths}
	}
	contents := func(resp *pb.FetchFilesResponse) map[string]string {
		out := map[string]string{}
		for _, f := range resp.Files {
			out[f.Path] = string(f.Content)
		}
		return out
	}

	t.Run("default branch, in the order asked", func(t *testing.T) {
		h := newHarness(t)
		resp, err := h.client.FetchFiles(context.Background(), fetchReq("", "deploy/compose.prod.yaml", "./compose.yaml"))
		require.NoError(t, err)
		assert.Equal(t, second, resp.Commit)
		assert.Empty(t, resp.HostKey, "no host key for a local repository")
		require.Len(t, resp.Files, 2)
		assert.Equal(t, "deploy/compose.prod.yaml", resp.Files[0].Path)
		assert.Equal(t, "compose.yaml", resp.Files[1].Path, "the path is cleaned")
		assert.Equal(t, "services:\n  web:\n    image: web:v2\n", string(resp.Files[1].Content))

		entries, err := os.ReadDir(h.server.workDir)
		require.NoError(t, err)
		assert.Empty(t, entries, "the clone is removed")
	})

	t.Run("a tag, a branch and a commit", func(t *testing.T) {
		h := newHarness(t)
		for ref, want := range map[string]string{"v1": first, "main": second, first: first, second: second} {
			resp, err := h.client.FetchFiles(context.Background(), fetchReq(ref, "compose.yaml"))
			require.NoError(t, err, ref)
			assert.Equal(t, want, resp.Commit, ref)
			image := "web:v2"
			if want == first {
				image = "web:v1"
			}
			assert.Contains(t, string(resp.Files[0].Content), image, ref)
		}
	})

	t.Run("symlinks inside the repository are followed", func(t *testing.T) {
		h := newHarness(t)
		resp, err := h.client.FetchFiles(context.Background(),
			fetchReq("", "prod.yaml", "current/compose.prod.yaml", "deploy/up.yaml", "dirlink/compose.yaml"))
		require.NoError(t, err)
		got := contents(resp)
		assert.Contains(t, got["prod.yaml"], "MODE: prod")
		assert.Contains(t, got["current/compose.prod.yaml"], "MODE: prod", "through a linked directory")
		assert.Contains(t, got["deploy/up.yaml"], "web:v2", "a link up to the root")
		assert.Contains(t, got["dirlink/compose.yaml"], "web:v2")
	})

	t.Run("refused files", func(t *testing.T) {
		h := newHarness(t)
		for _, tc := range []struct {
			path string
			code codes.Code
			msg  string
		}{
			{"missing.yaml", codes.NotFound, "missing.yaml is not in the repository"},
			{"compose.yaml/x", codes.NotFound, "compose.yaml/x is not in the repository"},
			{"deploy", codes.FailedPrecondition, "deploy is a directory"},
			{"current", codes.FailedPrecondition, "current is a directory"},
			{"escape.yaml", codes.FailedPrecondition, "points outside the repository"},
			{"absolute.yaml", codes.FailedPrecondition, "points outside the repository"},
			{"loop-a", codes.FailedPrecondition, "too many symlinks"},
			{"big.bin", codes.ResourceExhausted, "big.bin is over 1 MiB"},
		} {
			_, err := h.client.FetchFiles(context.Background(), fetchReq("", "compose.yaml", tc.path))
			assert.Equal(t, tc.code, status.Code(err), tc.path)
			assert.ErrorContains(t, err, tc.msg, tc.path)
		}
	})

	t.Run("at most 3 MiB in all", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.client.FetchFiles(context.Background(), fetchReq("", "parts/a.bin", "parts/b.bin", "parts/c.bin"))
		require.NoError(t, err, "just under the limit")
		_, err = h.client.FetchFiles(context.Background(),
			fetchReq("", "parts/a.bin", "parts/b.bin", "parts/c.bin", "parts/d.bin"))
		assert.Equal(t, codes.ResourceExhausted, status.Code(err))
		assert.ErrorContains(t, err, "over 3 MiB together")
	})

	t.Run("an unknown ref or commit", func(t *testing.T) {
		h := newHarness(t)
		_, err := h.client.FetchFiles(context.Background(), fetchReq("nope", "compose.yaml"))
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.ErrorContains(t, err, `no branch or tag named "nope"`)

		_, err = h.client.FetchFiles(context.Background(), fetchReq(strings.Repeat("a", 40), "compose.yaml"))
		assert.Equal(t, codes.FailedPrecondition, status.Code(err))
		assert.ErrorContains(t, err, "not in the repository")
	})

	t.Run("invalid requests", func(t *testing.T) {
		h := newHarness(t)
		many := make([]string, MaxFetchFiles+1)
		for i := range many {
			many[i] = "compose.yaml"
		}
		for name, tc := range map[string]struct {
			req *pb.FetchFilesRequest
			msg string
		}{
			"no paths":       {fetchReq(""), "give at least one file path"},
			"too many paths": {fetchReq("", many...), "at most 32 files"},
			"absolute path":  {fetchReq("", "/etc/passwd"), "must be relative"},
			"leaving path":   {fetchReq("", "../x"), "must not leave the repository"},
			"the root":       {fetchReq("", "./"), "must name a file"},
			"option ref":     {fetchReq("-x", "compose.yaml"), "must not start with '-'"},
			"bad ref":        {fetchReq("a b", "compose.yaml"), "not a valid branch"},
			"http": {
				&pb.FetchFilesRequest{RepoUrl: "http://example.com/a.git", Paths: []string{"a"}}, "only https://",
			},
			"no URL": {&pb.FetchFilesRequest{Paths: []string{"a"}}, "repository URL is required"},
			"timeout too big": {
				&pb.FetchFilesRequest{RepoUrl: url, Paths: []string{"a"}, Timeout: durationpb.New(time.Hour)},
				"timeout must be",
			},
		} {
			_, err := h.client.FetchFiles(context.Background(), tc.req)
			assert.Equal(t, codes.InvalidArgument, status.Code(err), name)
			assert.ErrorContains(t, err, tc.msg, name)
		}
	})

	t.Run("local repositories are refused outside tests", func(t *testing.T) {
		h := newHarness(t)
		h.server.allowLocalRepos = false
		_, err := h.client.FetchFiles(context.Background(), fetchReq("", "compose.yaml"))
		assert.Equal(t, codes.InvalidArgument, status.Code(err))
	})

	t.Run("fetches while a build runs", func(t *testing.T) {
		h := newHarness(t)
		repo := newTestRepo(t)
		h.docker.buildBlock = make(chan struct{})
		done := make(chan error, 1)
		go func() {
			_, err := h.run(context.Background(), &pb.BuildImageRequest{RepoUrl: repo.url, ContextPath: "app", Image: "app"})
			done <- err
		}()
		require.Eventually(t, func() bool {
			h.docker.mu.Lock()
			defer h.docker.mu.Unlock()
			return h.docker.files != nil
		}, 10*time.Second, 10*time.Millisecond)

		_, err := h.client.FetchFiles(context.Background(), fetchReq("", "compose.yaml"))
		assert.NoError(t, err)

		close(h.docker.buildBlock)
		require.NoError(t, <-done)
	})
}
