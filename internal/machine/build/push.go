package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"time"

	"github.com/docker/docker/api/types/image"
	"github.com/docker/docker/api/types/registry"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/svnix-solutions/unpack/internal/proxy"
)

const pushCleanupTimeout = 30 * time.Second

// push uploads the tags to the target machine's embedded registry (unregistry), the way `unpack build --push` does
// from a laptop. Docker only talks plain HTTP to registries on loopback, so a proxy on 127.0.0.1 forwards to the
// target's registry on the cluster network.
func (s *Server) push(ctx context.Context, tags []string, t Target, out *eventSender) error {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return fmt.Errorf("listen for the registry proxy: %w", err)
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second}
	p := &proxy.Proxy{
		Listener:    listener,
		RemoteAddr:  t.UnregistryAddr,
		DialContext: dialer.DialContext,
		OnError: func(err error) {
			if !proxy.IsConnectionClosedError(err) {
				slog.Warn("Registry proxy connection failed.", "machine", t.Name, "err", err)
			}
		},
	}
	proxyCtx, stopProxy := context.WithCancel(ctx)
	defer stopProxy()
	go func() {
		if err := p.Run(proxyCtx); err != nil && proxyCtx.Err() == nil {
			slog.Warn("Registry proxy stopped.", "machine", t.Name, "err", err)
		}
	}()

	emptyAuth, err := registry.EncodeAuthConfig(registry.AuthConfig{})
	if err != nil {
		return err
	}
	port := listener.Addr().(*net.TCPAddr).Port

	for _, tag := range tags {
		pushTag := fmt.Sprintf("127.0.0.1:%d/%s", port, tag)
		if err = s.docker.ImageTag(ctx, tag, pushTag); err != nil {
			return fmt.Errorf("tag image for push: %w", err)
		}
		err = func() error {
			defer func() {
				cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), pushCleanupTimeout)
				defer cancel()
				if _, err := s.docker.ImageRemove(cleanupCtx, pushTag, image.RemoveOptions{}); err != nil {
					slog.Warn("Failed to remove the temporary push tag.", "tag", pushTag, "err", err)
				}
			}()

			body, err := s.docker.ImagePush(ctx, pushTag, image.PushOptions{RegistryAuth: emptyAuth})
			if err != nil {
				return err
			}
			defer body.Close()
			return readPushOutput(body)
		}()
		if err != nil {
			return fmt.Errorf("push %s: %w", tag, err)
		}
		if err = out.logf("Pushed %s to %s", tag, t.Name); err != nil {
			return err
		}
	}
	return nil
}

// readPushOutput reads a push's progress to the end and returns the error it reports, if any.
func readPushOutput(body io.Reader) error {
	dec := json.NewDecoder(body)
	for {
		var msg jsonmessage.JSONMessage
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("read push output: %w", err)
		}
		if msg.Error != nil {
			return errors.New(msg.Error.Message)
		}
	}
}
