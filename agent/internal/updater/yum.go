package updater

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"time"
)

// YumManager implements the PackageManager interface for yum (Older RHEL/CentOS).
type YumManager struct{}

func (m *YumManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "yum", "check-update", "-y")

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err != nil && cmd.ProcessState.ExitCode() != 100 {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
}

func (m *YumManager) ApplyUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "yum", "update", "-y")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *YumManager) RebootRequired() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := execCommandContext(ctx, "needs-restarting", "-r")
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return true
		}
	}
	return rpmNewerKernel(ctx, "kernel")
}

func (m *YumManager) PreFlightCheck(ctx context.Context) error {
	if err := checkCacheAndBoot("/var/cache/yum", 1024*1024*1024); err != nil {
		return err
	}
	if pidFileActive("/var/run/yum.pid") {
		return fmt.Errorf("yum is currently locked or in use")
	}
	if err := execCommandContext(ctx, "pgrep", "-x", "yum").Run(); err == nil {
		return fmt.Errorf("yum is currently locked or in use")
	}
	return nil
}
