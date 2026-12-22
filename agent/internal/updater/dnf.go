package updater

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
	"time"
)

// DnfManager implements the PackageManager interface for dnf (RHEL/CentOS 8+).
type DnfManager struct{}

func (m *DnfManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "dnf", "check-update")

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	// dnf check-update returns 100 if there are updates available, 0 if not.
	if err != nil && cmd.ProcessState.ExitCode() != 100 {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
}

func (m *DnfManager) ApplyUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "dnf", "upgrade", "-y")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func rpmNewerKernel(ctx context.Context, pkg string) bool {
	unameOut, err := execCommandContext(ctx, "uname", "-r").Output()
	if err != nil {
		return false
	}
	runningKernel := strings.TrimSpace(string(unameOut))
	lastOut, err := execCommandContext(ctx, "rpm", "-q", "--last", pkg).Output()
	if err != nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(lastOut)), "\n")
	if len(lines) == 0 {
		return false
	}
	fields := strings.Fields(lines[0])
	if len(fields) == 0 {
		return false
	}
	latest := strings.TrimPrefix(fields[0], pkg+"-")
	return latest != fields[0] && latest != runningKernel
}

func (m *DnfManager) RebootRequired() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := execCommandContext(ctx, "needs-restarting", "-r")
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return true
		}
	}
	return rpmNewerKernel(ctx, "kernel-core") || rpmNewerKernel(ctx, "kernel")
}

func (m *DnfManager) PreFlightCheck(ctx context.Context) error {
	if err := checkCacheAndBoot("/var/cache/dnf", 1024*1024*1024); err != nil {
		return err
	}
	if pidFileActive("/var/run/dnf.pid") {
		return fmt.Errorf("dnf is currently locked or in use")
	}
	if err := execCommandContext(ctx, "pgrep", "-x", "dnf").Run(); err == nil {
		return fmt.Errorf("dnf is currently locked or in use")
	}
	return nil
}
