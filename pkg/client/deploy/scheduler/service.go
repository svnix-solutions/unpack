package scheduler

import (
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
)

type ServiceScheduler struct {
	state       *ClusterState
	spec        api.ServiceSpec
	constraints []Constraint
}

// NewServiceScheduler creates a new ServiceScheduler with the given cluster state and service specification.
func NewServiceScheduler(state *ClusterState, spec api.ServiceSpec) *ServiceScheduler {
	constraints := constraintsFromSpec(spec)

	return &ServiceScheduler{
		state:       state,
		spec:        spec,
		constraints: constraints,
	}
}

// EligibleMachines returns a list of machines that satisfy all constraints for the next scheduled container.
// Draining machines are never eligible. When only draining machines satisfy the constraints, the error names them.
func (s *ServiceScheduler) EligibleMachines() ([]*Machine, error) {
	var available []*Machine
	var draining []string
	for _, machine := range s.state.Machines {
		if !s.evaluateConstraints(machine) {
			continue
		}
		if machine.Draining {
			draining = append(draining, machine.Info.Name)
			continue
		}
		available = append(available, machine)
	}
	if len(available) == 0 {
		return nil, noMachinesError(draining)
	}
	return available, nil
}

// SatisfyingMachines returns the machines that satisfy all constraints, draining ones included. Global services keep
// their containers on draining machines.
func (s *ServiceScheduler) SatisfyingMachines() ([]*Machine, error) {
	var out []*Machine
	for _, machine := range s.state.Machines {
		if s.evaluateConstraints(machine) {
			out = append(out, machine)
		}
	}
	if len(out) == 0 {
		return nil, noMachinesError(nil)
	}
	return out, nil
}

// noMachinesError is the error when no machine can take a container. draining are the machines that would, but are
// draining.
func noMachinesError(draining []string) error {
	switch len(draining) {
	case 0:
		return errors.New("no machines available that satisfy all constraints")
	case 1:
		return fmt.Errorf("the only machine that satisfies all constraints, %s, is draining: resume it first with "+
			"'unpack machine resume %s'", draining[0], draining[0])
	default:
		slices.Sort(draining)
		return fmt.Errorf("the machines that satisfy all constraints are draining: %s. Resume one first with "+
			"'unpack machine resume'", strings.Join(draining, ", "))
	}
}

func (s *ServiceScheduler) evaluateConstraints(machine *Machine) bool {
	for _, c := range s.constraints {
		if !c.Evaluate(machine) {
			return false
		}
	}
	return true
}

func (s *ServiceScheduler) ScheduleContainer() ([]*pb.MachineInfo, error) {
	// TODO: organise machines in a heap and supply a sort function from the strategy. Each scheduled container
	//  should update the machine and reorder it in the heap.
	return nil, errors.New("not implemented")
}
