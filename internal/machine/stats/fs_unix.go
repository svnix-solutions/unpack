//go:build unix

package stats

import "golang.org/x/sys/unix"

// fsUsage returns the space of the filesystem holding path and the ID of its device.
func fsUsage(path string) (dev uint64, total, used, avail uint64, err error) {
	var st unix.Stat_t
	if err = unix.Stat(path, &st); err != nil {
		return 0, 0, 0, 0, err
	}
	var fs unix.Statfs_t
	if err = unix.Statfs(path, &fs); err != nil {
		return 0, 0, 0, 0, err
	}
	bsize := uint64(fs.Bsize)
	total = fs.Blocks * bsize
	// Like df: used is everything not free, available is what non-root users can still use.
	used = (fs.Blocks - fs.Bfree) * bsize
	avail = fs.Bavail * bsize
	return uint64(st.Dev), total, used, avail, nil //nolint:unconvert // Dev is int32 on darwin.
}
