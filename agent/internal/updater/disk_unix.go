//go:build !windows

package updater

import (
	"fmt"
	"math"
	"os"
	"syscall"
)

func diskBytes(blocks uint64, bsize uint64) uint64 {
	if blocks > math.MaxUint64/bsize {
		return math.MaxUint64
	}
	return blocks * bsize
}

func diskStats(path string) (free, total uint64, err error) {
	var stat syscall.Statfs_t
	if err := syscallStatfs(path, &stat); err != nil {
		return 0, 0, err
	}
	if stat.Bsize <= 0 {
		return 0, 0, fmt.Errorf("invalid filesystem block size: %d", stat.Bsize)
	}
	bs := uint64(stat.Bsize)
	return diskBytes(stat.Bavail, bs), diskBytes(stat.Blocks, bs), nil
}

// CheckDiskSpace ensures there is at least minBytes available on the given path.
func CheckDiskSpace(path string, minBytes uint64) error {
	available, _, err := diskStats(path)
	if err != nil {
		return fmt.Errorf("failed to check disk space: %v", err)
	}
	if available < minBytes {
		return fmt.Errorf("insufficient disk space: required %d bytes, available %d bytes", minBytes, available)
	}
	return nil
}

// DiskUsage returns the free (available to unprivileged users) and total
// bytes of the filesystem holding path.
func DiskUsage(path string) (free, total uint64, err error) {
	return diskStats(path)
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
