package store

import (
	"encoding/json"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// TestNormaliseContainerForStore_StripsEnv pins the behaviour that all fields carrying environment variables
// are cleared before a container record is written to the replicated store, regardless of which part of the
// spec they live in. See https://github.com/psviderski/uncloud/issues/422.
func TestNormaliseContainerForStore_StripsEnv(t *testing.T) {
	t.Parallel()

	newContainer := func(preDeploy *api.PreDeployHook) api.ServiceContainer {
		return api.ServiceContainer{
			Container: api.Container{
				InspectResponse: container.InspectResponse{
					Config: &container.Config{
						Env: []string{"CONTROL_TOKEN=control-value-aaa"},
					},
				},
			},
			ServiceSpec: api.ServiceSpec{
				Container: api.ContainerSpec{
					Env: api.EnvVars{"CONTROL_TOKEN": "control-value-aaa"},
				},
				PreDeploy: preDeploy,
			},
		}
	}

	t.Run("service with pre-deploy hook", func(t *testing.T) {
		t.Parallel()

		ctr := newContainer(&api.PreDeployHook{
			Command: []string{"/bin/true"},
			Env:     api.EnvVars{"HOOK_TOKEN": "hook-value-bbb"},
		})

		normaliseContainerForStore(&ctr)

		assert.Nil(t, ctr.Config.Env, "Config.Env should be stripped")
		assert.Nil(t, ctr.ServiceSpec.Container.Env, "ServiceSpec.Container.Env should be stripped")
		require.NotNil(t, ctr.ServiceSpec.PreDeploy, "PreDeploy itself should be left in place")
		assert.Nil(t, ctr.ServiceSpec.PreDeploy.Env, "ServiceSpec.PreDeploy.Env should be stripped")
		// Non-env fields of the hook must survive the normalisation.
		assert.Equal(t, []string{"/bin/true"}, ctr.ServiceSpec.PreDeploy.Command)
	})

	t.Run("service without pre-deploy hook", func(t *testing.T) {
		t.Parallel()

		ctr := newContainer(nil)

		require.NotPanics(t, func() {
			normaliseContainerForStore(&ctr)
		})

		assert.Nil(t, ctr.Config.Env)
		assert.Nil(t, ctr.ServiceSpec.Container.Env)
		assert.Nil(t, ctr.ServiceSpec.PreDeploy)
	})
}

// TestNormaliseContainerForStore_StripsConfigContents checks that configs' contents, which may hold credentials, are
// left out of the replicated store and only their names kept, without changing the caller's spec: the machine keeps
// the whole spec in its own database, and deploys compare against that.
func TestNormaliseContainerForStore_StripsConfigContents(t *testing.T) {
	t.Parallel()

	configs := []api.ConfigSpec{
		{Name: "app-conf", Content: []byte("password = config-value-ccc")},
		{Name: "empty"},
	}
	ctr := api.ServiceContainer{
		Container: api.Container{InspectResponse: container.InspectResponse{Config: &container.Config{}}},
		ServiceSpec: api.ServiceSpec{
			Configs: configs,
			Container: api.ContainerSpec{
				ConfigMounts: []api.ConfigMount{{ConfigName: "app-conf", ContainerPath: "/etc/app.conf"}},
			},
		},
	}

	normaliseContainerForStore(&ctr)

	assert.Equal(t, []api.ConfigSpec{{Name: "app-conf"}, {Name: "empty"}}, ctr.ServiceSpec.Configs)
	assert.Equal(t, []api.ConfigMount{{ConfigName: "app-conf", ContainerPath: "/etc/app.conf"}},
		ctr.ServiceSpec.Container.ConfigMounts, "mounts stay, so the record still says where each config goes")
	assert.Equal(t, "password = config-value-ccc", string(configs[0].Content), "the caller's spec is unchanged")

	data, err := json.Marshal(ctr)
	require.NoError(t, err)
	assert.NotContains(t, string(data), "config-value-ccc")
}
