package updater

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func TestUpdateResult(t *testing.T) {
	res := UpdateResult{Success: true, Output: "done"}
	if !res.Success || res.Output != "done" {
		t.Errorf("Expected success and 'done' output, got Success:%v, Output:%s", res.Success, res.Output)
	}
}

func TestSelfDestructPrivileges(t *testing.T) {
	oldEuid := geteuidFunc
	defer func() { geteuidFunc = oldEuid }()
	oldGoos := goosFunc
	defer func() { goosFunc = oldGoos }()
	oldExec := execCommand
	defer func() { execCommand = oldExec }()

	// Test Unix non-root
	goosFunc = func() string { return "linux" }
	geteuidFunc = func() int { return 1000 }
	err := SelfDestruct()
	if err == nil || err.Error() != "self destruct requires root/administrator privileges" {
		t.Errorf("Expected root privilege error, got %v", err)
	}

	// Test Windows non-admin
	goosFunc = func() string { return "windows" }
	execCommand = func(name string, arg ...string) *exec.Cmd {
		if name == "net" {
			return exec.Command("false") // simulates non-admin
		}
		return getMockCommandNoCtx(name, arg...)
	}
	err = SelfDestruct()
	if err == nil || err.Error() != "self destruct requires root/administrator privileges" {
		t.Errorf("Expected admin privilege error, got %v", err)
	}
}

func TestDetectPackageManager(t *testing.T) {
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldIsWindows := isWindowsFunc
	defer func() { isWindowsFunc = oldIsWindows }()

	tests := []struct {
		name        string
		mockStat    func(string) (os.FileInfo, error)
		isWindows   bool
		expected    string
		expectError bool
	}{
		{"apk", func(n string) (os.FileInfo, error) {
			if n == "/sbin/apk" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.ApkManager", false},
		{"apt", func(n string) (os.FileInfo, error) {
			if n == "/usr/bin/apt-get" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.AptManager", false},
		{"dnf", func(n string) (os.FileInfo, error) {
			if n == "/usr/bin/dnf" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.DnfManager", false},
		{"yum", func(n string) (os.FileInfo, error) {
			if n == "/usr/bin/yum" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.YumManager", false},
		{"pacman", func(n string) (os.FileInfo, error) {
			if n == "/usr/bin/pacman" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.PacmanManager", false},
		{"zypper", func(n string) (os.FileInfo, error) {
			if n == "/usr/bin/zypper" {
				return nil, nil
			}
			return nil, os.ErrNotExist
		}, false, "*updater.ZypperManager", false},
		{"windows", func(n string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}, true, "*updater.WindowsManager", runtime.GOOS != "windows"},
		{"unsupported", func(n string) (os.FileInfo, error) {
			return nil, os.ErrNotExist
		}, false, "", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			statFunc = tt.mockStat
			isWindowsFunc = func() bool { return tt.isWindows }
			pm, err := DetectPackageManager()
			if tt.expectError {
				if err == nil {
					t.Error("Expected error, got nil")
				}
				return
			}
			if err != nil {
				t.Fatalf("Failed to detect %s: %v", tt.name, err)
			}
			if fmt.Sprintf("%T", pm) != tt.expected {
				t.Errorf("Expected %s, got %T", tt.expected, pm)
			}
		})
	}
}

func TestSelfDestruct(t *testing.T) {
	oldEuid := geteuidFunc
	defer func() { geteuidFunc = oldEuid }()
	oldExec := execCommand
	defer func() { execCommand = oldExec }()
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldExe := osExecutableFunc
	defer func() { osExecutableFunc = oldExe }()
	oldGoos := goosFunc
	defer func() { goosFunc = oldGoos }()
	oldLookPath := lookPathFunc
	defer func() { lookPathFunc = oldLookPath }()

	geteuidFunc = func() int { return 0 }
	osExecutableFunc = func() (string, error) { return "/path/to/exe", nil }

	// Stopping the service ends the agent: only the detached worker may stop
	// it, and it does all the removals.
	linux := func(t *testing.T, paths []string, systemdRun bool, want string) {
		t.Helper()
		goosFunc = func() string { return "linux" }
		statFunc = func(name string) (os.FileInfo, error) {
			for _, p := range paths {
				if name == p {
					return nil, nil
				}
			}
			return nil, os.ErrNotExist
		}
		lookPathFunc = func(string) (string, error) {
			if systemdRun {
				return "/usr/bin/systemd-run", nil
			}
			return "", exec.ErrNotFound
		}
		var calls []string
		execCommand = func(name string, arg ...string) *exec.Cmd {
			calls = append(calls, name+" "+strings.Join(arg, " "))
			return getMockCommandNoCtx(name, arg...)
		}
		if err := SelfDestruct(); err != nil {
			t.Errorf("SelfDestruct failed: %v", err)
		}
		if len(calls) != 1 || calls[0] != want {
			t.Errorf("calls %q, want %q", calls, want)
		}
	}
	const files = "; rm -rf /etc/rpatch /var/lib/rpatch; rm -f '/path/to/exe' '/path/to/exe.bak'"
	t.Run("Systemd", func(t *testing.T) {
		// The init script of an older install must not replace the systemd stop.
		linux(t, []string{"/run/systemd/system", "/etc/systemd/system/rpatch-agent.service", "/etc/init.d/rpatch-agent"}, true,
			"systemd-run --no-block --collect sh -c sleep 2; systemctl stop rpatch-agent; systemctl disable rpatch-agent; rm -f /etc/systemd/system/rpatch-agent.service; systemctl daemon-reload"+files)
	})
	t.Run("SystemdWithoutSystemdRun", func(t *testing.T) {
		linux(t, []string{"/run/systemd/system", "/etc/systemd/system/rpatch-agent.service"}, false,
			"sh -c sleep 2; systemctl stop rpatch-agent; systemctl disable rpatch-agent; rm -f /etc/systemd/system/rpatch-agent.service; systemctl daemon-reload"+files)
	})
	t.Run("OpenRC", func(t *testing.T) {
		linux(t, []string{"/etc/systemd/system/rpatch-agent.service", "/etc/init.d/rpatch-agent"}, true,
			"sh -c sleep 2; rc-service rpatch-agent stop; rc-update del rpatch-agent default; rm -f /etc/init.d/rpatch-agent /var/log/rpatch-agent.log"+files)
	})

	t.Run("FullSuccessWindows", func(t *testing.T) {
		goosFunc = func() string { return "windows" }
		statFunc = func(name string) (os.FileInfo, error) { return nil, os.ErrNotExist }
		var gotName string
		var gotArgs []string
		var gotCmd *exec.Cmd
		execCommand = func(name string, arg ...string) *exec.Cmd {
			gotName, gotArgs = name, arg
			gotCmd = getMockCommandNoCtx(name, arg...)
			return gotCmd
		}

		if err := SelfDestruct(); err != nil {
			t.Errorf("SelfDestruct failed: %v", err)
		}
		if gotName != "powershell.exe" || len(gotArgs) != 4 || gotArgs[0] != "-NoProfile" || gotArgs[1] != "-NonInteractive" || gotArgs[2] != "-Command" {
			t.Fatalf("unexpected Windows worker command: %s %q", gotName, gotArgs)
		}
		if strings.Contains(gotArgs[3], "/path/to/exe") {
			t.Fatalf("executable path must be passed via env, not interpolated: %s", gotArgs[3])
		}
		envStr := strings.Join(gotCmd.Env, "\n")
		if !strings.Contains(envStr, "RPATCH_EXE=/path/to/exe") || !strings.Contains(envStr, "RPATCH_PROGRAMDATA=") {
			t.Fatalf("missing RPATCH_* env vars in Windows worker: %v", gotCmd.Env)
		}
	})

	t.Run("ExecutableFailure", func(t *testing.T) {
		osExecutableFunc = func() (string, error) { return "", fmt.Errorf("exe error") }
		err := SelfDestruct()
		if err == nil || err.Error() != "failed to get executable path: exe error" {
			t.Errorf("Expected executable error, got %v", err)
		}
		osExecutableFunc = func() (string, error) { return "/path/to/exe", nil }
	})

	t.Run("StartFailureWindows", func(t *testing.T) {
		goosFunc = func() string { return "windows" }
		execCommand = func(string, ...string) *exec.Cmd {
			return exec.Command("nonexistent-command-that-fails-to-start")
		}

		if err := SelfDestruct(); err == nil {
			t.Error("Expected failure due to Windows worker start failure")
		}
	})

	t.Run("StartFailure", func(t *testing.T) {
		goosFunc = func() string { return "linux" }
		statFunc = func(name string) (os.FileInfo, error) { return nil, os.ErrNotExist }
		lookPathFunc = func(string) (string, error) { return "", exec.ErrNotFound }
		execCommand = func(name string, arg ...string) *exec.Cmd {
			if name == "sh" || name == "cmd.exe" {
				return exec.Command("nonexistent-command-that-fails-to-start")
			}
			return getMockCommandNoCtx(name, arg...)
		}

		err := SelfDestruct()
		if err == nil {
			t.Error("Expected failure due to cmd.Start failure")
		}
	})
}

func TestSelfDestruct_SystemdFailures(t *testing.T) {
	oldEuid := geteuidFunc
	defer func() { geteuidFunc = oldEuid }()
	oldExec := execCommand
	defer func() { execCommand = oldExec }()
	oldStat := statFunc
	defer func() { statFunc = oldStat }()
	oldExe := osExecutableFunc
	defer func() { osExecutableFunc = oldExe }()
	oldGoos := goosFunc
	defer func() { goosFunc = oldGoos }()

	geteuidFunc = func() int { return 0 }
	osExecutableFunc = func() (string, error) { return "/path/to/exe", nil }
	goosFunc = func() string { return "linux" }
	statFunc = func(name string) (os.FileInfo, error) {
		if name == "/etc/systemd/system/rpatch-agent.service" {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	execCommand = func(name string, arg ...string) *exec.Cmd {
		return getMockCommandNoCtx(name, arg...)
	}

	err := SelfDestruct()
	if err != nil {
		t.Errorf("Expected success even if systemctl fails (it ignores Run() errors), got %v", err)
	}
}

func TestRunningKernelReplaced(t *testing.T) {
	oldRead, oldDir, oldStat := readFileFunc, readDirFunc, statFunc
	t.Cleanup(func() { readFileFunc, readDirFunc, statFunc = oldRead, oldDir, oldStat })
	readFileFunc = func(string) ([]byte, error) { return []byte("6.18.58-0-lts\n"), nil }
	modules := map[string]bool{}
	readDirFunc = func(string) ([]os.DirEntry, error) {
		if len(modules) == 0 {
			return nil, os.ErrNotExist
		}
		return make([]os.DirEntry, len(modules)), nil
	}
	statFunc = func(p string) (os.FileInfo, error) {
		if modules[filepath.Base(p)] {
			return nil, nil
		}
		return nil, os.ErrNotExist
	}
	if runningKernelReplaced() {
		t.Error("host without /lib/modules (container/VPS) must not need a reboot")
	}
	modules["6.18.58-0-lts"] = true
	if runningKernelReplaced() {
		t.Error("running kernel present: no reboot needed")
	}
	delete(modules, "6.18.58-0-lts")
	modules["6.18.60-0-lts"] = true
	if !runningKernelReplaced() {
		t.Error("running kernel replaced by an upgrade: reboot needed")
	}
}

func TestCountPending(t *testing.T) {
	apt := "Reading package lists...\nInst libc6 [2.36-9] (2.36-9+deb12u1 Debian:12.8/stable [amd64])\nInst bash [5.2-1] (5.2-2 Debian)\nConf libc6\n"
	if n := CountPending(&AptManager{}, apt); n != 2 {
		t.Errorf("apt: %d", n)
	}
	apk := "Installed:                                Available:\nbusybox-1.36.1-r29                      < 1.36.1-r31\nmusl-1.2.5-r0                           < 1.2.5-r1\n"
	if n := CountPending(&ApkManager{}, apk); n != 2 {
		t.Errorf("apk: %d", n)
	}
	if n := CountPending(&DnfManager{}, "x"); n != -1 {
		t.Errorf("unknown format: %d", n)
	}
}
