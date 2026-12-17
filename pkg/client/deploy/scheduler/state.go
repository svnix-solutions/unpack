package scheduler

import (
	"context"
	"fmt"
	"slices"

	"github.com/docker/docker/api/types/volume"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// ClusterState represents the current and planned state of machines and their resources in the cluster.
type ClusterState struct {
	Machines []*Machine
}

type Machine struct {
	Info *pb.MachineInfo
	// Draining machines take no new containers, jobs or volumes. Containers of global services that are already
	// there stay.
	Draining         bool
	Volumes          []volume.Volume
	ScheduledVolumes []api.VolumeSpec
}

type Client interface {
	api.MachineClient
	api.VolumeClient
}

// InspectClusterState creates a new cluster state by inspecting the machines using the cluster client.
func InspectClusterState(ctx context.Context, cli Client) (*ClusterState, error) {
	// TODO: refactor to get all the details in one broadcast call to machine API,
	//  e.g. InspectMachine with include options.
	machineMembers, err := cli.ListMachines(ctx, &api.MachineFilter{Available: true})
	if err != nil {
		return nil, fmt.Errorf("list machines: %w", err)
	}
	volumes, err := cli.ListVolumes(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("list volumes: %w", err)
	}

	var machines []*Machine
	for _, m := range machineMembers {
		machine := &Machine{
			Info:     m.Machine,
			Draining: m.Drain != nil,
		}

		for _, v := range volumes {
			if v.MachineID == m.Machine.Id {
				machine.Volumes = append(machine.Volumes, v.Volume)
			}
		}

		machines = append(machines, machine)
	}

	return &ClusterState{
		Machines: machines,
	}, nil
}

// Machine returns the machine with the given name or ID from the cluster state.
func (s *ClusterState) Machine(nameOrID string) (*Machine, bool) {
	for _, m := range s.Machines {
		if m.Info.Id == nameOrID || m.Info.Name == nameOrID {
			return m, true
		}
	}
	return nil, false
}

// DrainingNames returns the names of the draining machines among the given IDs, sorted.
func (s *ClusterState) DrainingNames(ids []string) []string {
	var names []string
	for _, m := range s.Machines {
		if m.Draining && slices.Contains(ids, m.Info.Id) {
			names = append(names, m.Info.Name)
		}
	}
	slices.Sort(names)
	return names
}

// MachineName returns the machine name by ID from the cluster state. If the id is not found, ("", false) is returned.
func (s *ClusterState) MachineName(id string) (string, bool) {
	if m, ok := s.Machine(id); ok {
		return m.Info.Name, true
	}
	return "", false
}
