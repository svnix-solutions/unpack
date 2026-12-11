package machine

import (
	"context"
	"fmt"
	"net"
	"strconv"

	"github.com/svnix-solutions/unpack/internal/machine/build"
	"github.com/svnix-solutions/unpack/internal/machine/cluster"
	"github.com/svnix-solutions/unpack/internal/machine/constants"
	"github.com/svnix-solutions/unpack/internal/machine/network"
)

// buildTargets resolves machine IDs to the addresses of their embedded registries, for pushing built images.
func buildTargets(c *cluster.Cluster) build.ResolveTargets {
	return func(ctx context.Context, ids []string) ([]build.Target, error) {
		resp, err := c.ListMachines(ctx, nil)
		if err != nil {
			return nil, fmt.Errorf("list machines: %w", err)
		}
		byID := make(map[string]build.Target, len(resp.Machines))
		for _, mm := range resp.Machines {
			m := mm.Machine
			if m == nil || m.Network == nil || m.Network.Subnet == nil {
				continue
			}
			subnet, err := m.Network.Subnet.ToPrefix()
			if err != nil {
				continue
			}
			addr := net.JoinHostPort(network.MachineIP(subnet).String(), strconv.Itoa(constants.UnregistryPort))
			byID[m.Id] = build.Target{ID: m.Id, Name: m.Name, UnregistryAddr: addr}
		}

		targets := make([]build.Target, 0, len(ids))
		for _, id := range ids {
			t, ok := byID[id]
			if !ok {
				return nil, fmt.Errorf("no machine with ID %q", id)
			}
			targets = append(targets, t)
		}
		return targets, nil
	}
}
