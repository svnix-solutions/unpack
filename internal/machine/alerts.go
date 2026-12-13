package machine

import (
	"context"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/alert"
	"github.com/svnix-solutions/unpack/internal/machine/cluster"
	"github.com/svnix-solutions/unpack/internal/machine/store"
)

// alertCluster is what the alert rules read about the cluster: its machines as this machine sees them, and the
// containers in the cluster store.
type alertCluster struct {
	cluster *cluster.Cluster
	store   *store.Store
}

func (a alertCluster) Members(ctx context.Context) ([]alert.Member, error) {
	resp, err := a.cluster.ListMachines(ctx, nil)
	if err != nil {
		return nil, err
	}
	out := make([]alert.Member, 0, len(resp.Machines))
	for _, m := range resp.Machines {
		if m.Machine == nil {
			continue
		}
		out = append(out, alert.Member{
			ID: m.Machine.Id, Name: m.Machine.Name,
			Up: m.State == pb.MachineMember_UP, Down: m.State == pb.MachineMember_DOWN,
		})
	}
	return out, nil
}

func (a alertCluster) Containers(ctx context.Context, machineIDs ...string) ([]alert.Container, error) {
	recs, err := a.store.ListContainers(ctx, store.ListOptions{MachineIDs: machineIDs})
	if err != nil {
		return nil, err
	}
	out := make([]alert.Container, 0, len(recs))
	for _, r := range recs {
		out = append(out, alert.Container{MachineID: r.MachineID, Container: r.Container})
	}
	return out, nil
}
