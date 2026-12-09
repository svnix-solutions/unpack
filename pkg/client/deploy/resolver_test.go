package deploy

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/pkg/api"
)

func TestResolveIngressPortWithoutHostname(t *testing.T) {
	spec := api.ServiceSpec{
		Name:      "web",
		Container: api.ContainerSpec{Image: "nginx"},
		Ports:     []api.PortSpec{{ContainerPort: 80, Protocol: api.ProtocolHTTPS, Mode: api.PortModeIngress}},
	}

	t.Run("no cluster domain", func(t *testing.T) {
		_, err := (&ServiceSpecResolver{}).Resolve(spec)
		require.Error(t, err)
		assert.Contains(t, err.Error(), "ingress port 80/https needs a hostname")
		assert.Contains(t, err.Error(), "'unpack dns set'")
		assert.Contains(t, err.Error(), "web.<cluster domain>")
	})

	t.Run("cluster domain set", func(t *testing.T) {
		resolved, err := (&ServiceSpecResolver{ClusterDomain: "apps.example.com"}).Resolve(spec)
		require.NoError(t, err)
		require.Len(t, resolved.Ports, 1)
		assert.Equal(t, "web.apps.example.com", resolved.Ports[0].Hostname)
	})
}
