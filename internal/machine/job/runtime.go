package job

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/secret"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
)

// Runtime runs a job's containers. Docker does it on a machine; tests use a fake.
type Runtime interface {
	// Create makes a run's container from the job's spec, pulling its image if needed, and returns its ID.
	Create(ctx context.Context, jobID string, spec api.ServiceSpec) (string, error)
	Start(ctx context.Context, id string) error
	// Wait returns the container's exit code once it exits.
	Wait(ctx context.Context, id string) (int, error)
	// Logs returns the container's output, stdout and stderr together.
	Logs(ctx context.Context, id string) (string, error)
	Stop(ctx context.Context, id string, grace time.Duration) error
	Remove(ctx context.Context, id string) error
	// Leftovers returns the job run containers on this machine, such as those unpackd was running when it stopped.
	Leftovers(ctx context.Context) ([]string, error)
}

// ContainerServer is the machine's Docker API server, which creates service containers with their secrets, configs
// and the cluster's DNS, and removes them with their records.
type ContainerServer interface {
	CreateServiceContainer(context.Context, *pb.CreateServiceContainerRequest) (*pb.CreateContainerResponse, error)
	RemoveServiceContainer(context.Context, *pb.RemoveContainerRequest) (*emptypb.Empty, error)
	PullImageQuiet(ctx context.Context, image string) error
}

// DockerRuntime runs job containers in the machine's Docker.
type DockerRuntime struct {
	Server ContainerServer
	Client client.APIClient
}

func (d DockerRuntime) Create(ctx context.Context, jobID string, spec api.ServiceSpec) (string, error) {
	suffix, err := secret.RandomAlphaNumeric(4)
	if err != nil {
		return "", err
	}
	specJSON, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	req := &pb.CreateServiceContainerRequest{
		ServiceId:     jobID,
		ServiceSpec:   specJSON,
		ContainerName: fmt.Sprintf("%s-run-%s", spec.Name, suffix),
		ContainerType: pb.CreateServiceContainerRequest_JOB,
	}
	if spec.Container.PullPolicy == api.PullPolicyAlways {
		if err = d.Server.PullImageQuiet(ctx, spec.Container.Image); err != nil {
			return "", fmt.Errorf("pull image %s: %w", spec.Container.Image, err)
		}
	}
	resp, err := d.Server.CreateServiceContainer(ctx, req)
	if err != nil && spec.Container.PullPolicy != api.PullPolicyNever && spec.Container.PullPolicy != api.PullPolicyAlways &&
		status.Code(err) == codes.NotFound && strings.Contains(err.Error(), "No such image") {
		// The image isn't on this machine yet.
		if err = d.Server.PullImageQuiet(ctx, spec.Container.Image); err != nil {
			return "", fmt.Errorf("pull image %s: %w", spec.Container.Image, err)
		}
		resp, err = d.Server.CreateServiceContainer(ctx, req)
	}
	if err != nil {
		return "", errors.New(status.Convert(err).Message())
	}
	var created container.CreateResponse
	if err = json.Unmarshal(resp.Response, &created); err != nil {
		return "", fmt.Errorf("read created container: %w", err)
	}
	return created.ID, nil
}

func (d DockerRuntime) Start(ctx context.Context, id string) error {
	return d.Client.ContainerStart(ctx, id, container.StartOptions{})
}

func (d DockerRuntime) Wait(ctx context.Context, id string) (int, error) {
	waitCh, errCh := d.Client.ContainerWait(ctx, id, container.WaitConditionNotRunning)
	select {
	case res := <-waitCh:
		if res.Error != nil && res.Error.Message != "" {
			return int(res.StatusCode), errors.New(res.Error.Message)
		}
		return int(res.StatusCode), nil
	case err := <-errCh:
		return -1, err
	}
}

func (d DockerRuntime) Logs(ctx context.Context, id string) (string, error) {
	rc, err := d.Client.ContainerLogs(ctx, id, container.LogsOptions{ShowStdout: true, ShowStderr: true})
	if err != nil {
		return "", err
	}
	defer rc.Close()
	var out tailBuffer
	inspect, err := d.Client.ContainerInspect(ctx, id)
	if err == nil && inspect.Config != nil && inspect.Config.Tty {
		_, err = io.Copy(&out, rc)
	} else {
		_, err = stdcopy.StdCopy(&out, &out, rc)
	}
	return out.String(), err
}

func (d DockerRuntime) Stop(ctx context.Context, id string, grace time.Duration) error {
	secs := int(grace.Seconds())
	return d.Client.ContainerStop(ctx, id, container.StopOptions{Timeout: &secs})
}

func (d DockerRuntime) Remove(ctx context.Context, id string) error {
	opts, err := json.Marshal(container.RemoveOptions{Force: true, RemoveVolumes: true})
	if err != nil {
		return err
	}
	_, err = d.Server.RemoveServiceContainer(ctx, &pb.RemoveContainerRequest{Id: id, Options: opts})
	if status.Code(err) == codes.NotFound {
		return nil
	}
	return err
}

func (d DockerRuntime) Leftovers(ctx context.Context) ([]string, error) {
	ctrs, err := d.Client.ContainerList(ctx, container.ListOptions{
		All:     true,
		Filters: filters.NewArgs(filters.Arg("label", api.LabelHook+"="+api.LabelHookJob)),
	})
	if err != nil {
		return nil, err
	}
	ids := make([]string, len(ctrs))
	for i, c := range ctrs {
		ids[i] = c.ID
	}
	return ids, nil
}

// tailBuffer keeps the last maxRunLog bytes written to it.
type tailBuffer struct {
	buf       bytes.Buffer
	truncated bool
}

func (t *tailBuffer) Write(p []byte) (int, error) {
	n := len(p)
	t.buf.Write(p)
	if over := t.buf.Len() - maxRunLog; over > 0 {
		t.buf.Next(over)
		b := append([]byte(nil), t.buf.Bytes()...)
		t.buf.Reset()
		t.buf.Write(b)
		t.truncated = true
	}
	return n, nil
}

func (t *tailBuffer) String() string {
	if t.truncated {
		return "…" + t.buf.String()
	}
	return t.buf.String()
}
