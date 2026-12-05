package updater

import (
	"bytes"
	"context"
	"fmt"
	"os/exec"
	"strings"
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

func (m *YumManager) ApplyUpdates(ctx context.Context, packages []string) (UpdateResult, error) {
	args := []string{"update", "-y"}
	if len(packages) > 0 {
		args = append(args, packages...)
	}

	cmd := execCommandContext(ctx, "yum", args...)

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *YumManager) RebootRequired() bool {
	cmd := execCommand("needs-restarting", "-r")
	if err := cmd.Run(); err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 1 {
			return true
		}
	}

	unameOut, err := execCommand("uname", "-r").Output()
	if err == nil {
		runningKernel := strings.TrimSpace(string(unameOut))
		// Extract only the first line (most recent kernel) and compare directly
		rpmOut, err := execCommand("rpm", "-q", "--last", "kernel").Output()
		if err == nil {
			lines := strings.Split(strings.TrimSpace(string(rpmOut)), "\n")
			if len(lines) > 0 {
				latestKernelLine := strings.Fields(lines[0])
				if len(latestKernelLine) > 0 {
					latestKernel := latestKernelLine[0]
					// kernel-VERSION-ARCH -> extract VERSION-ARCH
					parts := strings.SplitN(latestKernel, "kernel-", 2)
					if len(parts) == 2 && parts[1] != runningKernel {
						return true
					}
				}
			}
		}
	}

	return false
}

func (m *YumManager) PreFlightCheck(ctx context.Context) error {
	if err := checkDiskSpaceFunc("/var/lib/rpatch", 1024*1024*1024); err != nil {
		return err
	}
	if _, err := statFunc("/var/run/yum.pid"); err == nil {
		return fmt.Errorf("yum is currently locked or in use")
	}

	cmd := execCommandContext(ctx, "pgrep", "-x", "yum")
	if err := cmd.Run(); err == nil {
		return fmt.Errorf("yum is currently locked or in use")
	}
	return nil
}
