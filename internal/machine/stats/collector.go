package stats

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/docker/docker/api/types/container"
	"github.com/docker/docker/api/types/system"
	"github.com/svnix-solutions/unpack/pkg/api"
)

// Docker is the part of the Docker client the collector uses.
type Docker interface {
	ContainerList(ctx context.Context, options container.ListOptions) ([]container.Summary, error)
	ContainerInspect(ctx context.Context, containerID string) (container.InspectResponse, error)
	Info(ctx context.Context) (system.Info, error)
}

// CollectorConfig says where the collector reads from. Empty paths mean the host's.
type CollectorConfig struct {
	Docker Docker
	// ProcDir is /proc.
	ProcDir string
	// SysDir is /sys.
	SysDir string
	// Filesystems are paths whose filesystems are reported, besides the root and Docker's data directory. Paths on the
	// same filesystem are reported once, under the first one.
	Filesystems []string
	// WireGuardInterface is the cluster's WireGuard interface, reported as wg_rx and wg_tx.
	WireGuardInterface string
}

// Snapshot is one sample of everything the collector reports.
type Snapshot struct {
	Time    time.Time
	Samples []EntitySample
	// ContainersUnavailable is why container samples are missing, empty when they're collected.
	ContainersUnavailable string
}

// Collector samples the machine, its filesystems and its running containers. Rates need two samples, so they're missing
// from the first one. It isn't safe for concurrent use.
type Collector struct {
	cfg        CollectorConfig
	cgroupRoot string
	cgroupV2   bool
	dockerRoot string
	prev       *counters
	// now is the clock, replaced in tests.
	now func() time.Time
}

// counters are the cumulative values of a sample, kept to compute the rates of the next one.
type counters struct {
	at      time.Time
	cpu     cpuTimes
	disk    ioBytes
	net, wg ioBytes
	// Which counters were read; a counter that wasn't gives the next sample no rate.
	hasCPU, hasDisk, hasNet bool
	containers              map[string]containerCounters
}

type containerCounters struct {
	pid     int
	cpuUsec uint64
	io      ioBytes
	net     ioBytes
	hasNet  bool
}

func NewCollector(cfg CollectorConfig) *Collector {
	if cfg.ProcDir == "" {
		cfg.ProcDir = "/proc"
	}
	if cfg.SysDir == "" {
		cfg.SysDir = "/sys"
	}
	root := filepath.Join(cfg.SysDir, "fs", "cgroup")
	return &Collector{cfg: cfg, cgroupRoot: root, cgroupV2: isCgroupV2(root), now: time.Now}
}

// Collect takes a sample. The snapshot holds everything that could be read; the error says what couldn't.
func (c *Collector) Collect(ctx context.Context) (Snapshot, error) {
	now := c.now()
	cur := &counters{at: now, containers: make(map[string]containerCounters)}
	var dt float64
	if c.prev != nil {
		dt = now.Sub(c.prev.at).Seconds()
	}

	var errs []error
	machine, err := c.collectMachine(cur, dt)
	if err != nil {
		errs = append(errs, err)
	}
	snap := Snapshot{Time: now, Samples: []EntitySample{machine}}

	fss, err := c.collectFilesystems(ctx)
	if err != nil {
		errs = append(errs, err)
	}
	snap.Samples = append(snap.Samples, fss...)

	switch {
	case !c.cgroupV2:
		snap.ContainersUnavailable = cgroupV1Reason
	case c.cfg.Docker == nil:
		snap.ContainersUnavailable = "Docker isn't configured"
	default:
		ctrs, err := c.collectContainers(ctx, cur, dt)
		if err != nil {
			snap.ContainersUnavailable = "Docker isn't reachable"
			errs = append(errs, err)
		}
		snap.Samples = append(snap.Samples, ctrs...)
	}

	c.prev = cur
	return snap, errors.Join(errs...)
}

func (c *Collector) collectMachine(cur *counters, dt float64) (EntitySample, error) {
	s := EntitySample{Entity: Entity{Kind: KindMachine, ID: MachineEntityID}, Values: Values{}}
	prev := c.prev
	var errs []error

	if cpu, n, err := readCPU(c.cfg.ProcDir); err != nil {
		errs = append(errs, fmt.Errorf("read CPU: %w", err))
	} else {
		cur.cpu, cur.hasCPU = cpu, true
		s.Values[CPUCount] = float64(n)
		if prev != nil && prev.hasCPU && cpu.total > prev.cpu.total && cpu.busy >= prev.cpu.busy {
			s.Values[CPUUsed] = float64(cpu.busy-prev.cpu.busy) / float64(cpu.total-prev.cpu.total) * float64(n)
		}
	}

	if load, err := readLoad(c.cfg.ProcDir); err != nil {
		errs = append(errs, fmt.Errorf("read load: %w", err))
	} else {
		s.Values[Load1], s.Values[Load5], s.Values[Load15] = load[0], load[1], load[2]
	}

	if m, err := readMeminfo(c.cfg.ProcDir); err != nil {
		errs = append(errs, fmt.Errorf("read memory: %w", err))
	} else {
		s.Values[MemTotal] = float64(m.total)
		s.Values[MemAvailable] = float64(m.available)
		s.Values[MemUsed] = float64(m.total - min(m.available, m.total))
		s.Values[SwapTotal] = float64(m.swapTotal)
		s.Values[SwapUsed] = float64(m.swapTotal - min(m.swapFree, m.swapTotal))
	}

	if disk, err := readDiskstats(c.cfg.ProcDir, filepath.Join(c.cfg.SysDir, "block")); err != nil {
		errs = append(errs, fmt.Errorf("read disk I/O: %w", err))
	} else {
		cur.disk, cur.hasDisk = disk, true
		if prev != nil && prev.hasDisk {
			setRates(s.Values, DiskRead, DiskWrite, prev.disk, disk, dt)
		}
	}

	if ifaces, err := readNetDev(filepath.Join(c.cfg.ProcDir, "net", "dev")); err != nil {
		errs = append(errs, fmt.Errorf("read network: %w", err))
	} else {
		for name, io := range ifaces {
			switch {
			case name == c.cfg.WireGuardInterface && name != "":
				cur.wg = io
			case machineInterface(name, c.cfg.WireGuardInterface):
				cur.net.in += io.in
				cur.net.out += io.out
			}
		}
		cur.hasNet = true
		if prev != nil && prev.hasNet {
			setRates(s.Values, NetRx, NetTx, prev.net, cur.net, dt)
			if c.cfg.WireGuardInterface != "" {
				setRates(s.Values, WgRx, WgTx, prev.wg, cur.wg, dt)
			}
		}
	}

	return s, errors.Join(errs...)
}

func (c *Collector) collectFilesystems(ctx context.Context) ([]EntitySample, error) {
	if c.dockerRoot == "" && c.cfg.Docker != nil {
		if info, err := c.cfg.Docker.Info(ctx); err == nil {
			c.dockerRoot = info.DockerRootDir
		}
	}
	paths := []string{"/"}
	if c.dockerRoot != "" {
		paths = append(paths, c.dockerRoot)
	}
	paths = append(paths, c.cfg.Filesystems...)

	var samples []EntitySample
	var errs []error
	seen := make(map[uint64]bool)
	for _, p := range paths {
		dev, total, used, avail, err := fsUsage(p)
		if err != nil {
			if !errors.Is(err, os.ErrNotExist) {
				errs = append(errs, fmt.Errorf("read filesystem of '%s': %w", p, err))
			}
			continue
		}
		if seen[dev] {
			continue
		}
		seen[dev] = true
		samples = append(samples, EntitySample{
			Entity: Entity{Kind: KindFilesystem, ID: "fs:" + p, Name: p},
			Values: Values{FSTotal: float64(total), FSUsed: float64(used), FSAvail: float64(avail)},
		})
	}
	return samples, errors.Join(errs...)
}

func (c *Collector) collectContainers(ctx context.Context, cur *counters, dt float64) ([]EntitySample, error) {
	list, err := c.cfg.Docker.ContainerList(ctx, container.ListOptions{})
	if err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	hostNetNS, _ := os.Readlink(filepath.Join(c.cfg.ProcDir, "self", "ns", "net"))

	var samples []EntitySample
	var errs []error
	for _, summary := range list {
		ctr, err := c.cfg.Docker.ContainerInspect(ctx, summary.ID)
		if err != nil {
			// It may have stopped since it was listed.
			continue
		}
		if ctr.State == nil || !ctr.State.Running || ctr.State.Pid == 0 {
			continue
		}
		s, cc, err := c.collectContainer(ctr, hostNetNS, dt)
		if err != nil {
			errs = append(errs, fmt.Errorf("container %s: %w", strings.TrimPrefix(ctr.Name, "/"), err))
			continue
		}
		cur.containers[ctr.ID] = cc
		samples = append(samples, s)
	}
	return samples, errors.Join(errs...)
}

func (c *Collector) collectContainer(
	ctr container.InspectResponse, hostNetNS string, dt float64,
) (EntitySample, containerCounters, error) {
	pid := ctr.State.Pid
	e := Entity{Kind: KindContainer, ID: ctr.ID, Name: strings.TrimPrefix(ctr.Name, "/")}
	if ctr.Config != nil {
		e.ServiceID = ctr.Config.Labels[api.LabelServiceID]
		e.ServiceName = ctr.Config.Labels[api.LabelServiceName]
	}
	s := EntitySample{Entity: e, Values: Values{Restarts: float64(ctr.RestartCount)}}
	if ctr.State.Health != nil {
		s.HealthStatus = ctr.State.Health.Status
		if v, ok := healthValue(ctr.State.Health.Status); ok {
			s.Values[Health] = v
		}
	}

	cg, err := processCgroup(c.cfg.ProcDir, pid)
	if err != nil {
		return s, containerCounters{}, err
	}
	st, err := readCgroup(filepath.Join(c.cgroupRoot, cg))
	if err != nil {
		return s, containerCounters{}, fmt.Errorf("read cgroup: %w", err)
	}
	cc := containerCounters{pid: pid, cpuUsec: st.cpuUsec, io: st.io}
	s.Values[MemUsed] = float64(st.memUsed)
	if st.memLimit > 0 {
		s.Values[MemLimit] = float64(st.memLimit)
	}

	// A container sharing the host's network namespace would report the machine's traffic as its own.
	pidDir := filepath.Join(c.cfg.ProcDir, strconv.Itoa(pid))
	if ns, err := os.Readlink(filepath.Join(pidDir, "ns", "net")); err == nil && ns != hostNetNS {
		if ifaces, err := readNetDev(filepath.Join(pidDir, "net", "dev")); err == nil {
			for name, io := range ifaces {
				if name != "lo" {
					cc.net.in += io.in
					cc.net.out += io.out
				}
			}
			cc.hasNet = true
		}
	}

	// A new process means the container restarted and its counters started again.
	if prev, ok := c.prev.container(ctr.ID); ok && prev.pid == pid && dt > 0 {
		if st.cpuUsec >= prev.cpuUsec {
			s.Values[CPUUsed] = float64(st.cpuUsec-prev.cpuUsec) / 1e6 / dt
		}
		setRates(s.Values, DiskRead, DiskWrite, prev.io, st.io, dt)
		if cc.hasNet && prev.hasNet {
			setRates(s.Values, NetRx, NetTx, prev.net, cc.net, dt)
		}
	}
	return s, cc, nil
}

func (p *counters) container(id string) (containerCounters, bool) {
	if p == nil {
		return containerCounters{}, false
	}
	cc, ok := p.containers[id]
	return cc, ok
}

// setRates sets the per-second rates of a pair of counters. A counter that went down was reset, so it gets no rate.
func setRates(v Values, inName, outName string, prev, cur ioBytes, dt float64) {
	if dt <= 0 {
		return
	}
	if cur.in >= prev.in {
		v[inName] = float64(cur.in-prev.in) / dt
	}
	if cur.out >= prev.out {
		v[outName] = float64(cur.out-prev.out) / dt
	}
}
