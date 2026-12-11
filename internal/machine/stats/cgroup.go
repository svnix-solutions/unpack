package stats

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// cgroupV1Reason is why container metrics are missing on a machine without the unified cgroup v2 hierarchy.
const cgroupV1Reason = "container metrics need cgroup v2, and this machine uses cgroup v1"

// isCgroupV2 reports whether cgroupRoot is a cgroup v2 (unified) hierarchy. A hybrid setup, where Docker still uses
// v1 controllers, isn't.
func isCgroupV2(cgroupRoot string) bool {
	_, err := os.Stat(filepath.Join(cgroupRoot, "cgroup.controllers"))
	return err == nil
}

// processCgroup returns the cgroup v2 path of a process, relative to the cgroup root, from /proc/<pid>/cgroup.
func processCgroup(procDir string, pid int) (string, error) {
	f, err := os.Open(filepath.Join(procDir, strconv.Itoa(pid), "cgroup"))
	if err != nil {
		return "", err
	}
	defer f.Close()

	sc := bufio.NewScanner(f)
	for sc.Scan() {
		if path, ok := strings.CutPrefix(sc.Text(), "0::"); ok {
			return path, nil
		}
	}
	if err = sc.Err(); err != nil {
		return "", err
	}
	return "", fmt.Errorf("no cgroup v2 entry for process %d", pid)
}

// cgroupStats is what we read from a container's cgroup.
type cgroupStats struct {
	// cpuUsec is the CPU time used, in microseconds.
	cpuUsec uint64
	// memUsed is the memory in use minus inactive file cache, in bytes.
	memUsed uint64
	// memLimit is the memory limit in bytes, 0 if there is none.
	memLimit uint64
	io       ioBytes
}

func readCgroup(dir string) (cgroupStats, error) {
	var s cgroupStats

	stat, err := readKeyValues(filepath.Join(dir, "cpu.stat"))
	if err != nil {
		return s, err
	}
	s.cpuUsec = stat["usage_usec"]

	current, err := readUint(filepath.Join(dir, "memory.current"))
	if err != nil {
		return s, err
	}
	// memory.stat is missing when the memory controller isn't enabled for the cgroup, then there's no cache to take
	// off.
	if mstat, err := readKeyValues(filepath.Join(dir, "memory.stat")); err == nil && mstat["inactive_file"] < current {
		current -= mstat["inactive_file"]
	}
	s.memUsed = current

	if b, err := os.ReadFile(filepath.Join(dir, "memory.max")); err == nil {
		if v := strings.TrimSpace(string(b)); v != "max" {
			s.memLimit, _ = strconv.ParseUint(v, 10, 64)
		}
	}

	// io.stat lines: "8:0 rbytes=1 wbytes=2 rios=3 wios=4 dbytes=0 dios=0". It may be empty or missing without the io
	// controller.
	if f, err := os.Open(filepath.Join(dir, "io.stat")); err == nil {
		defer f.Close()
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			for _, kv := range strings.Fields(sc.Text())[1:] {
				k, v, _ := strings.Cut(kv, "=")
				n, err := strconv.ParseUint(v, 10, 64)
				if err != nil {
					continue
				}
				switch k {
				case "rbytes":
					s.io.in += n
				case "wbytes":
					s.io.out += n
				}
			}
		}
	}
	return s, nil
}

// readKeyValues reads a file of "key value" lines with unsigned values.
func readKeyValues(path string) (map[string]uint64, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()

	m := make(map[string]uint64)
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseUint(strings.TrimSpace(v), 10, 64); err == nil {
			m[k] = n
		}
	}
	return m, sc.Err()
}

func readUint(path string) (uint64, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0, err
	}
	return strconv.ParseUint(strings.TrimSpace(string(b)), 10, 64)
}
