package client

import (
	"context"
	"errors"
	"fmt"
	"io"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/protobuf/types/known/durationpb"
)

// BuildImage builds an image from a git repository on the machine (name or ID) and pushes it to opts.PushMachines.
// onEvent, if not nil, gets the build's progress as it happens. Cancelling ctx stops the build. If the build fails
// after pushing to some machines, the result with the error lists them in PushedMachineIDs.
func (cli *Client) BuildImage(
	ctx context.Context, machine string, opts api.BuildImageOptions, onEvent func(api.BuildEvent),
) (api.BuildResult, error) {
	req := &pb.BuildImageRequest{
		RepoUrl:     opts.RepoURL,
		Ref:         opts.Ref,
		ContextPath: opts.ContextPath,
		Dockerfile:  opts.Dockerfile,
		BuildArgs:   opts.BuildArgs,
		Target:      opts.Target,
		Image:       opts.Image,
		ExtraTag:    opts.ExtraTag,
	}
	switch {
	case opts.SSHKey != "" && opts.Token != "":
		return api.BuildResult{}, errors.New("give an SSH key or a token, not both")
	case opts.SSHKey != "":
		req.Auth = &pb.GitAuth{Method: &pb.GitAuth_Ssh{Ssh: &pb.GitSSHAuth{
			PrivateKey: opts.SSHKey, KnownHosts: opts.KnownHosts,
		}}}
	case opts.Token != "":
		req.Auth = &pb.GitAuth{Method: &pb.GitAuth_Token{Token: &pb.GitTokenAuth{
			Username: opts.TokenUser, Token: opts.Token,
		}}}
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
