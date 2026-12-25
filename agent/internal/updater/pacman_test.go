package updater

import (
	"context"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestPacmanNothingOutdatedAndFullUpgrade(t *testing.T) {
	oldExec := execCommandContext
	t.Cleanup(func() { execCommandContext = oldExec })
	var calls []string
	quOutput := false // pacman -Qu: exit 1, with or without output
	execCommandContext = func(ctx context.Context, name string, arg ...string) *exec.Cmd {
		calls = append(calls, name+" "+strings.Join(arg, " "))
		if len(arg) == 0 || arg[0] != "-Qu" {
			return getMockCommand(ctx, name, arg...)
		}
		if !quOutput {
			return getMockCommand(ctx, "pgrep") // exits 1 without output
		}
		if runtime.GOOS == "windows" {
			return exec.CommandContext(ctx, "cmd.exe", "/c", "echo error: db& exit 1")
		}
		return exec.CommandContext(ctx, "sh", "-c", "echo 'error: db'; exit 1")
	}
	m := &PacmanManager{}
	if res, err := m.CheckUpdates(context.Background()); err != nil || !res.Success {
		t.Fatalf("exit 1 without output must be success: %v", err)
	}
	quOutput = true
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
