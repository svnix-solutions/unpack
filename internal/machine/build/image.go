package build

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/docker/cli/cli/command/image/build"
	dockerbuild "github.com/docker/docker/api/types/build"
	"github.com/docker/docker/pkg/jsonmessage"
	"github.com/moby/go-archive"
)

// buildImage builds the checkout with the machine's Docker (BuildKit) and returns the image ID.
func (s *Server) buildImage(ctx context.Context, opts *buildOptions, co *checkout, tags []string, out *eventSender) (
	string, error,
) {
	contextDir, err := insideDir(co.dir, filepath.FromSlash(opts.contextPath))
	if err != nil {
		return "", fmt.Errorf("context path %q: %w", opts.contextPath, err)
	}
	notFound := fmt.Errorf("Dockerfile %q not found in the build context %q", opts.dockerfile, opts.contextPath)
	dockerfile, err := insideDir(contextDir, filepath.FromSlash(opts.dockerfile))
	if errors.Is(err, errNotFound) {
		return "", notFound
	}
	if err != nil {
		return "", fmt.Errorf("Dockerfile %q: %w", opts.dockerfile, err)
	}
	if fi, err := os.Stat(dockerfile); err != nil || !fi.Mode().IsRegular() {
		return "", notFound
	}

	excludes, err := build.ReadDockerignore(contextDir)
	if err != nil {
		return "", fmt.Errorf("read .dockerignore: %w", err)
	}
	excludes = build.TrimBuildFilesFromExcludes(excludes, opts.dockerfile, false)
	tarball, err := archive.TarWithOptions(contextDir, &archive.TarOptions{
		ExcludePatterns: excludes,
		ChownOpts:       &archive.ChownOpts{UID: 0, GID: 0},
	})
	if err != nil {
		return "", fmt.Errorf("archive build context: %w", err)
	}
	defer tarball.Close()

	buildArgs := make(map[string]*string, len(opts.buildArgs))
	for k, v := range opts.buildArgs {
		buildArgs[k] = &v
	}

	resp, err := s.docker.ImageBuild(ctx, tarball, dockerbuild.ImageBuildOptions{
		Version:    dockerbuild.BuilderBuildKit,
		Tags:       tags,
		Dockerfile: opts.dockerfile,
		BuildArgs:  buildArgs,
		Target:     opts.target,
		Remove:     true,
		Labels: map[string]string{
			"org.opencontainers.image.source":   sourceURL(opts),
			"org.opencontainers.image.revision": co.commit,
		},
	})
	if err != nil {
		return "", fmt.Errorf("start build: %w", err)
	}
	defer resp.Body.Close()

	return readBuildOutput(resp.Body, out)
}

// readBuildOutput forwards the build's progress as log lines and returns the built image's ID.
func readBuildOutput(body io.Reader, out *eventSender) (string, error) {
	var (
		imageID string
		trace   = newTraceRenderer()
	)
	dec := json.NewDecoder(body)
	for {
		var msg jsonmessage.JSONMessage
		if err := dec.Decode(&msg); err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", fmt.Errorf("read build output: %w", err)
		}

		if msg.Error != nil {
			for _, line := range trace.flush() {
				if err := out.log(line); err != nil {
					return "", err
				}
			}
			return "", fmt.Errorf("build failed: %s", msg.Error.Message)
		}

		var lines []string
		switch {
		case msg.Aux != nil && msg.ID == "moby.buildkit.trace":
			var data []byte
			if err := json.Unmarshal(*msg.Aux, &data); err != nil {
				return "", fmt.Errorf("decode build progress: %w", err)
			}
			rendered, err := trace.render(data)
			if err != nil {
				return "", fmt.Errorf("decode build progress: %w", err)
			}
			lines = rendered
		case msg.Aux != nil && msg.ID == "moby.image.id":
			var res dockerbuild.Result
			if err := json.Unmarshal(*msg.Aux, &res); err != nil {
				return "", fmt.Errorf("decode image ID: %w", err)
			}
			imageID = res.ID
		case msg.Stream != "":
			lines = splitLines(msg.Stream)
		}

		for _, line := range lines {
			if err := out.log(line); err != nil {
				return "", err
			}
		}
	}

	for _, line := range trace.flush() {
		if err := out.log(line); err != nil {
			return "", err
		}
	}
	if imageID == "" {
		return "", errors.New("the build finished without an image ID")
	}
	return imageID, nil
}

var errNotFound = errors.New("not found in the repository")

// insideDir joins rel to base and checks that the result, with symlinks resolved, is still inside base. A repository
// could otherwise point the build context at any directory on the machine through a symlink.
func insideDir(base, rel string) (string, error) {
	realBase, err := filepath.EvalSymlinks(base)
	if err != nil {
		return "", err
	}
	p, err := filepath.EvalSymlinks(filepath.Join(base, rel))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errNotFound
		}
		return "", err
	}
	r, err := filepath.Rel(realBase, p)
	if err != nil || r == ".." || strings.HasPrefix(r, ".."+string(filepath.Separator)) {
		return "", errors.New("leaves the repository")
	}
	return p, nil
}

// sourceURL is the repository URL for the image's source label: never with credentials.
func sourceURL(opts *buildOptions) string {
	if opts.endpoint.Protocol == "ssh" {
		return opts.repoURL
	}
	ep := *opts.endpoint
	ep.User, ep.Password = "", ""
	return ep.String()
}

func splitLines(s string) []string {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return nil
	}
	return strings.Split(s, "\n")
}
