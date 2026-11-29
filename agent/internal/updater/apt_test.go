package updater

import (
	"context"
	"os"
	"os/exec"
	"testing"
)

func TestAptManagerFull(t *testing.T) {
	oldExec := execCommandContext
	defer func() { execCommandContext = oldExec }()
	oldExecNoCtx := execCommand
	defer func() { execCommand = oldExecNoCtx }()
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldDisk := checkDiskSpaceFunc
	defer func() { checkDiskSpaceFunc = oldDisk }()

	execCommand = func(name string, arg ...string) *exec.Cmd {
		return getMockCommandNoCtx(name, arg...)
	}

	m := &AptManager{}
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
		if _, err := m.ApplyUpdates(ctx, nil); err != nil {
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
		statFunc = func(name string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}
		if err := m.PreFlightCheck(ctx); err != nil {
			t.Errorf("PreFlightCheck failed: %v", err)
		}
	})

	t.Run("Cleanup", func(t *testing.T) {
		execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
			return getMockCommand(ctx, name, arg...)
		}
		if err := m.Cleanup(ctx); err != nil {
			t.Errorf("Cleanup failed: %v", err)
		}
	})
}

func TestAptWaitsForTheDpkgLock(t *testing.T) {
	oldExec := execCommandContext
	defer func() { execCommandContext = oldExec }()
	var calls [][]string
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		calls = append(calls, append([]string{name}, arg...))
		return getMockCommand(ctx, name, arg...)
	}
	m := &AptManager{}
	_, _ = m.ApplyUpdates(context.Background(), nil)
	_ = m.Cleanup(context.Background())
	if len(calls) != 3 {
		t.Fatalf("calls: %v", calls)
	}
	for _, c := range calls {
		if len(c) < 3 || c[1] != "-o" || c[2] != "DPkg::Lock::Timeout=900" {
			t.Errorf("apt-get without lock timeout: %v", c)
		}
	}
}
