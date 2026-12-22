//go:build !windows

package main

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
)

func restrictTokenPath(path string, directory bool) error {
	mode := os.FileMode(0600)
	if directory {
		mode = 0700
	}
	return os.Chmod(path, mode)
}

func rebootHost() error {
	return exec.Command("reboot").Run()
}

func cleanupOldBackup() {}

func platformHostInfo() (osVersion, kernel, bootID string) {
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- fixed system paths.
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	for _, line := range strings.Split(read("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			osVersion = strings.Trim(v, `"`)
		}
	}
	return osVersion, read("/proc/sys/kernel/osrelease"), read("/proc/sys/kernel/random/boot_id")
}

func restartWindowsAgent() ([]byte, error) {
	return nil, fmt.Errorf("windows service restart is unavailable on this platform")
}
