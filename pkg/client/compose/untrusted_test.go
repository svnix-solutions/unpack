package compose

import (
	"context"
	"os"
	"path/filepath"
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
