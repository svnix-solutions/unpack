package client

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/types/known/durationpb"
)

// BuildImage builds an image from a git repository on the machine (name or ID) and pushes it to opts.PushMachines.
// onEvent, if not nil, gets the build's progress as it happens. Cancelling ctx stops the build. If the build fails
// after pushing to some machines, the result with the error lists them in PushedMachineIDs.
func (cli *Client) BuildImage(
	ctx context.Context, machine string, opts api.BuildImageOptions, onEvent func(api.BuildEvent),
) (api.BuildResult, error) {
	auth, err := gitAuth(opts.SSHKey, opts.KnownHosts, opts.Token, opts.TokenUser)
	if err != nil {
		return api.BuildResult{}, err
	}
	req := &pb.BuildImageRequest{
		RepoUrl:     opts.RepoURL,
		Auth:        auth,
		Ref:         opts.Ref,
		ContextPath: opts.ContextPath,
		Dockerfile:  opts.Dockerfile,
		BuildArgs:   opts.BuildArgs,
		Target:      opts.Target,
		Image:       opts.Image,
		ExtraTag:    opts.ExtraTag,
	}
	if opts.Timeout > 0 {
		req.Timeout = durationpb.New(opts.Timeout)
	}
	if len(opts.PushMachines) > 0 {
		machines, err := cli.ListMachines(ctx, &api.MachineFilter{NamesOrIDs: opts.PushMachines})
		if err != nil {
			return api.BuildResult{}, fmt.Errorf("find push machines: %w", err)
		}
		for _, m := range machines {
			req.PushMachineIds = append(req.PushMachineIds, m.Machine.Id)
		}
	}

	stream, err := cli.build.BuildImage(ProxySingleMachineContext(ctx, machine), req)
	if err != nil {
		return api.BuildResult{}, err
	}
	var pushed []string
	for {
		ev, err := stream.Recv()
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = errors.New("the build ended without a result")
			}
			return api.BuildResult{PushedMachineIDs: pushed}, err
		}
		switch e := ev.Event.(type) {
		case *pb.BuildImageEvent_Result:
			r := e.Result
			return api.BuildResult{
				Commit:           r.Commit,
				ImageID:          r.ImageId,
				Tags:             r.Tags,
				PushedMachineIDs: r.PushedMachineIds,
				HostKey:          r.HostKey,
			}, nil
		case *pb.BuildImageEvent_Phase:
			if onEvent != nil {
				onEvent(api.BuildEvent{Phase: buildPhaseFromProto(e.Phase.Phase), MachineID: e.Phase.MachineId})
			}
		case *pb.BuildImageEvent_Log:
			if onEvent != nil {
				onEvent(api.BuildEvent{Log: e.Log})
			}
		case *pb.BuildImageEvent_PushedMachineId:
			pushed = append(pushed, e.PushedMachineId)
			if onEvent != nil {
				onEvent(api.BuildEvent{PushedMachineID: e.PushedMachineId})
			}
		}
	}
}

// FetchFiles reads files from a git repository at a ref on the machine (name or ID). An empty machine is the one the
// client is connected to. The machine clones the repository and removes the clone afterwards.
func (cli *Client) FetchFiles(
	ctx context.Context, machine string, opts api.FetchFilesOptions,
) (api.FetchedFiles, error) {
	auth, err := gitAuth(opts.SSHKey, opts.KnownHosts, opts.Token, opts.TokenUser)
	if err != nil {
		return api.FetchedFiles{}, err
	}
	req := &pb.FetchFilesRequest{RepoUrl: opts.RepoURL, Auth: auth, Ref: opts.Ref, Paths: opts.Paths}
	if opts.Timeout > 0 {
		req.Timeout = durationpb.New(opts.Timeout)
	}

	if machine == "" {
		ctx = metadata.NewOutgoingContext(ctx, outgoingMetadataWithoutProxyTargets(ctx))
	} else {
		ctx = ProxySingleMachineContext(ctx, machine)
	}
	resp, err := cli.build.FetchFiles(ctx, req)
	if err != nil {
		return api.FetchedFiles{}, err
	}
	out := api.FetchedFiles{Commit: resp.Commit, HostKey: resp.HostKey, Files: make(map[string][]byte, len(resp.Files))}
	for _, f := range resp.Files {
		out.Paths = append(out.Paths, f.Path)
		out.Files[f.Path] = f.Content
	}
	return out, nil
}

// gitAuth returns the request auth for an SSH key or a token, or nil for neither.
func gitAuth(sshKey, knownHosts, token, tokenUser string) (*pb.GitAuth, error) {
	switch {
	case sshKey != "" && token != "":
		return nil, errors.New("give an SSH key or a token, not both")
	case sshKey != "":
		return &pb.GitAuth{Method: &pb.GitAuth_Ssh{Ssh: &pb.GitSSHAuth{PrivateKey: sshKey, KnownHosts: knownHosts}}}, nil
	case token != "":
		return &pb.GitAuth{Method: &pb.GitAuth_Token{Token: &pb.GitTokenAuth{Username: tokenUser, Token: token}}}, nil
	}
	return nil, nil
}

func buildPhaseFromProto(p pb.BuildPhase_Phase) api.BuildPhase {
	switch p {
	case pb.BuildPhase_CLONING:
		return api.BuildPhaseCloning
	case pb.BuildPhase_BUILDING:
		return api.BuildPhaseBuilding
	case pb.BuildPhase_PUSHING:
		return api.BuildPhasePushing
	}
	return ""
}
