// Package build implements the Build gRPC service: building Docker images from git repositories on a machine and
// pushing them to other machines in the cluster.
package build

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/docker/docker/client"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

const (
	// DefaultTimeout is how long a build may take when the request doesn't say.
	DefaultTimeout = 30 * time.Minute
	// MaxTimeout is the longest timeout a request may ask for.
	MaxTimeout = 3 * time.Hour
	// commitTagLength is how many characters of the commit SHA the image tag uses.
	commitTagLength = 12
)

// Target is a machine an image can be pushed to.
type Target struct {
	ID   string
	Name string
	// UnregistryAddr is the host:port of the machine's embedded registry on the cluster network.
	UnregistryAddr string
}

// ResolveTargets returns the machines with the given IDs, in the same order, or an error naming an unknown ID.
type ResolveTargets func(ctx context.Context, ids []string) ([]Target, error)

// Server implements pb.BuildServer.
type Server struct {
	pb.UnimplementedBuildServer

	docker client.APIClient
	// machineID returns this machine's ID. The machine keeps the image it builds, so pushes to it are skipped.
	machineID      func() string
	resolveTargets ResolveTargets
	// workDir is where checkouts are made. Empty means the system's temporary directory.
	workDir string
	// slot holds a token while a build runs: one build at a time per machine.
	slot chan struct{}
	// allowLocalRepos lets tests clone from file:// URLs. Never set outside tests: it would let a caller read any
	// repository on the machine.
	allowLocalRepos bool
}

func NewServer(docker client.APIClient, machineID func() string, resolveTargets ResolveTargets) *Server {
	return &Server{
		docker:         docker,
		machineID:      machineID,
		resolveTargets: resolveTargets,
		slot:           make(chan struct{}, 1),
	}
}

func (s *Server) BuildImage(req *pb.BuildImageRequest, stream grpc.ServerStreamingServer[pb.BuildImageEvent]) error {
	opts, err := parseRequest(req, s.allowLocalRepos)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}

	select {
	case s.slot <- struct{}{}:
		defer func() { <-s.slot }()
	default:
		return status.Error(codes.ResourceExhausted, "another build is running on this machine")
	}

	ctx, cancel := context.WithTimeout(stream.Context(), opts.timeout)
	defer cancel()

	// Resolve push targets before the slow work, so a wrong machine ID fails fast.
	var targets []Target
	if ids := s.pushIDs(opts.pushMachineIDs); len(ids) > 0 {
		if targets, err = s.resolveTargets(ctx, ids); err != nil {
			return status.Errorf(codes.InvalidArgument, "push machines: %v", err)
		}
	}

	dir, err := os.MkdirTemp(s.workDir, "unpack-build-")
	if err != nil {
		return status.Errorf(codes.Internal, "create build directory: %v", err)
	}
	defer func() {
		if err := os.RemoveAll(dir); err != nil {
			slog.Error("Failed to remove build directory.", "dir", dir, "err", err)
		}
	}()

	out := &eventSender{stream: stream}
	result, err := s.run(ctx, opts, targets, dir, out)
	if err != nil {
		if errors.Is(ctx.Err(), context.DeadlineExceeded) && stream.Context().Err() == nil {
			return status.Errorf(codes.DeadlineExceeded, "build took longer than %s", opts.timeout)
		}
		if stream.Context().Err() != nil {
			return status.FromContextError(stream.Context().Err()).Err()
		}
		var se interface{ GRPCStatus() *status.Status }
		if errors.As(err, &se) {
			return err
		}
		return status.Error(codes.Aborted, err.Error())
	}

	return out.send(&pb.BuildImageEvent{Event: &pb.BuildImageEvent_Result{Result: result}})
}

func (s *Server) run(ctx context.Context, opts *buildOptions, targets []Target, dir string, out *eventSender) (
	*pb.BuildResult, error,
) {
	if err := out.phase(pb.BuildPhase_CLONING, ""); err != nil {
		return nil, err
	}
	cloned, _, err := clone(ctx, &opts.gitSource, filepath.Join(dir, "repo"), dir, false, out.logf)
	if err != nil {
		return nil, status.Errorf(codes.FailedPrecondition, "clone %s: %v", opts.repoURL, err)
	}
	if err = out.logf("Checked out %s at %s", cloned.ref, cloned.commit); err != nil {
		return nil, err
	}

	if err = out.phase(pb.BuildPhase_BUILDING, ""); err != nil {
		return nil, err
	}
	tags := opts.tags(cloned.commit)
	imageID, err := s.buildImage(ctx, opts, cloned, tags, out)
	if err != nil {
		return nil, err
	}

	result := &pb.BuildResult{
		Commit:  cloned.commit,
		ImageId: imageID,
		Tags:    tags,
		HostKey: cloned.hostKey,
	}
	for _, t := range targets {
		if err = out.phase(pb.BuildPhase_PUSHING, t.ID); err != nil {
			return nil, err
		}
		if err = s.push(ctx, tags, t, out); err != nil {
			return nil, fmt.Errorf("push to machine '%s': %w", t.Name, err)
		}
		result.PushedMachineIds = append(result.PushedMachineIds, t.ID)
		if err = out.pushed(t.ID); err != nil {
			return nil, err
		}
	}

	return result, nil
}

// pushIDs drops this machine and duplicates from the requested push machines.
func (s *Server) pushIDs(ids []string) []string {
	self := s.machineID()
	seen := make(map[string]bool, len(ids))
	var out []string
	for _, id := range ids {
		if id == self || seen[id] {
			continue
		}
		seen[id] = true
		out = append(out, id)
	}
	return out
}

// eventSender sends build events to the stream.
type eventSender struct {
	stream grpc.ServerStreamingServer[pb.BuildImageEvent]
}

func (e *eventSender) send(ev *pb.BuildImageEvent) error {
	if err := e.stream.Send(ev); err != nil {
		return status.Errorf(codes.Canceled, "send build event: %v", err)
	}
	return nil
}

func (e *eventSender) phase(p pb.BuildPhase_Phase, machineID string) error {
	return e.send(&pb.BuildImageEvent{Event: &pb.BuildImageEvent_Phase{
		Phase: &pb.BuildPhase{Phase: p, MachineId: machineID},
	}})
}

func (e *eventSender) pushed(machineID string) error {
	return e.send(&pb.BuildImageEvent{Event: &pb.BuildImageEvent_PushedMachineId{PushedMachineId: machineID}})
}

func (e *eventSender) log(line string) error {
	return e.send(&pb.BuildImageEvent{Event: &pb.BuildImageEvent_Log{Log: line}})
}

func (e *eventSender) logf(format string, args ...any) error {
	return e.log(fmt.Sprintf(format, args...))
}
