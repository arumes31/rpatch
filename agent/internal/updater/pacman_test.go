package updater

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestPacmanManagerFull(t *testing.T) {
	oldExec := execCommandContext
	defer func() { execCommandContext = oldExec }()
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldDisk := checkDiskSpaceFunc
	defer func() { checkDiskSpaceFunc = oldDisk }()

	m := &PacmanManager{}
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
		statFunc = func(name string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}
		if err := m.PreFlightCheck(ctx); err != nil {
			t.Errorf("PreFlightCheck failed: %v", err)
		}
	})
}

func TestPacmanNothingOutdatedAndFullUpgrade(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() { execCommandContext = oldExec })
	var calls []string
	qu := "exit 1" // pacman -Qu: nothing outdated
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		calls = append(calls, name+" "+strings.Join(arg, " "))
		if len(arg) > 0 && arg[0] == "-Qu" {
			return exec.CommandContext(ctx, "sh", "-c", qu)
		}
		return exec.CommandContext(ctx, "true")
	}
	m := &PacmanManager{}
	if res, err := m.CheckUpdates(context.Background()); err != nil || !res.Success {
		t.Fatalf("exit 1 without output must be success: %v", err)
	}
	qu = "echo 'error: db'; exit 1"
	if _, err := m.CheckUpdates(context.Background()); err == nil {
		t.Fatal("exit 1 with output must fail")
	}
	calls = nil
	if _, err := m.ApplyUpdates(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Join(calls, ",") != "pacman -Syu --noconfirm" {
		t.Fatalf("calls: %v", calls)
	}
}
