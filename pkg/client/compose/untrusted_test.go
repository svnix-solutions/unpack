package compose

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestLoadUntrustedProject(t *testing.T) {
	ctx := context.Background()

	t.Run("loads a plain file", func(t *testing.T) {
		project, _, err := LoadUntrustedProject(ctx, []byte(`
name: shop
services:
  web:
    image: nginx:${TAG:-latest}
    environment:
      GREETING: ${GREETING}
    configs:
      - source: page
        target: /usr/share/nginx/html/index.html
configs:
  page:
    content: hello
`), UntrustedOptions{Env: map[string]string{"GREETING": "hi"}})
		require.NoError(t, err)
		assert.Equal(t, "shop", project.Name)
		web := project.Services["web"]
		assert.Equal(t, "nginx:latest", web.Image)
		assert.Equal(t, "hi", *web.Environment["GREETING"])
	})

	t.Run("name", func(t *testing.T) {
		const file = "services:\n  web:\n    image: nginx\n"
		_, _, err := LoadUntrustedProject(ctx, []byte(file), UntrustedOptions{})
		assert.ErrorContains(t, err, "needs a name")

		project, _, err := LoadUntrustedProject(ctx, []byte("name: a\n"+file), UntrustedOptions{Name: "b"})
		require.NoError(t, err)
		assert.Equal(t, "b", project.Name)

		_, _, err = LoadUntrustedProject(ctx, []byte(file), UntrustedOptions{Name: "Not Valid"})
		assert.Error(t, err)
	})

	t.Run("reads nothing from this process or machine", func(t *testing.T) {
		t.Setenv("UNPACK_TEST_SECRET", "leaked")
		t.Setenv("COMPOSE_PROFILES", "debug")
		dir := t.TempDir()
		require.NoError(t, os.WriteFile(filepath.Join(dir, ".env"), []byte("FROM_DOTENV=leaked\n"), 0o600))
		t.Chdir(dir)

		project, _, err := LoadUntrustedProject(ctx, []byte(`
name: shop
services:
  web:
    image: nginx
    environment:
      A: ${UNPACK_TEST_SECRET:-unset}
      B: ${FROM_DOTENV:-unset}
      UNPACK_TEST_SECRET:
  debug:
    image: busybox
    profiles: [debug]
`), UntrustedOptions{})
		require.NoError(t, err)
		web := project.Services["web"]
		assert.Equal(t, "unset", *web.Environment["A"])
		assert.Equal(t, "unset", *web.Environment["B"])
		assert.Nil(t, web.Environment["UNPACK_TEST_SECRET"])
		assert.NotContains(t, project.Services, "debug")
	})

	t.Run("environment secrets come from Env", func(t *testing.T) {
		project, _, err := LoadUntrustedProject(ctx, []byte(`
name: shop
services:
  web:
    image: nginx
    environment:
      TOKEN: secret://token
secrets:
  token:
    environment: TOKEN
`), UntrustedOptions{Env: map[string]string{"TOKEN": "s3cret"}})
		require.NoError(t, err)
		require.NoError(t, ResolveSecrets(ctx, project))
		assert.Equal(t, "s3cret", *project.Services["web"].Environment["TOKEN"])
	})

	refused := map[string]string{
		"include": `
include: [/etc/other.yaml]
services: {web: {image: nginx}}`,
		"env_file": `
services: {web: {image: nginx, env_file: /etc/passwd}}`,
		"env_file in a merge key": `
x-base: &base
  env_file: /etc/passwd
services:
  web:
    <<: *base
    image: nginx`,
		"env_file in a merged list": `
x-a: &a {restart: always}
x-b: &b {env_file: [/etc/passwd]}
services:
  web:
    <<: [*a, *b]
    image: nginx`,
		"service by alias": `
x-svc: &svc {image: nginx, env_file: /etc/passwd}
services:
  web: *svc`,
		"label_file": `
services: {web: {image: nginx, label_file: /etc/passwd}}`,
		"build": `
services: {web: {image: app, build: .}}`,
		"extends from a file": `
services: {web: {extends: {file: /etc/other.yaml, service: x}}}`,
		"extends from a file through a merge key": `
x-ext: &ext {file: /etc/other.yaml, service: x}
services:
  web:
    extends:
      <<: *ext`,
		"secret file": `
services: {web: {image: nginx, secrets: [key]}}
secrets: {key: {file: /etc/ssh/ssh_host_ed25519_key}}`,
		"secret command": `
services: {web: {image: nginx, secrets: [key]}}
secrets: {key: {x-command: cat /etc/passwd}}`,
		"secret driver": `
services: {web: {image: nginx, secrets: [key]}}
secrets: {key: {driver: exec, driver_opts: {command: id}}}`,
		"config file": `
services: {web: {image: nginx, configs: [c]}}
configs: {c: {file: /etc/passwd}}`,
		"image template": `
services: {web: {image: "app:{{gitsha 7}}"}}`,
		"no image": `
services: {web: {command: [sleep, "1"]}}`,
		"not a mapping": `- a`,
		"empty":         ``,
	}
	for name, file := range refused {
		t.Run("refuses "+name, func(t *testing.T) {
			_, _, err := LoadUntrustedProject(ctx, []byte(file), UntrustedOptions{Name: "shop"})
			require.Error(t, err)
			t.Log(err)
			// Anything that reads a file must be refused before loading, which already reads it.
			if name != "image template" && name != "no image" && name != "not a mapping" && name != "empty" {
				assert.Contains(t, err.Error(), "is not allowed here")
			}
		})
	}
}

func TestLoadUntrustedProjectOverrides(t *testing.T) {
	ctx := context.Background()
	base := []byte(`
name: shop
services:
  web:
    image: nginx
    environment: {MODE: dev, KEEP: "1"}
`)

	t.Run("merged in order", func(t *testing.T) {
		project, _, err := LoadUntrustedProject(ctx, base, UntrustedOptions{Overrides: [][]byte{
			[]byte("services:\n  web:\n    environment: {MODE: staging}\n"),
			[]byte("name: shop-prod\nservices:\n  web:\n    environment: {MODE: '${MODE}'}\n  worker:\n    image: app\n"),
		}, Env: map[string]string{"MODE": "prod"}})
		require.NoError(t, err)
		assert.Equal(t, "shop-prod", project.Name, "a later file's name wins")
		web := project.Services["web"]
		assert.Equal(t, "prod", *web.Environment["MODE"])
		assert.Equal(t, "1", *web.Environment["KEEP"])
		assert.Contains(t, project.Services, "worker")
	})

	t.Run("held to the same limits", func(t *testing.T) {
		_, _, err := LoadUntrustedProject(ctx, base, UntrustedOptions{Overrides: [][]byte{
			[]byte("services:\n  web:\n    image: nginx\n"),
			[]byte("services:\n  web:\n    env_file: /etc/passwd\n"),
		}})
		assert.ErrorContains(t, err, "override file 2: service 'web': 'env_file' is not allowed here")
	})

	t.Run("an option's name still wins", func(t *testing.T) {
		project, _, err := LoadUntrustedProject(ctx, base, UntrustedOptions{Name: "other",
			Overrides: [][]byte{[]byte("name: shop-prod\n")}})
		require.NoError(t, err)
		assert.Equal(t, "other", project.Name)
	})
}

func TestLoadUntrustedProjectBuilds(t *testing.T) {
	ctx := context.Background()
	file := []byte(`
name: shop
services:
  web:
    image: acme/web:latest
    build:
      context: ./web
      dockerfile: docker/Dockerfile.prod
      args:
        VERSION: ${VERSION}
        UNSET:
  api:
    build: ../api
  db:
    image: postgres:17
`)
	override := []byte("services:\n  web:\n    build:\n      target: prod\n")

	t.Run("each build is replaced with the image the caller gives", func(t *testing.T) {
		got := map[string]UntrustedBuild{}
		project, warnings, err := LoadUntrustedProject(ctx, file, UntrustedOptions{
			Overrides: [][]byte{override},
			Env:       map[string]string{"VERSION": "1.2"},
			Build: func(service string, b UntrustedBuild) (string, error) {
				got[service] = b
				return "built/" + service + ":abc", nil
			},
		})
		require.NoError(t, err)
		assert.Empty(t, warnings)
		assert.Equal(t, map[string]UntrustedBuild{
			"web": {Context: "web", Dockerfile: "docker/Dockerfile.prod", Args: map[string]string{"VERSION": "1.2"},
				Target: "prod", Image: "acme/web:latest"},
			"api": {Context: "../api", Dockerfile: "Dockerfile"},
		}, got)
		assert.Equal(t, "built/web:abc", project.Services["web"].Image)
		assert.Nil(t, project.Services["web"].Build)
		assert.Equal(t, "built/api:abc", project.Services["api"].Image)
		assert.Equal(t, "postgres:17", project.Services["db"].Image)
	})

	t.Run("the caller can refuse a build", func(t *testing.T) {
		_, _, err := LoadUntrustedProject(ctx, file, UntrustedOptions{
			Build: func(service string, b UntrustedBuild) (string, error) {
				if strings.HasPrefix(b.Context, "../") {
					return "", errors.New("the build context leaves the repository")
				}
				return "x", nil
			},
		})
		assert.ErrorContains(t, err, "service 'api': the build context leaves the repository")
	})

	t.Run("ignored and refused parts", func(t *testing.T) {
		image := func(string, UntrustedBuild) (string, error) { return "x", nil }
		_, warnings, err := LoadUntrustedProject(ctx, []byte(`
name: shop
services:
  web:
    build: {context: ., tags: [a:1], no_cache: true}
`), UntrustedOptions{Build: image})
		require.NoError(t, err)
		assert.Equal(t, []string{"service 'web': build 'no_cache', 'tags' ignored: images are built with only " +
			"'context', 'dockerfile', 'args' and 'target'"}, warnings)

		for name, build := range map[string]string{
			"dockerfile_inline":   "{context: ., dockerfile_inline: 'FROM scratch'}",
			"additional_contexts": "{context: ., additional_contexts: {x: ../x}}",
			"ssh":                 "{context: ., ssh: [default]}",
			"secrets":             "{context: ., secrets: [s]}",
			"a remote context":    "https://github.com/acme/web.git#main",
			"an absolute file":    "{context: ., dockerfile: /etc/Dockerfile}",
		} {
			_, _, err := LoadUntrustedProject(ctx, []byte("name: shop\nservices:\n  web:\n    build: "+build+
				"\nsecrets: {s: {external: true}}\n"), UntrustedOptions{Build: image})
			assert.Error(t, err, name)
			t.Log(name, err)
		}
	})

	t.Run("still refused without Build", func(t *testing.T) {
		_, _, err := LoadUntrustedProject(ctx, file, UntrustedOptions{})
		assert.ErrorContains(t, err, "'build' is not allowed here")
	})
}
