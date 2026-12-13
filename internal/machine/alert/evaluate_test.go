package alert

import (
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/api/pb"
	"github.com/svnix-solutions/unpack/internal/machine/stats"
	"github.com/svnix-solutions/unpack/pkg/api"
)

var t0 = time.Date(2026, 12, 13, 10, 0, 0, 0, time.UTC)

func machineSample(cpuUsed, cpus, memTotal, memAvail float64) stats.EntitySample {
	return stats.EntitySample{
		Entity: stats.Entity{Kind: stats.KindMachine, ID: stats.MachineEntityID},
		Values: stats.Values{stats.CPUUsed: cpuUsed, stats.CPUCount: cpus, stats.MemTotal: memTotal,
			stats.MemAvailable: memAvail},
	}
}

func fsSample(path string, used, avail float64) stats.EntitySample {
	return stats.EntitySample{
		Entity: stats.Entity{Kind: stats.KindFilesystem, ID: "fs:" + path, Name: path},
		Values: stats.Values{stats.FSUsed: used, stats.FSAvail: avail, stats.FSTotal: used + avail},
	}
}

func ctr(id, name, service, state string, restarts int, health string) api.ServiceContainer {
	st := &container.State{Status: state, Running: state == "running", Restarting: state == "restarting"}
	if health != "" {
		st.Health = &container.Health{Status: health}
	}
	return api.ServiceContainer{Container: api.Container{InspectResponse: container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{ID: id, Name: "/" + name, State: st, RestartCount: restarts},
		Config:            &container.Config{Labels: map[string]string{api.LabelServiceName: service}},
	}}}
}

func baseInputs(now time.Time) inputs {
	return inputs{
		now: now, me: "m1", settings: DefaultSettings(),
		members:  []Member{{ID: "m1", Name: "node-1", Up: true}, {ID: "m2", Name: "node-2", Up: true}},
		leader:   true,
		local:    []Container{},
		all:      []Container{},
		machines: map[string]*pb.MachineAlertOverride{},
		services: map[string]*pb.ServiceAlertOverride{},
	}
}

func ids(conds []condition) []string {
	out := []string{}
	for _, c := range conds {
		out = append(out, c.id)
	}
	return out
}

func TestResourceRules(t *testing.T) {
	in := baseInputs(t0)
	in.metrics = &stats.Snapshot{Time: t0, Samples: []stats.EntitySample{
		machineSample(1.9, 2, 1000, 50), fsSample("/", 90, 10), fsSample("/var/lib/docker", 96, 4), fsSample("/data", 10, 90),
	}}
	conds, scopes := newEvaluator().conditions(in)
	assert.ElementsMatch(t, []string{"cpu:m1", "memory:m1", "disk:m1:/", "disk:m1:/var/lib/docker"}, ids(conds))
	for _, c := range conds {
		switch c.id {
		case "cpu:m1":
			assert.Equal(t, "CPU on node-1 is at 95% (limit 90% for 10m)", c.summary)
			assert.Equal(t, 10*time.Minute, c.for_)
		case "disk:m1:/":
			assert.Equal(t, pb.AlertSeverity_ALERT_WARNING, c.severity)
			assert.Equal(t, "Disk / on node-1 is 90% full (limit 85%)", c.summary)
		case "disk:m1:/var/lib/docker":
			assert.Equal(t, pb.AlertSeverity_ALERT_CRITICAL, c.severity)
		}
	}
	require.NotEmpty(t, scopes)

	// A machine override raises its limits.
	in.machines["m1"] = &pb.MachineAlertOverride{MachineId: "m1",
		Cpu:  &pb.AlertThreshold{Enabled: true, Percent: 99, ForSeconds: 60},
		Disk: &pb.DiskAlertRule{Enabled: false}}
	conds, _ = newEvaluator().conditions(in)
	assert.ElementsMatch(t, []string{"memory:m1"}, ids(conds))

	// Old metrics are not used: the resource rules aren't in scope, so their alerts stay as they are.
	in.metrics.Time = t0.Add(-2 * time.Minute)
	conds, scopes = newEvaluator().conditions(in)
	assert.Empty(t, conds)
	for _, s := range scopes {
		assert.False(t, s.rules[RuleCPU])
	}
}

func TestContainerRules(t *testing.T) {
	e := newEvaluator()
	in := baseInputs(t0)
	in.local = []Container{
		{MachineID: "m1", Container: ctr("c1", "web-1", "web", "running", 0, "")},
		{MachineID: "m1", Container: ctr("c2", "web-2", "web", "exited", 0, "")},
		{MachineID: "m1", Container: ctr("c3", "db-1", "db", "running", 0, "unhealthy")},
		{MachineID: "m1", Container: ctr("c4", "batch-1", "batch", "exited", 0, "")},
	}
	in.services["batch"] = &pb.ServiceAlertOverride{Service: "batch", ContainerDown: &pb.AlertRule{Enabled: false}}
	conds, _ := e.conditions(in)
	assert.ElementsMatch(t, []string{"container_down:c2", "container_down:c3"}, ids(conds))
	for _, c := range conds {
		if c.id == "container_down:c2" {
			assert.Equal(t, "Container web-2 of web on node-1 is exited", c.summary)
			assert.Equal(t, 5*time.Minute, c.for_)
		}
	}

	// web-1 restarts three times within 10 minutes: a restart loop.
	in.local = []Container{{MachineID: "m1", Container: ctr("c1", "web-1", "web", "running", 0, "")}}
	for i, n := range []int{1, 2, 3} {
		in.now = t0.Add(time.Duration(i+1) * time.Minute)
		in.local[0].Container.RestartCount = n
		conds, _ = e.conditions(in)
	}
	require.Equal(t, []string{"restart_loop:c1"}, ids(conds))
	assert.Equal(t, "Container web-1 of web on node-1 restarted 3 times in 10m", conds[0].summary)

	// Once the window passes without restarts, it's gone.
	in.now = t0.Add(20 * time.Minute)
	conds, _ = e.conditions(in)
	assert.Empty(t, conds)
}

func TestClusterRulesOnlyOnTheLeader(t *testing.T) {
	in := baseInputs(t0)
	in.members = []Member{{ID: "m1", Name: "node-1", Up: true}, {ID: "m0", Name: "node-0", Down: true}}
	in.all = []Container{
		{MachineID: "m1", Container: ctr("c1", "web-1", "web", "running", 0, "")},
		{MachineID: "m1", Container: ctr("c2", "web-2", "web", "exited", 0, "")},
		{MachineID: "m1", Container: ctr("c3", "api-1", "api", "exited", 0, "")},
	}
	assert.Equal(t, "m1", leaderOf(in.members), "a down machine with a lower ID isn't the leader")
	conds, _ := newEvaluator().conditions(in)
	assert.ElementsMatch(t, []string{"machine_down:m0", "service_degraded:web", "service_degraded:api"}, ids(conds))
	for _, c := range conds {
		switch c.id {
		case "service_degraded:web":
			assert.Equal(t, pb.AlertSeverity_ALERT_WARNING, c.severity)
			assert.Equal(t, "Service web has 1 of 2 containers running", c.summary)
		case "service_degraded:api":
			assert.Equal(t, pb.AlertSeverity_ALERT_CRITICAL, c.severity)
		}
	}

	in.leader = false
	conds, scopes := newEvaluator().conditions(in)
	assert.Empty(t, conds)
	for _, s := range scopes {
		assert.False(t, s.rules[RuleMachineDown] || s.rules[RuleServiceDegraded])
	}
}

func TestApplyFiresAfterTheDurationEscalatesAndResolves(t *testing.T) {
	e := newEvaluator()
	channels := map[string]*pb.AlertChannel{
		"all":      {Name: "all"},
		"critical": {Name: "critical", MinSeverity: pb.AlertSeverity_ALERT_CRITICAL},
	}
	sc := []scope{{rules: map[string]bool{RuleCPU: true, RuleDisk: true}, machineID: "m1"}}
	cpu := condition{id: "cpu:m1", rule: RuleCPU, severity: pb.AlertSeverity_ALERT_WARNING, for_: time.Minute,
		machineID: "m1"}

	// Not long enough yet.
	assert.Empty(t, e.apply([]condition{cpu}, sc, nil, channels, "m1", t0))
	assert.Empty(t, e.apply([]condition{cpu}, sc, nil, channels, "m1", t0.Add(30*time.Second)))
	ch := e.apply([]condition{cpu}, sc, nil, channels, "m1", t0.Add(time.Minute))
	require.Len(t, ch, 1)
	a := ch[0].alert
	assert.Equal(t, pb.Alert_ALERT_FIRING, a.State)
	require.Len(t, a.Notifications, 1, "a warning goes only to the channel that wants every alert")
	assert.Equal(t, "all", a.Notifications[0].Channel)

	// Still firing: nothing changes.
	firing := map[string]record{"cpu:m1": ch[0]}
	assert.Empty(t, e.apply([]condition{cpu}, sc, firing, channels, "m1", t0.Add(2*time.Minute)))

	// Gone: resolved, and only the channel that was told it started hears it ended.
	ch = e.apply(nil, sc, firing, channels, "m1", t0.Add(3*time.Minute))
	require.Len(t, ch, 1)
	assert.Equal(t, pb.Alert_ALERT_RESOLVED, a.State)
	require.Len(t, a.Notifications, 2)
	assert.Equal(t, pb.AlertNotification_NOTIFY_RESOLVED, a.Notifications[1].Kind)
	assert.Equal(t, "all", a.Notifications[1].Channel)

	// A disk warning that becomes critical escalates: the critical channel hears it now.
	disk := condition{id: "disk:m1:/", rule: RuleDisk, severity: pb.AlertSeverity_ALERT_WARNING, machineID: "m1"}
	ch = e.apply([]condition{disk}, sc, nil, channels, "m1", t0)
	require.Len(t, ch, 1)
	firing = map[string]record{"disk:m1:/": ch[0]}
	disk.severity = pb.AlertSeverity_ALERT_CRITICAL
	ch = e.apply([]condition{disk}, sc, firing, channels, "m1", t0.Add(time.Minute))
	require.Len(t, ch, 1)
	d := ch[0].alert
	assert.Equal(t, pb.AlertSeverity_ALERT_CRITICAL, d.Severity)
	var kinds []string
	for _, n := range d.Notifications {
		kinds = append(kinds, n.Channel+":"+n.Kind.String())
	}
	assert.Equal(t, []string{"all:NOTIFY_FIRING", "all:NOTIFY_ESCALATED", "critical:NOTIFY_ESCALATED"}, kinds)

	// An alert outside the evaluated scopes is left alone, such as one about another machine.
	other := fire(condition{id: "cpu:m2", rule: RuleCPU, machineID: "m2"}, pb.Alert_ALERT_FIRING, "m2", channels, t0)
	assert.Empty(t, e.apply(nil, sc, map[string]record{"cpu:m2": other}, channels, "m1", t0))
}
