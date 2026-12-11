// Package stats collects the resource usage of the machine, its filesystems and its containers, keeps a history of it
// in a local SQLite database and serves it over the Metrics gRPC service.
package stats

// Metric names. Each one is a column in the database, so the list only grows: renaming or removing one needs a schema
// version bump, which drops the history.
const (
	// CPUUsed is the CPU time used per second, in cores: 1.5 means one and a half cores are busy.
	CPUUsed = "cpu_used"
	// CPUCount is the number of CPUs of the machine.
	CPUCount = "cpu_count"
	Load1    = "load1"
	Load5    = "load5"
	Load15   = "load15"
	// MemUsed is the memory in use in bytes. For the machine, total minus available. For a container, its cgroup's
	// memory minus inactive file cache, like `docker stats`.
	MemUsed = "mem_used"
	// MemTotal is the machine's memory in bytes.
	MemTotal = "mem_total"
	// MemAvailable is the memory the machine can give to new work without swapping, in bytes.
	MemAvailable = "mem_available"
	// MemLimit is a container's memory limit in bytes. Missing when it has none.
	MemLimit  = "mem_limit"
	SwapUsed  = "swap_used"
	SwapTotal = "swap_total"
	// DiskRead and DiskWrite are bytes per second read from and written to block devices.
	DiskRead  = "disk_read"
	DiskWrite = "disk_write"
	// NetRx and NetTx are bytes per second received and sent: for the machine on its interfaces except loopback,
	// Docker's and WireGuard; for a container in its own network namespace.
	NetRx = "net_rx"
	NetTx = "net_tx"
	// WgRx and WgTx are bytes per second over the cluster's WireGuard interface.
	WgRx = "wg_rx"
	WgTx = "wg_tx"
	// FSUsed, FSTotal and FSAvail are a filesystem's used, total and available (to non-root users) space in bytes.
	FSUsed  = "fs_used"
	FSTotal = "fs_total"
	FSAvail = "fs_avail"
	// Restarts is how many times Docker has restarted a container.
	Restarts = "restarts"
	// Health is a container's Docker health: 0 none, 1 starting, 2 healthy, 3 unhealthy. The per-minute maximum is
	// the worst state in that minute.
	Health = "health"
)

// Metrics is every metric in column order.
var Metrics = []string{
	CPUUsed, CPUCount, Load1, Load5, Load15,
	MemUsed, MemTotal, MemAvailable, MemLimit, SwapUsed, SwapTotal,
	DiskRead, DiskWrite, NetRx, NetTx, WgRx, WgTx,
	FSUsed, FSTotal, FSAvail,
	Restarts, Health,
}

// steady are the metrics that don't change within a minute, such as totals, limits and counts. Their per-minute
// maximum would repeat the average, so it isn't kept.
var steady = map[string]bool{
	CPUCount: true, MemTotal: true, MemLimit: true, SwapTotal: true, FSTotal: true, Restarts: true,
}

// fractional are the metrics whose fractions matter. The others count bytes or things and are stored rounded to whole
// numbers, which SQLite keeps as small integers instead of 8-byte floats.
var fractional = map[string]bool{CPUUsed: true, Load1: true, Load5: true, Load15: true}

var metricIndex = func() map[string]int {
	m := make(map[string]int, len(Metrics))
	for i, name := range Metrics {
		m[name] = i
	}
	return m
}()

// Kind is what an entity is.
type Kind int

const (
	KindMachine Kind = iota + 1
	KindFilesystem
	KindContainer
)

// MachineEntityID is the entity ID of the machine itself.
const MachineEntityID = "machine"

// Entity is something metrics are reported about.
type Entity struct {
	Kind        Kind
	ID          string
	Name        string
	ServiceID   string
	ServiceName string
}

// Values are metric values by name. A metric without a value is missing.
type Values map[string]float64

// EntitySample is one entity's values at one time.
type EntitySample struct {
	Entity Entity
	Values Values
	// HealthStatus is a container's Docker health status, empty if it has no healthcheck.
	HealthStatus string
}

func healthValue(status string) (float64, bool) {
	switch status {
	case "starting":
		return 1, true
	case "healthy":
		return 2, true
	case "unhealthy":
		return 3, true
	case "none":
		return 0, true
	}
	return 0, false
}
