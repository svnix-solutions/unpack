package upgrade

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/pkg/api"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/types/known/timestamppb"
)

func init() { pollEvery = time.Millisecond }

type fakeMachine struct {
	info    *pb.MachineInfo
	down    bool
	list    *pb.ListReleasesResponse
	listErr error
	// fail makes the upgrade fail, rolled back.
	fail bool
	// unreachable is how many status calls fail while the machine restarts.
	unreachable int
	status      *pb.UpgradeStatus
}

type fakeClient struct {
	machines  []*fakeMachine
	connected string
	order     []string
}

func (c *fakeClient) get(id string) *fakeMachine {
	for _, m := range c.machines {
		if m.info.Id == id {
			return m
		}
	}
	panic("no machine " + id)
}

func (c *fakeClient) ListMachines(context.Context, *api.MachineFilter) (api.MachineMembersList, error) {
	var out api.MachineMembersList
	for _, m := range c.machines {
		state := pb.MachineMember_UP
		if m.down {
			state = pb.MachineMember_DOWN
		}
		out = append(out, &pb.MachineMember{Machine: m.info, State: state})
	}
	return out, nil
}

func (c *fakeClient) ConnectedMachine(context.Context) (*pb.MachineInfo, error) {
	return c.get(c.connected).info, nil
}

func (c *fakeClient) ListReleases(_ context.Context, id string) (*pb.ListReleasesResponse, error) {
	m := c.get(id)
	return m.list, m.listErr
}

func (c *fakeClient) UpgradeDaemon(_ context.Context, id, version string) (*pb.UpgradeStatus, error) {
	m := c.get(id)
	c.order = append(c.order, m.info.Name)
	m.status = &pb.UpgradeStatus{State: pb.UpgradeStatus_RESTARTING, FromVersion: m.info.DaemonVersion,
		ToVersion: version, StartedAt: timestamppb.Now()}
	return m.status, nil
}

func (c *fakeClient) UpgradeStatus(_ context.Context, id string) (*pb.UpgradeStatus, error) {
	m := c.get(id)
	if m.unreachable > 0 {
		m.unreachable--
		return nil, status.Error(codes.Unavailable, "connection refused")
	}
	st := proto.Clone(m.status).(*pb.UpgradeStatus)
	if m.fail {
		st.State = pb.UpgradeStatus_FAILED
		st.Error = "the new unpackd didn't come up: exit status 1. " + st.FromVersion + " is running again"
		st.RolledBack = true
	} else {
		st.State = pb.UpgradeStatus_SUCCEEDED
	}
	return st, nil
}

func machine(id, name, version string, releases ...string) *fakeMachine {
	resp := &pb.ListReleasesResponse{Version: version, CanUpgrade: true}
	for _, r := range releases {
		resp.Releases = append(resp.Releases, &pb.Release{Version: r})
	}
	return &fakeMachine{info: &pb.MachineInfo{Id: id, Name: name, DaemonVersion: version}, list: resp}
}

func TestPlanAndRunAll(t *testing.T) {
	ctx := context.Background()

	flatcar := machine("f", "flatcar-1", "0.1.0", "0.2.0")
	flatcar.list.CanUpgrade = false
	flatcar.list.Reason = "unpackd on Flatcar comes from a system extension"
	old := machine("o", "old-1", "0.0.9")
	old.listErr = status.Error(codes.Unimplemented, "unknown service api.Upgrade")
	down := machine("d", "down-1", "0.1.0")
	down.down = true
	cli := &fakeClient{connected: "a", machines: []*fakeMachine{
		machine("a", "node-a", "0.1.0", "0.2.0"),
		machine("c", "node-c", "0.1.0", "0.2.0"),
		machine("b", "node-b", "0.1.0", "0.2.0"),
		machine("n", "node-new", "0.2.0"),
		flatcar, old, down,
	}}
	cli.get("b").unreachable = 3

	machines, err := Machines(ctx, cli)
	require.NoError(t, err)
	require.Len(t, machines, 7)
	assert.Equal(t, "down-1", machines[0].Name, "sorted by name")
	assert.Equal(t, "down-1 is down", machines[0].Reason)
	assert.False(t, machines[1].CanUpgrade)
	assert.Contains(t, machines[1].Reason, "Flatcar")
	assert.Equal(t, "unpackd 0.0.9 on old-1 can't upgrade itself: upgrade it with the install script",
		machines[6].Reason)

	plan, err := PlanAll(machines, "")
	require.NoError(t, err)
	assert.Equal(t, "0.2.0", plan.Version)
	var names, skips []string
	for _, s := range plan.Steps {
		names = append(names, s.Machine.Name)
		skips = append(skips, s.Skip)
	}
	assert.Equal(t, []string{"node-b", "node-c", "node-a", "down-1", "flatcar-1", "node-new", "old-1"}, names,
		"the connected machine last, the skipped ones after")
	assert.Equal(t, "", skips[2])
	assert.Equal(t, "node-new already runs 0.2.0", skips[5])

	var events []string
	err = plan.RunAll(ctx, cli, time.Minute, func(e Event) {
		switch {
		case e.Status == nil:
			events = append(events, "start "+e.Machine.Name)
		case e.Err == nil:
			events = append(events, "done "+e.Machine.Name+" "+e.Status.ToVersion)
		}
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"node-b", "node-c", "node-a"}, cli.order)
	assert.Equal(t, []string{"start node-b", "done node-b 0.2.0", "start node-c", "done node-c 0.2.0",
		"start node-a", "done node-a 0.2.0"}, events)

	// It stops at the first failure.
	cli.order = nil
	cli.get("b").fail = true
	err = plan.RunAll(ctx, cli, time.Minute, nil)
	require.Error(t, err)
	assert.Equal(t, "upgrading node-b failed: the new unpackd didn't come up: exit status 1. 0.1.0 is running "+
		"again. Not upgraded: node-c, node-a", err.Error())
	assert.Equal(t, []string{"node-b"}, cli.order)
}

func TestPlanAllVersions(t *testing.T) {
	t.Parallel()
	machines := []Machine{
		{ID: "a", Name: "a", Version: "0.1.0", Up: true, CanUpgrade: true},
		{ID: "b", Name: "b", Version: "0.3.0", Up: true, CanUpgrade: true},
	}

	_, err := PlanAll(machines, "")
	assert.EqualError(t, err, "every machine that can upgrade already runs the newest release")
	// A newer release that only a machine that can't upgrade lists isn't a target.
	_, err = PlanAll(append(machines, Machine{Name: "f", Version: "0.1.0", Up: true,
		Releases: []*pb.Release{{Version: "0.9.0"}}}), "")
	assert.EqualError(t, err, "every machine that can upgrade already runs the newest release")
	_, err = PlanAll(machines, "newest")
	assert.EqualError(t, err, `"newest" isn't a version`)

	plan, err := PlanAll(machines, "v0.2.0")
	require.NoError(t, err)
	assert.Equal(t, "0.2.0", plan.Version)
	require.Len(t, plan.Upgrades(), 1)
	assert.Equal(t, "a", plan.Upgrades()[0].Machine.Name)
	assert.Equal(t, "b runs 0.3.0: upgrades only go to newer versions, not back to 0.2.0", plan.Steps[1].Skip)
}

func TestWaitTimesOut(t *testing.T) {
	t.Parallel()
	cli := &fakeClient{connected: "a", machines: []*fakeMachine{machine("a", "a", "0.1.0", "0.2.0")}}
	st, err := cli.UpgradeDaemon(context.Background(), "a", "0.2.0")
	require.NoError(t, err)
	cli.get("a").unreachable = 1000

	_, err = Wait(context.Background(), cli, "a", st, time.Millisecond)
	require.Error(t, err)
	assert.Equal(t, "the upgrade didn't finish within 1ms: connection refused", err.Error())

	// A status of another upgrade isn't taken for this one's.
	cli.get("a").unreachable = 0
	other := &pb.UpgradeStatus{ToVersion: "0.2.0", StartedAt: timestamppb.New(time.Unix(0, 0))}
	_, err = Wait(context.Background(), cli, "a", other, time.Millisecond)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "the machine reports another upgrade")
}
