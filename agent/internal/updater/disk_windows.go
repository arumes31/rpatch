//go:build windows

package updater

import (
	"fmt"
	"path/filepath"

	"golang.org/x/sys/windows"
)

func diskSpaceEx(path string) (free, total uint64, err error) {
	volume := filepath.VolumeName(path)
	if volume == "" {
		volume = `C:\`
	} else if volume[len(volume)-1] != '\\' {
		volume += `\`
	}
	ptr, err := windows.UTF16PtrFromString(volume)
	if err != nil {
		return 0, 0, err
	}
	var freeAvail, totalBytes, totalFree uint64
	if err := windows.GetDiskFreeSpaceEx(ptr, &freeAvail, &totalBytes, &totalFree); err != nil {
		return 0, 0, err
	}
	return freeAvail, totalBytes, nil
}

// CheckDiskSpace ensures there is at least minBytes available on the root drive of the path.
func CheckDiskSpace(path string, minBytes uint64) error {
	available, _, err := diskSpaceEx(path)
	if err != nil {
		return fmt.Errorf("failed to check disk space on %s: %w", path, err)
	}
	if available < minBytes {
		return fmt.Errorf("insufficient disk space: required %d bytes, available %d bytes", minBytes, available)
	}
	return nil
}

// DiskUsage returns free and total bytes for the volume holding path.
func DiskUsage(path string) (free, total uint64, err error) {
	return diskSpaceEx(path)
}

// DeviceID is not reported on Windows.
func DeviceID(path string) (uint64, bool) { return 0, false }
