package updater

import (
	"context"
	"os"
	"os/exec"
	"testing"
)

func TestApkManagerFull(t *testing.T) {
	oldExec := execCommandContext
	defer func() { execCommandContext = oldExec }()
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldDisk := checkDiskSpaceFunc
	defer func() { checkDiskSpaceFunc = oldDisk }()

	m := &ApkManager{}
	ctx := context.Background()
	checkDiskSpaceFunc = func(path string, minBytes uint64) error { return nil }

	t.Run("CheckUpdates", func(t *testing.T) {
		execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
			return getMockCommand(ctx, name, arg...)
		}
		if _, err := m.CheckUpdates(ctx); err != nil {
			t.Errorf("CheckUpdates failed: %v", err)
		}
	})

	t.Run("ApplyUpdates", func(t *testing.T) {
		execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
			return getMockCommand(ctx, name, arg...)
		}
		if _, err := m.ApplyUpdates(ctx); err != nil {
			t.Errorf("ApplyUpdates failed: %v", err)
		}
	})

	t.Run("RebootRequired", func(t *testing.T) {
		statFunc = func(name string) (os.FileInfo, error) {
			return nil, nil
		}
		m.RebootRequired()
	})

	t.Run("PreFlightCheck", func(t *testing.T) {
		// apk leaves /lib/apk/db/lock in place on idle hosts; it must not fail the check.
		statFunc = func(name string) (os.FileInfo, error) {
			return nil, nil
		}
		if err := m.PreFlightCheck(ctx); err != nil {
			t.Errorf("PreFlightCheck failed: %v", err)
		}
	})
}
