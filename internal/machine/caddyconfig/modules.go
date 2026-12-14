package caddyconfig

import (
	"bytes"
	"context"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/client"
	"github.com/docker/docker/pkg/stdcopy"
)

// ModuleLister lists the non-standard Caddy modules in a container, as `caddy list-modules --skip-standard` does.
type ModuleLister func(ctx context.Context, containerID string) ([]string, error)

// DockerModuleLister runs `caddy list-modules` in the container with Docker.
func DockerModuleLister(docker client.APIClient) ModuleLister {
	return func(ctx context.Context, containerID string) ([]string, error) {
		ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
		defer cancel()
		exec, err := docker.ContainerExecCreate(ctx, containerID, container.ExecOptions{
			Cmd:          []string{"caddy", "list-modules", "--skip-standard"},
			AttachStdout: true,
			AttachStderr: true,
		})
		if err != nil {
			return nil, fmt.Errorf("create exec: %w", err)
		}
		att, err := docker.ContainerExecAttach(ctx, exec.ID, container.ExecAttachOptions{})
		if err != nil {
			return nil, fmt.Errorf("attach to exec: %w", err)
		}
		defer att.Close()
		var stdout, stderr bytes.Buffer
		if _, err = stdcopy.StdCopy(&stdout, &stderr, att.Reader); err != nil {
			return nil, fmt.Errorf("read output: %w", err)
		}
		insp, err := docker.ContainerExecInspect(ctx, exec.ID)
		if err != nil {
			return nil, fmt.Errorf("inspect exec: %w", err)
		}
		if insp.ExitCode != 0 {
			return nil, fmt.Errorf("caddy list-modules exited with %d: %s", insp.ExitCode,
				strings.TrimSpace(stderr.String()))
		}
		var mods []string
		for _, l := range strings.Split(stdout.String(), "\n") {
			l = strings.TrimSpace(l)
			// The output ends with counts such as "  Standard modules: 120".
			if l != "" && !strings.Contains(l, " ") {
				mods = append(mods, l)
			}
		}
		return mods, nil
	}
}

// moduleCache remembers a container's modules: they can't change while it runs.
type moduleCache struct {
	mu        sync.Mutex
	container string
	modules   []string
}

func (c *moduleCache) get(ctx context.Context, list ModuleLister, containerID string) ([]string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.container == containerID && c.modules != nil {
		return c.modules, nil
	}
	mods, err := list(ctx, containerID)
	if err != nil {
		return nil, err
	}
	c.container, c.modules = containerID, mods
	return mods, nil
}

// dnsProvidersIn returns the DNS providers among Caddy modules, by provider name.
func dnsProvidersIn(modules []string) []string {
	var out []string
	for _, m := range modules {
		if p, ok := strings.CutPrefix(m, "dns.providers."); ok {
			out = append(out, p)
		}
	}
	return out
}
