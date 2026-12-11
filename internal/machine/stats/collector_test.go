package stats

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// host is a fake /proc and /sys tree.
type host struct {
	t    *testing.T
	proc string
	sys  string
}

func newHost(t *testing.T, cgroupV2 bool) *host {
	dir := t.TempDir()
	h := &host{t: t, proc: filepath.Join(dir, "proc"), sys: filepath.Join(dir, "sys")}
	if cgroupV2 {
		h.write(h.sys, "fs/cgroup/cgroup.controllers", "cpu memory io")
	}
	require.NoError(t, os.MkdirAll(filepath.Join(h.sys, "block", "sda"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(h.proc, "self", "ns"), 0o755))
	require.NoError(t, os.Symlink("net:[1]", filepath.Join(h.proc, "self", "ns", "net")))
	h.write(h.proc, "loadavg", "0.50 0.25 0.10 1/100 1234\n")
	h.write(h.proc, "meminfo", "MemTotal:       2048 kB\nMemFree:  100 kB\nMemAvailable:   1024 kB\n"+
		"SwapTotal:      1000 kB\nSwapFree:        600 kB\n")
	return h
}

func (h *host) write(root, path, content string) {
	h.t.Helper()
	p := filepath.Join(root, path)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(h.t, os.WriteFile(p, []byte(content), 0o644))
}

// counters sets the machine's cumulative counters: busy and idle CPU ticks, sectors read and written, and bytes on
// eth0 and on the WireGuard interface.
func (h *host) counters(busy, idle, sectorsRead, sectorsWritten, eth, wg uint64) {
	// user nice system idle iowait irq softirq steal, on 2 CPUs.
	h.write(h.proc, "stat", fmt.Sprintf("cpu  %d 0 0 %d 0 0 0 0 0 0\ncpu0 1 0 0 1\ncpu1 1 0 0 1\nintr 1\n", busy, idle))
	h.write(h.proc, "diskstats", fmt.Sprintf(
		"   8       0 sda 1 0 %d 0 1 0 %d 0 0 0 0\n   8       1 sda1 1 0 999 0 1 0 999 0 0 0 0\n"+
			"   7       0 loop0 1 0 999 0 1 0 999 0 0 0 0\n", sectorsRead, sectorsWritten))
	h.write(h.proc, "net/dev", fmt.Sprintf("Inter-|   Receive  |  Transmit\n face |bytes    packets|bytes\n"+
		"    lo: 999 1 0 0 0 0 0 0 999 1 0 0 0 0 0 0\n"+
		"  eth0: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n"+
		"veth12: 999 1 0 0 0 0 0 0 999 1 0 0 0 0 0 0\n"+
		"unpack: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n", eth, eth*2, wg, wg*2))
}

// container sets a container process: its cgroup counters and its network bytes. netns 1 is the host's.
func (h *host) container(pid int, cpuUsec, mem uint64, rbytes, net uint64, netns int) {
	cg := fmt.Sprintf("system.slice/docker-%d.scope", pid)
	h.write(h.proc, fmt.Sprintf("%d/cgroup", pid), "0::/"+cg+"\n")
	h.write(h.sys, "fs/cgroup/"+cg+"/cpu.stat", fmt.Sprintf("usage_usec %d\nuser_usec 1\nsystem_usec 1\n", cpuUsec))
	h.write(h.sys, "fs/cgroup/"+cg+"/memory.current", fmt.Sprintf("%d\n", mem))
	h.write(h.sys, "fs/cgroup/"+cg+"/memory.stat", "anon 1\ninactive_file 100\n")
	h.write(h.sys, "fs/cgroup/"+cg+"/memory.max", "max\n")
	h.write(h.sys, "fs/cgroup/"+cg+"/io.stat", fmt.Sprintf("8:0 rbytes=%d wbytes=10 rios=1 wios=1\n", rbytes))
	h.write(h.proc, fmt.Sprintf("%d/net/dev", pid), fmt.Sprintf("h1\nh2\n    lo: 999 1 0 0 0 0 0 0 999 1 0 0 0 0 0 0\n"+
		"  eth0: %d 1 0 0 0 0 0 0 %d 1 0 0 0 0 0 0\n", net, net))
	link := filepath.Join(h.proc, fmt.Sprintf("%d/ns/net", pid))
	_ = os.Remove(link)
	require.NoError(h.t, os.MkdirAll(filepath.Dir(link), 0o755))
	require.NoError(h.t, os.Symlink(fmt.Sprintf("net:[%d]", netns), link))
}

type fakeDocker struct {
	containers []container.InspectResponse
	err        error
}

func (d *fakeDocker) ContainerList(context.Context, container.ListOptions) ([]container.Summary, error) {
	if d.err != nil {
		return nil, d.err
	}
	var out []container.Summary
	for _, c := range d.containers {
		out = append(out, container.Summary{ID: c.ID})
	}
	return out, nil
}

func (d *fakeDocker) ContainerInspect(_ context.Context, id string) (container.InspectResponse, error) {
	for _, c := range d.containers {
		if c.ID == id {
			return c, nil
		}
	}
	return container.InspectResponse{}, errors.New("no such container")
}

func (d *fakeDocker) Info(context.Context) (system.Info, error) {
	return system.Info{}, d.err
}

func inspect(id string, pid, restarts int, health string) container.InspectResponse {
	c := container.InspectResponse{
		ContainerJSONBase: &container.ContainerJSONBase{
			ID: id, Name: "/" + id, RestartCount: restarts,
			State: &container.State{Running: true, Pid: pid},
		},
		Config: &container.Config{Labels: map[string]string{api.LabelServiceID: "svc-" + id, api.LabelServiceName: "web"}},
	}
	if health != "" {
		c.State.Health = &container.Health{Status: health}
	}
	return c
}

func newTestCollector(h *host, d Docker, clock *time.Time) *Collector {
	c := NewCollector(CollectorConfig{Docker: d, ProcDir: h.proc, SysDir: h.sys, WireGuardInterface: "unpack"})
	c.now = func() time.Time { return *clock }
	return c
}

func sampleOf(t *testing.T, snap Snapshot, id string) EntitySample {
	t.Helper()
	for _, s := range snap.Samples {
		if s.Entity.ID == id {
			return s
		}
	}
	t.Fatalf("no sample for %s in %+v", id, snap.Samples)
	return EntitySample{}
}

func TestCollectMachine(t *testing.T) {
	h := newHost(t, true)
	clock := time.Unix(1000, 0)
	c := newTestCollector(h, nil, &clock)

	h.counters(100, 100, 0, 0, 1000, 500)
	snap, err := c.Collect(context.Background())
	require.NoError(t, err)
	m := sampleOf(t, snap, MachineEntityID).Values
	// Rates need a previous sample.
	for _, name := range []string{CPUUsed, DiskRead, NetRx, WgRx} {
		assert.NotContains(t, m, name)
	}
	assert.Equal(t, 2.0, m[CPUCount])
	assert.Equal(t, 0.5, m[Load1])
	assert.Equal(t, 0.1, m[Load15])
	assert.Equal(t, 2048.0*1024, m[MemTotal])
	assert.Equal(t, 1024.0*1024, m[MemUsed])
	assert.Equal(t, 400.0*1024, m[SwapUsed])
	assert.Equal(t, cgroupV1Reason == snap.ContainersUnavailable, false)
	assert.Equal(t, "Docker isn't configured", snap.ContainersUnavailable)

	clock = clock.Add(10 * time.Second)
	// 30 of 40 ticks busy, on 2 CPUs.
	h.counters(130, 110, 20, 40, 2000, 1500)
	snap, err = c.Collect(context.Background())
	require.NoError(t, err)
	m = sampleOf(t, snap, MachineEntityID).Values
	assert.InDelta(t, 1.5, m[CPUUsed], 1e-9)
	// sda only: the partition and the loop device aren't counted again.
	assert.Equal(t, 20*512/10.0, m[DiskRead])
	assert.Equal(t, 40*512/10.0, m[DiskWrite])
	// eth0 only for the machine, without lo, veth and WireGuard.
	assert.Equal(t, 100.0, m[NetRx])
	assert.Equal(t, 200.0, m[NetTx])
	assert.Equal(t, 100.0, m[WgRx])
	assert.Equal(t, 200.0, m[WgTx])

	clock = clock.Add(10 * time.Second)
	// Counters lower than before mean a reset: no rates rather than negative ones.
	h.counters(10, 10, 1, 1, 10, 10)
	snap, err = c.Collect(context.Background())
	require.NoError(t, err)
	m = sampleOf(t, snap, MachineEntityID).Values
	for _, name := range []string{CPUUsed, DiskRead, DiskWrite, NetRx, NetTx, WgRx, WgTx} {
		assert.NotContains(t, m, name)
	}
}

func TestCollectFailedReadGivesNoRateNext(t *testing.T) {
	h := newHost(t, true)
	clock := time.Unix(1000, 0)
	c := newTestCollector(h, nil, &clock)

	h.counters(100, 100, 0, 0, 0, 0)
	require.NoError(t, os.Remove(filepath.Join(h.proc, "stat")))
	_, err := c.Collect(context.Background())
	require.ErrorContains(t, err, "read CPU")

	// The CPU counters weren't read last time, so there's nothing to take a rate from.
	clock = clock.Add(10 * time.Second)
	h.counters(130, 110, 0, 0, 0, 0)
	snap, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.NotContains(t, sampleOf(t, snap, MachineEntityID).Values, CPUUsed)
}

func TestCollectContainers(t *testing.T) {
	h := newHost(t, true)
	clock := time.Unix(1000, 0)
	h.counters(1, 1, 0, 0, 0, 0)
	d := &fakeDocker{containers: []container.InspectResponse{
		inspect("a", 10, 2, "healthy"),
		inspect("hostnet", 20, 0, ""),
	}}
	c := newTestCollector(h, d, &clock)

	h.container(10, 1_000_000, 1100, 0, 100, 2)
	h.container(20, 0, 600, 0, 100, 1)
	snap, err := c.Collect(context.Background())
	require.NoError(t, err)
	assert.Empty(t, snap.ContainersUnavailable)
	a := sampleOf(t, snap, "a")
	assert.Equal(t, Entity{Kind: KindContainer, ID: "a", Name: "a", ServiceID: "svc-a", ServiceName: "web"}, a.Entity)
	assert.Equal(t, "healthy", a.HealthStatus)
	assert.Equal(t, 2.0, a.Values[Health])
	assert.Equal(t, 2.0, a.Values[Restarts])
	// memory.current minus inactive_file.
	assert.Equal(t, 1000.0, a.Values[MemUsed])
	assert.NotContains(t, a.Values, MemLimit)
	assert.NotContains(t, a.Values, CPUUsed)

	clock = clock.Add(10 * time.Second)
	// 5 s of CPU in 10 s is half a core.
	h.container(10, 6_000_000, 1100, 1000, 1100, 2)
	h.container(20, 0, 600, 0, 5000, 1)
	snap, err = c.Collect(context.Background())
	require.NoError(t, err)
	a = sampleOf(t, snap, "a")
	assert.InDelta(t, 0.5, a.Values[CPUUsed], 1e-9)
	assert.Equal(t, 100.0, a.Values[DiskRead])
	assert.Equal(t, 0.0, a.Values[DiskWrite])
	assert.Equal(t, 100.0, a.Values[NetRx])
	// A container in the host's network namespace would report the machine's traffic.
	hostnet := sampleOf(t, snap, "hostnet")
	assert.NotContains(t, hostnet.Values, NetRx)
	assert.Contains(t, hostnet.Values, CPUUsed)

	clock = clock.Add(10 * time.Second)
	// A restarted container has a new process and new counters: no rates on its first sample.
	d.containers[0] = inspect("a", 11, 3, "starting")
	h.container(11, 100, 1100, 0, 0, 3)
	snap, err = c.Collect(context.Background())
	require.NoError(t, err)
	a = sampleOf(t, snap, "a")
	assert.NotContains(t, a.Values, CPUUsed)
	assert.NotContains(t, a.Values, NetRx)
	assert.Equal(t, 1.0, a.Values[Health])
	assert.Equal(t, 3.0, a.Values[Restarts])
}

func TestCollectWithoutContainers(t *testing.T) {
	clock := time.Unix(1000, 0)

	t.Run("cgroup v1", func(t *testing.T) {
		h := newHost(t, false)
		h.counters(1, 1, 0, 0, 0, 0)
		d := &fakeDocker{containers: []container.InspectResponse{inspect("a", 10, 0, "")}}
		snap, err := newTestCollector(h, d, &clock).Collect(context.Background())
		require.NoError(t, err)
		assert.Equal(t, cgroupV1Reason, snap.ContainersUnavailable)
		for _, s := range snap.Samples {
			assert.NotEqual(t, KindContainer, s.Entity.Kind)
		}
		// The machine is still sampled.
		assert.Contains(t, sampleOf(t, snap, MachineEntityID).Values, MemTotal)
	})

	t.Run("Docker down", func(t *testing.T) {
		h := newHost(t, true)
		h.counters(1, 1, 0, 0, 0, 0)
		snap, err := newTestCollector(h, &fakeDocker{err: errors.New("connection refused")}, &clock).
			Collect(context.Background())
		require.ErrorContains(t, err, "connection refused")
		assert.Equal(t, "Docker isn't reachable", snap.ContainersUnavailable)
		assert.Contains(t, sampleOf(t, snap, MachineEntityID).Values, MemTotal)
	})
}

func TestCollectFilesystems(t *testing.T) {
	h := newHost(t, true)
	h.counters(1, 1, 0, 0, 0, 0)
	clock := time.Unix(1000, 0)
	c := newTestCollector(h, nil, &clock)
	// The temp dir is on some filesystem, maybe the root's; a missing path is skipped without an error.
	c.cfg.Filesystems = []string{t.TempDir(), "/does/not/exist"}

	snap, err := c.Collect(context.Background())
	require.NoError(t, err)
	root := sampleOf(t, snap, "fs:/")
	assert.Equal(t, Entity{Kind: KindFilesystem, ID: "fs:/", Name: "/"}, root.Entity)
	assert.Greater(t, root.Values[FSTotal], 0.0)
	assert.LessOrEqual(t, root.Values[FSUsed], root.Values[FSTotal])
	assert.LessOrEqual(t, root.Values[FSAvail], root.Values[FSTotal])
	for _, s := range snap.Samples {
		assert.NotEqual(t, "fs:/does/not/exist", s.Entity.ID)
	}
}
