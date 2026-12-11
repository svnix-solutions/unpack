package stats

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// cpuTimes is the first "cpu" line of /proc/stat, in clock ticks.
type cpuTimes struct {
	busy, total uint64
}

// readCPU reads the machine's CPU times and the number of CPUs from /proc/stat.
func readCPU(procDir string) (cpuTimes, int, error) {
	f, err := os.Open(filepath.Join(procDir, "stat"))
	if err != nil {
		return cpuTimes{}, 0, err
	}
	defer f.Close()

	var t cpuTimes
	found, cpus := false, 0
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || !strings.HasPrefix(fields[0], "cpu") {
			continue
		}
		if fields[0] != "cpu" {
			cpus++
			continue
		}
		// user nice system idle iowait irq softirq steal guest guest_nice. Guest time is already in user and nice.
		if len(fields) < 5 {
			return cpuTimes{}, 0, fmt.Errorf("parse /proc/stat: short cpu line")
		}
		for i, s := range fields[1:] {
			if i >= 8 {
				break
			}
			v, err := strconv.ParseUint(s, 10, 64)
			if err != nil {
				return cpuTimes{}, 0, fmt.Errorf("parse /proc/stat: %w", err)
			}
			t.total += v
			// idle (3) and iowait (4) aren't busy.
			if i != 3 && i != 4 {
				t.busy += v
			}
		}
		found = true
	}
	if err = sc.Err(); err != nil {
		return cpuTimes{}, 0, err
	}
	if !found {
		return cpuTimes{}, 0, fmt.Errorf("parse /proc/stat: no cpu line")
	}
	return t, cpus, nil
}

// readLoad reads the 1, 5 and 15 minute load averages from /proc/loadavg.
func readLoad(procDir string) ([3]float64, error) {
	var load [3]float64
	b, err := os.ReadFile(filepath.Join(procDir, "loadavg"))
	if err != nil {
		return load, err
	}
	fields := strings.Fields(string(b))
	if len(fields) < 3 {
		return load, fmt.Errorf("parse /proc/loadavg: %q", b)
	}
	for i := range load {
		if load[i], err = strconv.ParseFloat(fields[i], 64); err != nil {
			return load, fmt.Errorf("parse /proc/loadavg: %w", err)
		}
	}
	return load, nil
}

// meminfo is the part of /proc/meminfo we report, in bytes.
type meminfo struct {
	total, available, swapTotal, swapFree uint64
}

func readMeminfo(procDir string) (meminfo, error) {
	f, err := os.Open(filepath.Join(procDir, "meminfo"))
	if err != nil {
		return meminfo{}, err
	}
	defer f.Close()

	var m meminfo
	fields := map[string]*uint64{
		"MemTotal": &m.total, "MemAvailable": &m.available, "SwapTotal": &m.swapTotal, "SwapFree": &m.swapFree,
	}
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		dst, want := fields[name]
		if !ok || !want {
			continue
		}
		parts := strings.Fields(rest)
		if len(parts) == 0 {
			continue
		}
		v, err := strconv.ParseUint(parts[0], 10, 64)
		if err != nil {
			return meminfo{}, fmt.Errorf("parse /proc/meminfo %s: %w", name, err)
		}
		if len(parts) > 1 && parts[1] == "kB" {
			v *= 1024
		}
		*dst = v
	}
	if err = sc.Err(); err != nil {
		return meminfo{}, err
	}
	if m.total == 0 {
		return meminfo{}, fmt.Errorf("parse /proc/meminfo: no MemTotal")
	}
	return m, nil
}

// ioBytes is a pair of byte counters.
type ioBytes struct {
	in, out uint64
}

// readDiskstats sums the bytes read and written of whole block devices in /proc/diskstats. Partitions and devices
// stacked on others (device mapper, RAID) are skipped so no I/O is counted twice. sysBlockDir is /sys/block, which
// lists only whole devices.
func readDiskstats(procDir, sysBlockDir string) (ioBytes, error) {
	f, err := os.Open(filepath.Join(procDir, "diskstats"))
	if err != nil {
		return ioBytes{}, err
	}
	defer f.Close()

	var io ioBytes
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		// major minor name reads merged sectors_read ms writes merged sectors_written ...
		fields := strings.Fields(sc.Text())
		if len(fields) < 10 || skipBlockDevice(fields[2]) {
			continue
		}
		if _, err := os.Stat(filepath.Join(sysBlockDir, fields[2])); err != nil {
			continue
		}
		read, err1 := strconv.ParseUint(fields[5], 10, 64)
		written, err2 := strconv.ParseUint(fields[9], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		// Sectors are always 512 bytes in /proc/diskstats.
		io.in += read * 512
		io.out += written * 512
	}
	return io, sc.Err()
}

func skipBlockDevice(name string) bool {
	for _, p := range []string{"loop", "ram", "zram", "dm-", "md", "sr", "fd", "nbd"} {
		if strings.HasPrefix(name, p) {
			return true
		}
	}
	return false
}

// readNetDev reads the received and sent bytes per interface from a net/dev file.
func readNetDev(path string) (map[string]ioBytes, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	ifaces := make(map[string]ioBytes)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		name, rest, ok := strings.Cut(sc.Text(), ":")
		if !ok {
			// One of the two header lines.
			continue
		}
		// rx: bytes packets errs drop fifo frame compressed multicast, then tx: bytes ...
		fields := strings.Fields(rest)
		if len(fields) < 9 {
			continue
		}
		rx, err1 := strconv.ParseUint(fields[0], 10, 64)
		tx, err2 := strconv.ParseUint(fields[8], 10, 64)
		if err1 != nil || err2 != nil {
			continue
		}
		ifaces[strings.TrimSpace(name)] = ioBytes{in: rx, out: tx}
	}
	return ifaces, sc.Err()
}

// machineInterface reports whether an interface's traffic counts as the machine's own: not loopback, not a Docker
// bridge or container end, and not WireGuard, which is reported on its own.
func machineInterface(name, wireguard string) bool {
	if name == "lo" || name == wireguard {
		return false
	}
	for _, p := range []string{"veth", "docker", "br-"} {
		if strings.HasPrefix(name, p) {
			return false
		}
	}
	return true
}
