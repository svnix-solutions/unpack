package compose

import (
	"context"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func TestClusterSecrets(t *testing.T) {
	content := `
services:
  web:
    image: nginx
    environment:
      DB_PASSWORD: secret://db
      API_TOKEN: secret://local
      PLAIN: value
    secrets:
      - db
      - source: tls
        target: tls.pem
        uid: "101"
        mode: 0440
      - source: tls
        target: /etc/app/key.pem
secrets:
  db:
    external: true
    name: shop/prod/db_password
  tls:
    external: true
  local:
    environment: LOCAL_TOKEN
`
	t.Setenv("LOCAL_TOKEN", "from-the-client")
	project, err := LoadProjectFromContent(context.Background(), content)
	require.NoError(t, err)
	require.NoError(t, ResolveSecrets(context.Background(), project))

	spec, err := ServiceSpecFromCompose(project, "web")
	require.NoError(t, err)

	c := spec.Container
	assert.Equal(t, api.EnvVars{"API_TOKEN": "from-the-client", "PLAIN": "value"}, c.Env)
	assert.Equal(t, map[string]string{"DB_PASSWORD": "shop/prod/db_password"}, c.SecretEnv)
	mode := os.FileMode(0o440)
	assert.Equal(t, []api.SecretMount{
		{Secret: "shop/prod/db_password", ContainerPath: "/run/secrets/db"},
		{Secret: "tls", ContainerPath: "/run/secrets/tls.pem", Uid: "101", Mode: &mode},
		{Secret: "tls", ContainerPath: "/etc/app/key.pem"},
	}, c.SecretMounts)
	assert.Equal(t, []string{"shop/prod/db_password", "tls"}, c.SecretNames())
	require.NoError(t, spec.Validate())
}

func TestClusterSecretsErrors(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name        string
		content     string
		errContains string
	}{
		{
			name: "file mount of a client secret",
			content: `
services:
  web:
    image: nginx
    secrets: [local]
secrets:
  local:
    environment: HOME
`,
			errContains: "can only be mounted as a file if it's a cluster secret",
		},
		{
			name: "cluster secret in a pre-deploy hook",
			content: `
services:
  web:
    image: nginx
    x-pre_deploy:
      command: migrate
      environment:
        DB_PASSWORD: secret://db
secrets:
  db:
    external: true
`,
			errContains: "set it in the service's environment instead",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			project, err := LoadProjectFromContent(context.Background(), tt.content)
			require.NoError(t, err)
			require.NoError(t, ResolveSecrets(context.Background(), project))
			_, err = ServiceSpecFromCompose(project, "web")
			assert.ErrorContains(t, err, tt.errContains)
		})
	}
}

func TestUntrustedClusterSecrets(t *testing.T) {
	t.Parallel()

	content := []byte(`
name: shop
services:
  web:
    image: nginx
    environment:
      DB_PASSWORD: secret://db
    secrets: [db]
secrets:
  db:
    external: true
`)
	project, _, err := LoadUntrustedProject(context.Background(), content, UntrustedOptions{})
	require.NoError(t, err)
	require.NoError(t, ResolveSecrets(context.Background(), project))
	spec, err := ServiceSpecFromCompose(project, "web")
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"DB_PASSWORD": "db"}, spec.Container.SecretEnv)
	assert.Len(t, spec.Container.SecretMounts, 1)
}
