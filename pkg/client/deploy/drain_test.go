package deploy

import (
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy/scheduler"
	"github.com/svnix-solutions/unpack/pkg/client/operation"
)

func drainingState() *scheduler.ClusterState {
	return &scheduler.ClusterState{Machines: []*scheduler.Machine{
		{Info: &pb.MachineInfo{Id: "m-1", Name: "machine-1"}, Draining: true},
		{Info: &pb.MachineInfo{Id: "m-2", Name: "machine-2"}},
		{Info: &pb.MachineInfo{Id: "m-3", Name: "machine-3"}},
	}}
}

func runningService(mode string, spec api.ServiceSpec, machines ...string) *api.Service {
	svc := &api.Service{ID: "svc-1", Name: spec.Name, Mode: mode}
	for i, m := range machines {
		ctr := newServiceContainer("c-"+m+"-"+string(rune('a'+i)), container.State{Running: true, Status: "running"})
		ctr.ServiceSpec = spec
		svc.Containers = append(svc.Containers, api.MachineServiceContainer{MachineID: m, Container: ctr})
	}
	return svc
}

// machinesOf returns the machines each kind of operation is on.
func machinesOf(ops []operation.Operation) (run, remove, other []string) {
	for _, op := range ops {
		switch o := op.(type) {
		case *operation.RunContainerOperation:
			run = append(run, o.MachineID)
		case *operation.RemoveContainerOperation:
			remove = append(remove, o.MachineID)
		default:
			other = append(other, op.String())
		}
	}
	return run, remove, other
}

func TestRollingStrategy_DrainingMachine(t *testing.T) {
	t.Parallel()
	spec := api.ServiceSpec{Name: "web", Mode: api.ServiceModeReplicated, Replicas: 2,
		Container: api.ContainerSpec{Image: "nginx"}}

	t.Run("replicated containers move off it", func(t *testing.T) {
		plan, err := (&RollingStrategy{}).Plan(drainingState(), runningService(api.ServiceModeReplicated, spec,
			"m-1", "m-2"), spec)
		require.NoError(t, err)
		run, remove, other := machinesOf(plan.Operations)
		assert.Equal(t, []string{"m-3"}, run)
		assert.Equal(t, []string{"m-1"}, remove)
		assert.Empty(t, other)
	})

	t.Run("a new replicated service avoids it", func(t *testing.T) {
		for range 10 {
			plan, err := (&RollingStrategy{}).Plan(drainingState(), nil, spec)
			require.NoError(t, err)
			run, _, _ := machinesOf(plan.Operations)
			assert.NotContains(t, run, "m-1")
		}
	})

	t.Run("x-machines naming only it fails", func(t *testing.T) {
		s := spec.Clone()
		s.Placement.Machines = []string{"machine-1"}
		_, err := (&RollingStrategy{}).Plan(drainingState(), nil, s)
		require.ErrorContains(t, err, "the only machine that satisfies all constraints, machine-1, is draining")
		require.ErrorContains(t, err, "unpack machine resume machine-1")
	})

	t.Run("a global service keeps its container there and gets no new one", func(t *testing.T) {
		g := spec.Clone()
		g.Mode, g.Replicas = api.ServiceModeGlobal, 0
		plan, err := (&RollingStrategy{}).Plan(drainingState(), runningService(api.ServiceModeGlobal, g, "m-1", "m-2"),
			g)
		require.NoError(t, err)
		run, remove, other := machinesOf(plan.Operations)
		assert.Equal(t, []string{"m-3"}, run)
		assert.Empty(t, remove)
		assert.Empty(t, other)

		plan, err = (&RollingStrategy{}).Plan(drainingState(), nil, g)
		require.NoError(t, err)
		run, _, _ = machinesOf(plan.Operations)
		assert.ElementsMatch(t, []string{"m-2", "m-3"}, run)
	})

	t.Run("a global service on it alone is updated there", func(t *testing.T) {
		g := spec.Clone()
		g.Mode, g.Replicas = api.ServiceModeGlobal, 0
		g.Placement.Machines = []string{"machine-1"}
		updated := g.Clone()
		updated.Container.Image = "nginx:2"
		plan, err := (&RollingStrategy{}).Plan(drainingState(), runningService(api.ServiceModeGlobal, g, "m-1"),
			updated)
		require.NoError(t, err)
		require.Len(t, plan.Operations, 1)
		replace, ok := plan.Operations[0].(*operation.ReplaceContainerOperation)
		require.True(t, ok, "got %s", plan.Operations[0])
		assert.Equal(t, "m-1", replace.MachineID)

		_, err = (&RollingStrategy{}).Plan(drainingState(), nil, g)
		require.ErrorContains(t, err, "machine-1, is draining")
	})
}
