package drain

import (
	"context"
	"slices"
	"testing"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/volume"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy"
	"github.com/svnix-solutions/unpack/pkg/client/operation"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// fakeCluster implements what draining uses. The embedded interface panics on anything else.
type fakeCluster struct {
	deploy.Client
	machines api.MachineMembersList
	volumes  []api.MachineVolume
	services []api.Service
	jobs     []api.Job
	metrics  []*pb.MachineCurrentMetrics

	stopped, started []string
	paused           map[string]bool
}

func (f *fakeCluster) ListMachines(context.Context, *api.MachineFilter) (api.MachineMembersList, error) {
	return f.machines, nil
}

func (f *fakeCluster) ListVolumes(context.Context, *api.VolumeFilter) ([]api.MachineVolume, error) {
	return f.volumes, nil
}

func (f *fakeCluster) ListServices(context.Context) ([]api.Service, error) { return f.services, nil }
func (f *fakeCluster) ListJobs(context.Context) ([]api.Job, error)         { return f.jobs, nil }

func (f *fakeCluster) PutJob(_ context.Context, j api.Job) (api.Job, error) {
	for i := range f.jobs {
		if f.jobs[i].Name == j.Name {
			f.jobs[i].MachineID = j.MachineID
		}
	}
	return j, nil
}

func (f *fakeCluster) PauseJob(_ context.Context, name string, paused bool) (api.Job, error) {
	if !slices.ContainsFunc(f.jobs, func(j api.Job) bool { return j.Name == name }) {
		return api.Job{}, api.ErrNotFound
	}
	f.paused[name] = paused
	return api.Job{Name: name, Paused: paused}, nil
}

func (f *fakeCluster) CurrentMetrics(context.Context, []string) ([]*pb.MachineCurrentMetrics, error) {
	return f.metrics, nil
}

func (f *fakeCluster) PutMachineDrain(_ context.Context, d *pb.MachineDrain) (*pb.MachineDrain, error) {
	for _, m := range f.machines {
		if m.Machine.Id == d.MachineId {
			if m.Drain != nil {
				d.Since = m.Drain.Since
			} else {
				d.Since = timestamppb.Now()
			}
			m.Drain = d
		}
	}
	return d, nil
}

func (f *fakeCluster) RemoveMachineDrain(_ context.Context, id string) error {
	for _, m := range f.machines {
		if m.Machine.Id == id {
			m.Drain = nil
		}
	}
	return nil
}

func (f *fakeCluster) StopContainer(_ context.Context, _, id string, _ container.StopOptions) error {
	f.stopped = append(f.stopped, id)
	return nil
}

func (f *fakeCluster) StartContainer(_ context.Context, _, id string) error {
	f.started = append(f.started, id)
	return nil
}

func member(id, name string) *pb.MachineMember {
	return &pb.MachineMember{Machine: &pb.MachineInfo{Id: id, Name: name}, State: pb.MachineMember_UP}
}

func service(id, name, mode string, spec api.ServiceSpec, machines ...string) api.Service {
	spec.Name, spec.Mode = name, mode
	svc := api.Service{ID: id, Name: name, Mode: mode}
	for _, m := range machines {
		state := container.State{Running: true, Status: "running"}
		svc.Containers = append(svc.Containers, api.MachineServiceContainer{MachineID: m,
			Container: api.ServiceContainer{ServiceSpec: spec, Container: api.Container{
				InspectResponse: container.InspectResponse{
					ContainerJSONBase: &container.ContainerJSONBase{ID: name + "-on-" + m, State: &state},
					Config:            &container.Config{},
				},
			}}})
	}
	return svc
}

func withVolume(spec api.ServiceSpec) api.ServiceSpec {
	spec.Container.VolumeMounts = []api.VolumeMount{{VolumeName: "data", ContainerPath: "/data"}}
	spec.Volumes = []api.VolumeSpec{{Name: "data", Type: api.VolumeTypeVolume}}
	return spec
}

func newCluster() *fakeCluster {
	base := api.ServiceSpec{Container: api.ContainerSpec{Image: "nginx"}}
	job := func(name, machine string, spec api.ServiceSpec) api.Job {
		spec.Name = name
		spec.Job = &api.JobSpec{Schedule: "@daily"}
		return api.Job{Name: name, MachineID: machine, Spec: spec}
	}
	gib := float64(1 << 30)
	machineMetrics := func(id string, used float64, containers map[string]float64) *pb.MachineCurrentMetrics {
		mm := &pb.MachineCurrentMetrics{Metadata: &pb.Metadata{MachineId: id}, Entities: []*pb.EntityMetrics{{
			Entity: &pb.MetricsEntity{Kind: pb.MetricsEntity_MACHINE, Id: "machine"},
			Values: map[string]float64{"mem_used": used, "mem_total": 4 * gib},
		}}}
		for cid, mem := range containers {
			mm.Entities = append(mm.Entities, &pb.EntityMetrics{
				Entity: &pb.MetricsEntity{Kind: pb.MetricsEntity_CONTAINER, Id: cid},
				Values: map[string]float64{"mem_used": mem},
			})
		}
		return mm
	}
	return &fakeCluster{
		machines: api.MachineMembersList{member("m1", "node-1"), member("m2", "node-2")},
		volumes:  []api.MachineVolume{{MachineID: "m1", Volume: volume.Volume{Name: "data"}}},
		services: []api.Service{
			service("s-web", "web", api.ServiceModeReplicated, base, "m1", "m2"),
			service("s-caddy", "caddy", api.ServiceModeGlobal, base, "m1", "m2"),
			service("s-db", "db", api.ServiceModeReplicated, withVolume(base), "m1"),
			service("s-api", "api", api.ServiceModeReplicated, base, "m2"),
		},
		jobs: []api.Job{
			job("report", "m1", base),
			job("backup", "m1", withVolume(base)),
			job("elsewhere", "m2", base),
		},
		metrics: []*pb.MachineCurrentMetrics{
			machineMetrics("m1", 2*gib, map[string]float64{"web-on-m1": 0.5 * gib}),
			machineMetrics("m2", 3.5*gib, nil),
		},
		paused: map[string]bool{},
	}
}

func TestStart(t *testing.T) {
	ctx := context.Background()
	f := newCluster()
	p, err := Start(ctx, f, "node-1")
	require.NoError(t, err)
	require.NotNil(t, f.machines[0].Drain, "marked as draining first")
	assert.False(t, p.AlreadyDraining)

	require.Len(t, p.Moves, 1)
	assert.Equal(t, "web", p.Moves[0].ServiceName)
	var runs, removes []string
	for _, op := range p.Moves[0].Operations {
		switch o := op.(type) {
		case *operation.RunContainerOperation:
			runs = append(runs, o.MachineID)
		case *operation.RemoveContainerOperation:
			removes = append(removes, o.Container.ID)
		default:
			t.Fatalf("unexpected operation %s", op)
		}
	}
	assert.Equal(t, []string{"m2"}, runs)
	assert.Equal(t, []string{"web-on-m1"}, removes)

	assert.Equal(t, []Service{{ID: "s-caddy", Name: "caddy"}}, p.Stays)
	require.Len(t, p.Pinned, 1)
	assert.Equal(t, "db", p.Pinned[0].Name)
	assert.Equal(t, []string{"db-on-m1"}, p.Pinned[0].Containers)
	assert.Equal(t, "its volume data is on this machine", p.Pinned[0].Reason)

	require.Len(t, p.Jobs, 1)
	assert.Equal(t, "report", p.Jobs[0].Job.Name)
	assert.Equal(t, "node-2", p.Jobs[0].MachineName)
	require.Len(t, p.PinnedJobs, 1)
	assert.Equal(t, PinnedJob{Name: "backup", Reason: "its volume data is on this machine"}, p.PinnedJobs[0])

	assert.Equal(t, []string{"node-2 would use about 100% of its memory (4.0 GiB of 4.0 GiB)"}, p.Warnings)

	// Without stopping what can't move, nothing happens; cancelling makes the machine active again.
	require.ErrorIs(t, p.Execute(ctx, f, false), ErrPinned)
	assert.Empty(t, f.stopped)
	require.NoError(t, Cancel(ctx, f, p))
	assert.Nil(t, f.machines[0].Drain)
}

func TestExecuteAndResume(t *testing.T) {
	ctx := context.Background()
	f := newCluster()
	f.services = slices.DeleteFunc(f.services, func(s api.Service) bool { return s.Name == "web" })
	p, err := Start(ctx, f, "m1")
	require.NoError(t, err)
	assert.Empty(t, p.Warnings)

	require.NoError(t, p.Execute(ctx, f, true))
	assert.Equal(t, []string{"db-on-m1"}, f.stopped)
	assert.Equal(t, map[string]bool{"backup": true}, f.paused)
	assert.Equal(t, "m2", f.jobs[0].MachineID, "report moved")
	d := f.machines[0].Drain
	require.NotNil(t, d)
	assert.Equal(t, []string{"backup"}, d.PausedJobs)
	require.Len(t, d.StoppedContainers, 1)
	assert.Equal(t, "s-db", d.StoppedContainers[0].ServiceId)

	// Draining again keeps the record, and cancelling it leaves the machine draining.
	again, err := Start(ctx, f, "node-1")
	require.NoError(t, err)
	assert.True(t, again.AlreadyDraining)
	require.NoError(t, Cancel(ctx, f, again))
	require.NotNil(t, f.machines[0].Drain)
	assert.Len(t, f.machines[0].Drain.StoppedContainers, 1)

	r, err := Resume(ctx, f, "node-1")
	require.NoError(t, err)
	assert.Equal(t, []string{"db-on-m1"}, f.started)
	assert.Equal(t, []string{"backup"}, r.Unpaused)
	assert.False(t, f.paused["backup"])
	assert.Nil(t, f.machines[0].Drain)

	_, err = Resume(ctx, f, "node-1")
	require.ErrorContains(t, err, "isn't draining")
}

func TestStartRefusesADownMachine(t *testing.T) {
	f := newCluster()
	f.machines[0].State = pb.MachineMember_DOWN
	_, err := Start(context.Background(), f, "node-1")
	require.ErrorContains(t, err, "is down")
	assert.Nil(t, f.machines[0].Drain)
}
