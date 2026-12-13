package snapshot

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"time"

	"github.com/docker/docker/api/types"
	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/filters"
	"github.com/docker/docker/api/types/volume"
	"github.com/docker/docker/pkg/stdcopy"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// Docker is the part of the Docker client snapshots use. *client.Client implements it.
type Docker interface {
	VolumeInspect(ctx context.Context, volumeID string) (volume.Volume, error)
	VolumeCreate(ctx context.Context, options volume.CreateOptions) (volume.Volume, error)
	VolumeRemove(ctx context.Context, volumeID string, force bool) error
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerStop(ctx context.Context, containerID string, options container.StopOptions) error
	ContainerStart(ctx context.Context, containerID string, options container.StartOptions) error
	ContainerExecCreate(ctx context.Context, container string, options container.ExecOptions) (container.ExecCreateResponse, error)
	ContainerExecAttach(ctx context.Context, execID string, config container.ExecAttachOptions) (types.HijackedResponse, error)
	ContainerExecInspect(ctx context.Context, execID string) (container.ExecInspect, error)
}

// LabelRestoredFrom is set on a volume a restore created: the snapshot it came from.
const LabelRestoredFrom = "unpack.snapshot.restored-from"

// localVolume returns a volume that snapshots can copy: a plain local volume, whose data is a directory on this
// machine. Volumes with driver options (NFS, a device, tmpfs) are refused.
func localVolume(ctx context.Context, d Docker, name string) (volume.Volume, error) {
	v, err := d.VolumeInspect(ctx, name)
	if err != nil {
		return volume.Volume{}, err
	}
	if v.Driver != api.VolumeDriverLocal {
		return volume.Volume{}, fmt.Errorf("volume %q uses the %q driver: only local volumes can be snapshotted",
			name, v.Driver)
	}
	if len(v.Options) > 0 {
		return volume.Volume{}, fmt.Errorf("volume %q has driver options (it mounts something else): only plain "+
			"local volumes can be snapshotted", name)
	}
	if v.Mountpoint == "" {
		return volume.Volume{}, fmt.Errorf("volume %q has no mount point", name)
	}
	return v, nil
}

// mountingContainers returns the containers on this machine that mount the volume. With running, only running ones.
func mountingContainers(ctx context.Context, d Docker, vol string, running bool) ([]container.Summary, error) {
	ctrs, err := d.ContainerList(ctx, container.ListOptions{
		All:     !running,
		Filters: filters.NewArgs(filters.Arg("volume", vol)),
	})
	if err != nil {
		return nil, fmt.Errorf("list containers using volume %q: %w", vol, err)
	}
	return ctrs, nil
}

func containerName(c container.Summary) string {
	if len(c.Names) > 0 {
		return strings.TrimPrefix(c.Names[0], "/")
	}
	return c.ID[:12]
}

func serviceNames(ctrs []container.Summary) []string {
	var names []string
	for _, c := range ctrs {
		if n := c.Labels[api.LabelServiceName]; n != "" && !slices.Contains(names, n) {
			names = append(names, n)
		}
	}
	slices.Sort(names)
	return names
}

// stopContainers stops the containers and returns the ones it stopped. On an error, the ones stopped so far are
// returned too, so they can be started again.
func stopContainers(ctx context.Context, d Docker, ctrs []container.Summary, log func(string)) ([]container.Summary,
	error,
) {
	var stopped []container.Summary
	for _, c := range ctrs {
		log("Stopping " + containerName(c))
		if err := d.ContainerStop(ctx, c.ID, container.StopOptions{}); err != nil {
			return stopped, fmt.Errorf("stop %s: %w", containerName(c), err)
		}
		stopped = append(stopped, c)
	}
	return stopped, nil
}

// startContainers starts every container, even if some fail, and returns the errors joined. It uses its own
// context so a cancelled snapshot still starts what it stopped.
func startContainers(d Docker, ctrs []container.Summary, log func(string)) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	var errs []error
	for _, c := range ctrs {
		log("Starting " + containerName(c))
		if err := d.ContainerStart(ctx, c.ID, container.StartOptions{}); err != nil {
			errs = append(errs, fmt.Errorf("start %s: %w", containerName(c), err))
		}
	}
	return errors.Join(errs...)
}

// hookOutputLimit is how much of a hook's output is kept for the log.
const hookOutputLimit = 64 << 10

// runHook runs a command in a container and waits for it. A non-zero exit is an error. The output goes to log.
// hookContainer finds the container a hook runs in: a running container with that name or ID, or else a running
// container of the service with that name. A service name keeps a schedule working after the service is redeployed
// and its containers get new names.
func hookContainer(ctx context.Context, d Docker, name string) (string, error) {
	if name == "" {
		return "", errors.New("the command needs a container or service to run in")
	}
	ctrs, err := d.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return "", fmt.Errorf("list containers: %w", err)
	}
	var ofService []string
	for _, c := range ctrs {
		if containerName(c) == name || c.ID == name || (len(name) >= 12 && strings.HasPrefix(c.ID, name)) {
			return containerName(c), nil
		}
		if c.Labels[api.LabelServiceName] == name {
			ofService = append(ofService, containerName(c))
		}
	}
	if len(ofService) == 0 {
		return "", fmt.Errorf("no running container or service named %q on this machine", name)
	}
	slices.Sort(ofService)
	return ofService[0], nil
}

func runHook(ctx context.Context, d Docker, ctr string, cmd []string, timeout time.Duration, log func(string)) error {
	if len(cmd) == 0 {
		return errors.New("the hook has no command")
	}
	if timeout <= 0 {
		timeout = 5 * time.Minute
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	ctr, err := hookContainer(ctx, d, ctr)
	if err != nil {
		return err
	}
	log(fmt.Sprintf("Running in %s: %s", ctr, strings.Join(cmd, " ")))
	exec, err := d.ContainerExecCreate(ctx, ctr, container.ExecOptions{
		Cmd: cmd, AttachStdout: true, AttachStderr: true,
	})
	if err != nil {
		return fmt.Errorf("start command in %s: %w", ctr, err)
	}
	resp, err := d.ContainerExecAttach(ctx, exec.ID, container.ExecAttachOptions{})
	if err != nil {
		return fmt.Errorf("attach to command in %s: %w", ctr, err)
	}
	defer resp.Close()

	var out limitedBuffer
	out.limit = hookOutputLimit
	done := make(chan error, 1)
	go func() {
		_, err := stdcopy.StdCopy(&out, &out, resp.Reader)
		done <- err
	}()
	select {
	case <-ctx.Done():
		return fmt.Errorf("command in %s didn't finish within %s", ctr, timeout)
	case err = <-done:
		if err != nil {
			return fmt.Errorf("read command output: %w", err)
		}
	}
	for _, line := range strings.Split(strings.TrimRight(out.String(), "\n"), "\n") {
		if line != "" {
			log("  " + line)
		}
	}
	ins, err := d.ContainerExecInspect(ctx, exec.ID)
	if err != nil {
		return fmt.Errorf("check command result: %w", err)
	}
	if ins.ExitCode != 0 {
		return fmt.Errorf("command in %s exited with code %d", ctr, ins.ExitCode)
	}
	return nil
}

// limitedBuffer keeps the first limit bytes written to it, and drops the rest.
type limitedBuffer struct {
	bytes.Buffer
	limit int
	cut   bool
}

func (b *limitedBuffer) Write(p []byte) (int, error) {
	if room := b.limit - b.Len(); room > 0 {
		b.Buffer.Write(p[:min(len(p), room)])
	}
	if b.Len() >= b.limit && !b.cut {
		b.cut = true
		b.Buffer.WriteString("\n[output cut]\n")
	}
	return len(p), nil
}

var _ io.Writer = (*limitedBuffer)(nil)
