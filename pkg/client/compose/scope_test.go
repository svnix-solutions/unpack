package compose

import (
	"context"
	"testing"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/pkg/api"
)

const scopeFile = `
services:
  web:
    image: web:1
    depends_on: [db]
    links: [db, "cache:kv"]
    volumes:
      - data:/data
      - shared:/shared
      - named:/named
  db:
    image: postgres:17
    deploy:
      labels:
        team: shop
  cache:
    image: valkey/valkey:8
    network_mode: service:db
volumes:
  data:
  shared:
    external: true
  named:
    name: fixed-name
`

func TestScopeProject(t *testing.T) {
	ctx := context.Background()
	load := func(t *testing.T, name, content string) *types.Project {
		t.Helper()
		project, _, err := LoadUntrustedProject(ctx, []byte(content), UntrustedOptions{Name: name})
		require.NoError(t, err)
		return project
	}

	t.Run("names services and volumes after the project", func(t *testing.T) {
		p := load(t, "shop-staging", scopeFile)
		require.NoError(t, ScopeProject(p))

		assert.ElementsMatch(t, []string{"shop-staging-web", "shop-staging-db", "shop-staging-cache"},
			p.ServiceNames())
		web := p.Services["shop-staging-web"]
		assert.Equal(t, "shop-staging-web", web.Name)
		assert.Contains(t, web.DependsOn, "shop-staging-db")
		assert.Equal(t, []string{"shop-staging-db:db", "shop-staging-cache:kv"}, web.Links)
		assert.Equal(t, "service:shop-staging-db", p.Services["shop-staging-cache"].NetworkMode)

		assert.Equal(t, "shop-staging-data", p.Volumes["data"].Name)
		assert.Equal(t, "shared", p.Volumes["shared"].Name, "external volumes are shared")
		assert.Equal(t, "fixed-name", p.Volumes["named"].Name, "a volume with a name keeps it")

		spec, err := ServiceSpecFromCompose(p, "shop-staging-db")
		require.NoError(t, err)
		assert.Equal(t, "shop-staging-db", spec.Name)
		assert.Equal(t, map[string]string{"team": "shop", api.LabelProject: "shop-staging",
			api.LabelProjectService: "db"}, spec.Labels)

		spec, err = ServiceSpecFromCompose(p, "shop-staging-web")
		require.NoError(t, err)
		vol, ok := spec.Volume("data")
		require.True(t, ok)
		assert.Equal(t, "shop-staging-data", vol.VolumeOptions.Name)
	})

	t.Run("the scope survives the rendered file being loaded again", func(t *testing.T) {
		p := load(t, "shop-staging", scopeFile)
		require.NoError(t, ScopeProject(p))
		rendered, err := p.MarshalYAML()
		require.NoError(t, err)

		again := load(t, "shop-staging", string(rendered))
		spec, err := ServiceSpecFromCompose(again, "shop-staging-web")
		require.NoError(t, err)
		assert.Equal(t, "shop-staging", spec.Labels[api.LabelProject])
		assert.Equal(t, "web", spec.Labels[api.LabelProjectService])
		vol, ok := spec.Volume("data")
		require.True(t, ok)
		assert.Equal(t, "shop-staging-data", vol.VolumeOptions.Name)
	})

	t.Run("refused", func(t *testing.T) {
		p := load(t, "a-very-long-project-name-for-an-app-and-its-environment", `
services:
  a-long-service-name:
    image: busybox
`)
		err := ScopeProject(p)
		assert.ErrorContains(t, err, "use a shorter project name")

		p = load(t, "shop", `
services:
  web:
    image: busybox
    x-unpack-scope: {project: shop-production, service: web}
`)
		assert.ErrorContains(t, ScopeProject(p), "is set by Unpack")

		p = load(t, "shop", `
services:
  web:
    image: busybox
    x-unpack-scope: {project: shop-production}
`)
		_, err = ServiceSpecFromCompose(p, "web")
		assert.ErrorContains(t, err, "project and service are required")
	})

	t.Run("unscoped services have no scope labels", func(t *testing.T) {
		p := load(t, "shop", scopeFile)
		spec, err := ServiceSpecFromCompose(p, "db")
		require.NoError(t, err)
		assert.Equal(t, map[string]string{"team": "shop"}, spec.Labels)
	})
}
