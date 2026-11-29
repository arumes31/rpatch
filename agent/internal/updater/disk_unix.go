//go:build !windows

package updater

import (
	"fmt"
	"math"
	"os"
	"syscall"
)

// CheckDiskSpace ensures there is at least minBytes available on the given path.
func CheckDiskSpace(path string, minBytes uint64) error {
	var stat syscall.Statfs_t
	err := syscallStatfs(path, &stat)
	if err != nil {
		return fmt.Errorf("failed to check disk space: %v", err)
	}

	if stat.Bsize <= 0 {
		return fmt.Errorf("invalid filesystem block size: %d", stat.Bsize)
	}
	var available uint64
	if stat.Bavail > math.MaxUint64/uint64(stat.Bsize) {
		available = math.MaxUint64
	} else {
		available = stat.Bavail * uint64(stat.Bsize)
	}

	if available < minBytes {
		return fmt.Errorf("insufficient disk space: required %d bytes, available %d bytes", minBytes, available)
	}
	return nil
}

// DiskUsage returns the free (available to unprivileged users) and total
// bytes of the filesystem holding path.
func DiskUsage(path string) (free, total uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscallStatfs(path, &stat); err != nil {
		return 0, 0, err
	}
	bs := uint64(stat.Bsize) // #nosec G115 -- block sizes are small positive values.
	return stat.Bavail * bs, stat.Blocks * bs, nil
}

// DeviceID returns the device of the filesystem holding path.
func DeviceID(path string) (uint64, bool) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true // #nosec G115 -- device numbers are non-negative.
}
