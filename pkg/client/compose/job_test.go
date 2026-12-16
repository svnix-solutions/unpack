package compose

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"github.com/svnix-solutions/unpack/pkg/client/deploy"
	"github.com/svnix-solutions/unpack/pkg/client/deploy/scheduler"
)

func TestJobExtensions(t *testing.T) {
	tests := []struct {
		name    string
		yaml    string
		want    *api.JobSpec
		wantErr string
	}{
		{
			name: "schedule only",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "0 3 * * *"
`,
			want: &api.JobSpec{Schedule: "0 3 * * *"},
		},
		{
			name: "all extensions",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    x-timezone: Europe/Berlin
    x-timeout: 30m
    x-catch-up: false
`,
			want: &api.JobSpec{Schedule: "@daily", TimeZone: "Europe/Berlin", Timeout: 30 * time.Minute,
				CatchUp: new(bool)},
		},
		{
			name: "timeout in seconds",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@hourly"
    x-timeout: 90
`,
			want: &api.JobSpec{Schedule: "@hourly", Timeout: 90 * time.Second},
		},
		{
			name: "a service",
			yaml: `
services:
  web:
    image: nginx
`,
		},
		{
			name: "timeout without a schedule",
			yaml: `
services:
  web:
    image: nginx
    x-timeout: 5m
`,
			wantErr: "x-timeout needs x-schedule",
		},
		{
			name: "bad cron",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "every day"
`,
			wantErr: "cron",
		},
		{
			name: "bad time zone",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    x-timezone: Mars/Olympus
`,
			wantErr: "Mars/Olympus",
		},
		{
			name: "global",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    deploy:
      mode: global
`,
			wantErr: "global mode",
		},
		{
			name: "replicas",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    deploy:
      replicas: 3
`,
			wantErr: "replicas",
		},
		{
			name: "published port",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    x-ports:
      - report.example.com:80/https
`,
			wantErr: "ports",
		},
		{
			name: "bad timeout",
			yaml: `
services:
  report:
    image: busybox
    x-schedule: "@daily"
    x-timeout: forever
`,
			wantErr: "x-timeout",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			project, err := LoadProjectFromContent(context.Background(), tt.yaml)
			require.NoError(t, err)
			name := project.ServiceNames()[0]
			spec, err := ServiceSpecFromCompose(project, name)
			if tt.wantErr != "" {
				require.Error(t, err)
				assert.Contains(t, err.Error(), tt.wantErr)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tt.want, spec.Job)
			if tt.want != nil {
				assert.Equal(t, api.ServiceModeJob, spec.Mode)
				assert.Zero(t, spec.Replicas)
			}
		})
	}
}

// jobsClient is a cluster with services and jobs. Calls it doesn't fake panic.
type jobsClient struct {
	Client
	services map[string]bool
	jobs     []api.Job
	put      []api.Job
}

func (c *jobsClient) InspectService(_ context.Context, name string) (api.Service, error) {
	if c.services[name] {
		return api.Service{Name: name}, nil
	}
	return api.Service{}, api.ErrNotFound
}

func (c *jobsClient) ListJobs(context.Context) ([]api.Job, error) { return c.jobs, nil }

func (c *jobsClient) PutJob(_ context.Context, j api.Job) (api.Job, error) {
	c.put = append(c.put, j)
	return j, nil
}

func jobDeployment(cli *jobsClient, machines ...string) *Deployment {
	state := &scheduler.ClusterState{}
	for _, m := range machines {
		state.Machines = append(state.Machines, &scheduler.Machine{Info: &pb.MachineInfo{Id: m + "-id", Name: m}})
	}
	return &Deployment{Client: cli, SpecResolver: &deploy.ServiceSpecResolver{}, state: state}
}

func jobSpecFor(name string) api.ServiceSpec {
	return api.ServiceSpec{Name: name, Mode: api.ServiceModeJob, Job: &api.JobSpec{Schedule: "@daily"},
		Container: api.ContainerSpec{Image: "busybox"}}
}

func TestPlanJobs(t *testing.T) {
	ctx := context.Background()
	cli := &jobsClient{}
	d := jobDeployment(cli, "node1", "node2")

	// New jobs spread over the machines with the fewest jobs.
	ops, err := d.planJobs(ctx, []api.ServiceSpec{jobSpecFor("a"), jobSpecFor("b"), jobSpecFor("c")})
	require.NoError(t, err)
	require.Len(t, ops, 3)
	assert.Equal(t, []string{"node1", "node2", "node1"}, []string{ops[0].MachineName, ops[1].MachineName,
		ops[2].MachineName})
	assert.Nil(t, ops[0].Existing)
	assert.Contains(t, ops[0].Format(), "create job")
	assert.Equal(t, api.PullPolicyMissing, ops[0].Spec.Container.PullPolicy, "the spec is resolved")
	plan := Plan{Jobs: ops}
	require.NoError(t, plan.Execute(ctx, cli))
	require.Len(t, cli.put, 3)
	assert.Equal(t, "node2-id", cli.put[1].MachineID)

	// Deployed again unchanged, nothing to do; a changed one stays on its machine.
	for _, op := range ops {
		// Stored jobs come back through JSON.
		b, err := json.Marshal(op.Spec)
		require.NoError(t, err)
		var spec api.ServiceSpec
		require.NoError(t, json.Unmarshal(b, &spec))
		cli.jobs = append(cli.jobs, api.Job{Name: op.Spec.Name, MachineID: op.MachineID, Spec: spec})
	}
	changed := jobSpecFor("b")
	changed.Job.Schedule = "@hourly"
	ops, err = d.planJobs(ctx, []api.ServiceSpec{jobSpecFor("a"), changed, jobSpecFor("c")})
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.Equal(t, "node2", ops[0].MachineName)
	assert.NotNil(t, ops[0].Existing)
	assert.Contains(t, ops[0].Format(), "update job")

	// A job whose machine no longer suits it moves.
	pinned := jobSpecFor("a")
	pinned.Placement.Machines = []string{"node2"}
	ops, err = d.planJobs(ctx, []api.ServiceSpec{pinned})
	require.NoError(t, err)
	require.Len(t, ops, 1)
	assert.Equal(t, "node2-id", ops[0].MachineID)
	assert.Contains(t, ops[0].Format(), "move job")

	// A job can't take a service's name, nor a service a job's.
	cli.services = map[string]bool{"web": true}
	_, err = d.planJobs(ctx, []api.ServiceSpec{jobSpecFor("web")})
	assert.ErrorContains(t, err, "'web' is a service")
	err = d.checkNotJobs(ctx, []api.ServiceSpec{{Name: "a"}})
	assert.ErrorContains(t, err, "'a' is a scheduled job")
	assert.NoError(t, d.checkNotJobs(ctx, []api.ServiceSpec{{Name: "web"}}))
}
