package build

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"google.golang.org/protobuf/types/known/durationpb"
)

func TestParseRequest(t *testing.T) {
	valid := func() *pb.BuildImageRequest {
		return &pb.BuildImageRequest{RepoUrl: "https://github.com/acme/app.git", Image: "app"}
	}
	sshKey := &pb.GitAuth{Method: &pb.GitAuth_Ssh{Ssh: &pb.GitSSHAuth{PrivateKey: "key"}}}
	token := &pb.GitAuth{Method: &pb.GitAuth_Token{Token: &pb.GitTokenAuth{Token: "t"}}}

	t.Run("defaults", func(t *testing.T) {
		opts, err := parseRequest(valid(), false)
		require.NoError(t, err)
		assert.Equal(t, ".", opts.contextPath)
		assert.Equal(t, "Dockerfile", opts.dockerfile)
		assert.Equal(t, DefaultTimeout, opts.timeout)
		assert.Equal(t, []string{"app:0123456789ab"}, opts.tags("0123456789abcdef0123456789abcdef01234567"))
	})

	t.Run("accepted", func(t *testing.T) {
		for name, edit := range map[string]func(r *pb.BuildImageRequest){
			"scp-like ssh with key": func(r *pb.BuildImageRequest) { r.RepoUrl = "git@github.com:acme/app.git"; r.Auth = sshKey },
			"ssh url":               func(r *pb.BuildImageRequest) { r.RepoUrl = "ssh://git@example.com:2222/app"; r.Auth = sshKey },
			"https with token":      func(r *pb.BuildImageRequest) { r.Auth = token },
			"registry image":        func(r *pb.BuildImageRequest) { r.Image = "ghcr.io/acme/app" },
			"nested paths": func(r *pb.BuildImageRequest) {
				r.ContextPath = "services/api/"
				r.Dockerfile = "docker/Dockerfile.prod"
			},
			"commit ref":  func(r *pb.BuildImageRequest) { r.Ref = "0123456789abcdef0123456789abcdef01234567" },
			"branch ref":  func(r *pb.BuildImageRequest) { r.Ref = "feature/x-1" },
			"extra tag":   func(r *pb.BuildImageRequest) { r.ExtraTag = "latest" },
			"build arg":   func(r *pb.BuildImageRequest) { r.BuildArgs = map[string]string{"GO_VERSION": "1.25"} },
			"timeout":     func(r *pb.BuildImageRequest) { r.Timeout = durationpb.New(time.Hour) },
			"zero timout": func(r *pb.BuildImageRequest) { r.Timeout = durationpb.New(0) },
		} {
			r := valid()
			edit(r)
			_, err := parseRequest(r, false)
			assert.NoError(t, err, name)
		}
	})

	t.Run("rejected", func(t *testing.T) {
		for name, edit := range map[string]func(r *pb.BuildImageRequest){
			"no url":             func(r *pb.BuildImageRequest) { r.RepoUrl = "" },
			"http":               func(r *pb.BuildImageRequest) { r.RepoUrl = "http://example.com/app.git" },
			"git protocol":       func(r *pb.BuildImageRequest) { r.RepoUrl = "git://example.com/app.git" },
			"local path":         func(r *pb.BuildImageRequest) { r.RepoUrl = "/srv/repos/app" },
			"file url":           func(r *pb.BuildImageRequest) { r.RepoUrl = "file:///srv/repos/app" },
			"credentials in url": func(r *pb.BuildImageRequest) { r.RepoUrl = "https://user:pw@example.com/app.git" },
			"ssh key over https": func(r *pb.BuildImageRequest) { r.Auth = sshKey },
			"token over ssh":     func(r *pb.BuildImageRequest) { r.RepoUrl = "git@github.com:acme/app.git"; r.Auth = token },
			"empty token": func(r *pb.BuildImageRequest) {
				r.Auth = &pb.GitAuth{Method: &pb.GitAuth_Token{Token: &pb.GitTokenAuth{}}}
			},
			"ref like an option":  func(r *pb.BuildImageRequest) { r.Ref = "--upload-pack=evil" },
			"ref with spaces":     func(r *pb.BuildImageRequest) { r.Ref = "a b" },
			"absolute context":    func(r *pb.BuildImageRequest) { r.ContextPath = "/etc" },
			"context leaves repo": func(r *pb.BuildImageRequest) { r.ContextPath = "a/../../b" },
			"dockerfile leaves":   func(r *pb.BuildImageRequest) { r.Dockerfile = "../Dockerfile" },
			"dockerfile is dir":   func(r *pb.BuildImageRequest) { r.Dockerfile = "." },
			"no image":            func(r *pb.BuildImageRequest) { r.Image = "" },
			"image with tag":      func(r *pb.BuildImageRequest) { r.Image = "app:v1" },
			"bad image":           func(r *pb.BuildImageRequest) { r.Image = "App" },
			"bad extra tag":       func(r *pb.BuildImageRequest) { r.ExtraTag = "-x" },
			"bad build arg":       func(r *pb.BuildImageRequest) { r.BuildArgs = map[string]string{"A-B": "1"} },
			"bad target":          func(r *pb.BuildImageRequest) { r.Target = "x y" },
			"short timeout":       func(r *pb.BuildImageRequest) { r.Timeout = durationpb.New(time.Second) },
			"long timeout":        func(r *pb.BuildImageRequest) { r.Timeout = durationpb.New(24 * time.Hour) },
		} {
			r := valid()
			edit(r)
			_, err := parseRequest(r, false)
			assert.Error(t, err, name)
		}
	})

	t.Run("file urls only in tests", func(t *testing.T) {
		r := valid()
		r.RepoUrl = "file:///srv/repos/app"
		_, err := parseRequest(r, true)
		assert.NoError(t, err)
	})

	t.Run("extra tag same as commit tag", func(t *testing.T) {
		r := valid()
		r.ExtraTag = "0123456789ab"
		opts, err := parseRequest(r, false)
		require.NoError(t, err)
		assert.Equal(t, []string{"app:0123456789ab"}, opts.tags("0123456789abcdef0123456789abcdef01234567"))
	})
}
