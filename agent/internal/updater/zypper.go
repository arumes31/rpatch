package updater

import (
	"bytes"
	"context"
	"fmt"
	"time"
)

// ZypperManager implements the PackageManager interface for zypper (SUSE).
type ZypperManager struct{}

func (m *ZypperManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "zypper", "--non-interactive", "refresh")

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	cmd = execCommandContext(ctx, "zypper", "--non-interactive", "list-updates")
	out.Reset()
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}
	return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
}

func (m *ZypperManager) ApplyUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "zypper", "--non-interactive", "update")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *ZypperManager) RebootRequired() bool {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	cmd := execCommandContext(ctx, "zypper", "needs-rebooting")
	err := cmd.Run()
	return err != nil && cmd.ProcessState.ExitCode() == 102
}

func (m *ZypperManager) PreFlightCheck(ctx context.Context) error {
	if err := checkCacheAndBoot("/var/cache/zypp", 1024*1024*1024); err != nil {
		return err
	}
	if pidFileActive("/var/run/zypp.pid") {
		return fmt.Errorf("zypper is currently locked")
	}
	return nil
}
