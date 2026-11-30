package updater

import (
	"bytes"
	"context"
	"errors"
	"os"
	"os/exec"
	"strings"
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
		if name == "apt-get" {
			calls = append(calls, append([]string{name}, arg...))
		}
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

func TestAptRecoversInterruptedDpkg(t *testing.T) {
	oldExec, oldStat := execCommandContext, statFunc
	t.Cleanup(func() { execCommandContext, statFunc = oldExec, oldStat })
	statFunc = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	var calls []string
	upgrades := 0
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		calls = append(calls, name+" "+arg[len(arg)-1])
		if name == "apt-get" && arg[len(arg)-1] == "--with-new-pkgs" {
			if upgrades++; upgrades == 1 {
				return exec.CommandContext(ctx, "sh", "-c", "echo 'E: dpkg was interrupted, you must manually run dpkg --configure -a'; exit 100")
			}
		}
		return exec.CommandContext(ctx, "true")
	}
	var live bytes.Buffer
	res, err := (&AptManager{}).ApplyUpdates(WithProgress(context.Background(), &live), nil)
	if err != nil || !res.Success {
		t.Fatalf("not recovered: %v\n%s", err, res.Output)
	}
	want := "apt-get update,apt-get --with-new-pkgs,dpkg -a,apt-get --with-new-pkgs"
	if got := strings.Join(calls, ","); got != want {
		t.Fatalf("commands: %s", got)
	}

	// With needrestart installed, services are restarted (-r a, not batch -b).
	statFunc = func(string) (os.FileInfo, error) { return nil, nil }
	calls, upgrades = nil, 1
	var args []string
	inner := execCommandContext
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		if name == "needrestart" {
			args = arg
		}
		return inner(ctx, name, arg...)
	}
	if _, err := (&AptManager{}).ApplyUpdates(context.Background(), nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(args, " ") != "-r a" {
		t.Fatalf("needrestart args: %v", args)
	}
	if !strings.Contains(live.String(), "dpkg was interrupted") {
		t.Fatalf("output not streamed: %q", live.String())
	}
}

func TestAptPreFlightCleansCacheWhenLow(t *testing.T) {
	oldExec, oldStat, oldDisk := execCommandContext, statFunc, checkDiskSpaceFunc
	t.Cleanup(func() { execCommandContext, statFunc, checkDiskSpaceFunc = oldExec, oldStat, oldDisk })
	statFunc = func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	cleaned := false
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		cleaned = cleaned || (name == "apt-get" && arg[len(arg)-1] == "clean")
		return exec.CommandContext(ctx, "true")
	}
	checkDiskSpaceFunc = func(string, uint64) error {
		if !cleaned {
			return errors.New("insufficient disk space")
		}
		return nil
	}
	if err := (&AptManager{}).PreFlightCheck(context.Background()); err != nil || !cleaned {
		t.Fatalf("err=%v cleaned=%v", err, cleaned)
	}
	checkDiskSpaceFunc = func(string, uint64) error { return errors.New("insufficient disk space") }
	if err := (&AptManager{}).PreFlightCheck(context.Background()); err == nil {
		t.Fatal("still-full disk passed pre-flight")
	}
}
