package build

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/go-git/go-git/v5/plumbing"
	"github.com/go-git/go-git/v5/plumbing/filemode"
	"github.com/go-git/go-git/v5/plumbing/object"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DefaultFetchTimeout is how long FetchFiles may take when the request doesn't say.
	DefaultFetchTimeout = 2 * time.Minute
	// MaxFetchTimeout is the longest timeout a FetchFiles request may ask for.
	MaxFetchTimeout = 10 * time.Minute
	// MaxFetchFiles is how many files one FetchFiles request may ask for.
	MaxFetchFiles = 32
	// MaxFetchFileSize and MaxFetchTotalSize bound the files FetchFiles returns: each, and all of them. The total
	// keeps a response under gRPC's default 4 MiB message limit, which the clients and the proxy use.
	MaxFetchFileSize  = 1 << 20
	MaxFetchTotalSize = 3 << 20
	// maxSymlinks is how many symlinks reading one path may follow.
	maxSymlinks = 16
)

// fetchOptions is a validated FetchFilesRequest.
type fetchOptions struct {
	gitSource
	// paths are clean, slash-separated and relative to the repository root.
	paths   []string
	timeout time.Duration
}

func parseFetchRequest(req *pb.FetchFilesRequest, allowLocalRepos bool) (*fetchOptions, error) {
	src, err := parseSource(req.RepoUrl, req.Auth, req.Ref, allowLocalRepos)
	if err != nil {
		return nil, err
	}
	opts := &fetchOptions{gitSource: src, timeout: DefaultFetchTimeout}

	if len(req.Paths) == 0 {
		return nil, errors.New("give at least one file path")
	}
	if len(req.Paths) > MaxFetchFiles {
		return nil, fmt.Errorf("at most %d files can be fetched at once", MaxFetchFiles)
	}
	for _, p := range req.Paths {
		clean, err := cleanRelPath(p, fmt.Sprintf("path %q", p))
		if err != nil {
			return nil, err
		}
		if clean == "." {
			return nil, errors.New("a path must name a file")
		}
		opts.paths = append(opts.paths, clean)
	}

	if req.Timeout != nil {
		if err = req.Timeout.CheckValid(); err != nil {
			return nil, fmt.Errorf("timeout: %w", err)
		}
		if t := req.Timeout.AsDuration(); t != 0 {
			if t < time.Second || t > MaxFetchTimeout {
				return nil, fmt.Errorf("timeout must be between 1s and %s", MaxFetchTimeout)
			}
			opts.timeout = t
		}
	}
	return opts, nil
}

// FetchFiles reads files from a repository at a ref. It clones without a working tree into a directory it removes
// afterwards, and doesn't take the build slot: a machine that is building can still fetch.
func (s *Server) FetchFiles(ctx context.Context, req *pb.FetchFilesRequest) (*pb.FetchFilesResponse, error) {
	opts, err := parseFetchRequest(req, s.allowLocalRepos)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	callCtx := ctx
	ctx, cancel := context.WithTimeout(ctx, opts.timeout)
	defer cancel()

	dir, err := os.MkdirTemp(s.workDir, "unpack-fetch-")
	if err != nil {
		return nil, status.Errorf(codes.Internal, "create fetch directory: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Error("Failed to remove fetch directory.", "dir", dir, "err", err)
		}
	}()

	resp, err := fetch(ctx, opts, dir)
	if err != nil {
		if callCtx.Err() != nil {
			return nil, status.FromContextError(callCtx.Err()).Err()
		}
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			return nil, status.Errorf(codes.DeadlineExceeded, "fetching took longer than %s", opts.timeout)
		}
		return nil, err
	}
	return resp, nil
}

func fetch(ctx context.Context, opts *fetchOptions, dir string) (*pb.FetchFilesResponse, error) {
	noLog := func(string, ...any) error { return nil }
	co, repo, err := clone(ctx, &opts.gitSource, filepath.Join(dir, "repo.git"), dir, true, noLog)
	if err != nil {
		var se interface{ GRPCStatus() *status.Status }
		if errors.As(err, &se) {
			return nil, err
		}
		return nil, status.Errorf(codes.FailedPrecondition, "clone %s: %v", opts.repoURL, err)
	}

	commit, err := repo.CommitObject(plumbing.NewHash(co.commit))
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read commit %s: %v", co.commit, err)
	}
	root, err := commit.Tree()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "read the tree of commit %s: %v", co.commit, err)
	}

	resp := &pb.FetchFilesResponse{Commit: co.commit, HostKey: co.hostKey}
	total := 0
	for _, p := range opts.paths {
		content, err := readTreeFile(root, p)
		if err != nil {
			return nil, err
		}
		total += len(content)
		if total > MaxFetchTotalSize {
			return nil, status.Errorf(codes.ResourceExhausted, "the files are over %d MiB together",
				MaxFetchTotalSize>>20)
		}
		resp.Files = append(resp.Files, &pb.FetchedFile{Path: p, Content: content})
	}
	return resp, nil
}

// readTreeFile reads the file at p in the tree. Symlinks are followed, in the path's directories as well as the file
// itself, while they stay in the repository. Errors are gRPC statuses naming p.
func readTreeFile(root *object.Tree, p string) ([]byte, error) {
	cur := p
	for hops := 0; ; {
		parts := strings.Split(cur, "/")
		tree := root
		var link string
		for i, name := range parts {
			entry, err := tree.FindEntry(name)
			if err != nil {
				return nil, status.Errorf(codes.NotFound, "%s is not in the repository", p)
			}
			last := i == len(parts)-1
			switch {
			case entry.Mode == filemode.Symlink:
				hops++
				if hops > maxSymlinks {
					return nil, status.Errorf(codes.FailedPrecondition, "%s: too many symlinks", p)
				}
				target, err := readBlob(tree, entry, p, MaxFetchFileSize)
				if err != nil {
					return nil, err
				}
				t := string(target)
				if strings.HasPrefix(t, "/") {
					return nil, status.Errorf(codes.FailedPrecondition, "%s: a symlink points outside the repository", p)
				}
				link = path.Join(append([]string{path.Join(parts[:i]...), t}, parts[i+1:]...)...)
				if link == ".." || strings.HasPrefix(link, "../") {
					return nil, status.Errorf(codes.FailedPrecondition, "%s: a symlink points outside the repository", p)
				}
				if link == "." || link == "" {
					return nil, status.Errorf(codes.FailedPrecondition, "%s is a directory", p)
				}
			case last && entry.Mode == filemode.Dir:
				return nil, status.Errorf(codes.FailedPrecondition, "%s is a directory", p)
			case last && entry.Mode == filemode.Submodule:
				return nil, status.Errorf(codes.FailedPrecondition, "%s is a submodule", p)
			case last:
				return readBlob(tree, entry, p, MaxFetchFileSize)
			case entry.Mode != filemode.Dir:
				return nil, status.Errorf(codes.NotFound, "%s is not in the repository", p)
			default:
				if tree, err = tree.Tree(name); err != nil {
					return nil, status.Errorf(codes.Internal, "%s: %v", p, err)
				}
			}
			if link != "" {
				break
			}
		}
		cur = link
	}
}

// readBlob reads the blob of a tree entry, refusing one over limit bytes.
func readBlob(tree *object.Tree, entry *object.TreeEntry, p string, limit int64) ([]byte, error) {
	file, err := tree.TreeEntryFile(entry)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: %v", p, err)
	}
	if file.Size > limit {
		return nil, status.Errorf(codes.ResourceExhausted, "%s is over %d MiB", p, MaxFetchFileSize>>20)
	}
	r, err := file.Reader()
	if err != nil {
		return nil, status.Errorf(codes.Internal, "%s: %v", p, err)
	}
	defer r.Close()
	return io.ReadAll(io.LimitReader(r, limit))
}
