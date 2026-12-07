package updater

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"runtime"
	"strings"
)

// UpdateResult represents the outcome of an update operation.
type UpdateResult struct {
	Success bool
	Output  string
	Error   error
}

var (
	execCommand        = exec.Command
	execCommandContext = exec.CommandContext
	statFunc           = os.Stat
	readFileFunc       = os.ReadFile
	readDirFunc        = os.ReadDir
	geteuidFunc        = os.Geteuid
	removeFunc         = os.Remove
	removeAllFunc      = os.RemoveAll
	osExecutableFunc   = os.Executable
	goosFunc           = func() string { return runtime.GOOS }
	checkDiskSpaceFunc = CheckDiskSpace
	isWindowsFunc      = func() bool { return os.PathSeparator == '\\' }
)

// PackageManager defines the interface for OS-specific package managers.
type PackageManager interface {
	// CheckUpdates checks for available updates.
	CheckUpdates(ctx context.Context) (UpdateResult, error)
	// ApplyUpdates applies all available updates or specific packages.
	ApplyUpdates(ctx context.Context, packages []string) (UpdateResult, error)
	// RebootRequired checks if a reboot is needed after updates.
	RebootRequired() bool
	// PreFlightCheck verifies conditions (e.g. disk space, process locks) before patching.
	PreFlightCheck(ctx context.Context) error
}

// isAdmin checks if the current process has administrator/root privileges.
func isAdmin() bool {
	if goosFunc() == "windows" {
		// On Windows, check for administrator status using net session
		cmd := execCommand("net", "session")
		if err := cmd.Run(); err == nil {
			return true
		}
		return false
	}
	// On Unix, check for root
	return geteuidFunc() == 0
}

// CanSelfDestruct reports why SelfDestruct cannot run, or nil. The agent
// checks it before it reports the uninstall, which stops the agent itself.
func CanSelfDestruct() error {
	if !isAdmin() {
		return fmt.Errorf("self destruct requires root/administrator privileges")
	}
	return nil
}

// SelfDestruct completely uninstalls the agent, removes its configuration, and stops the service.
func SelfDestruct() error {
	if err := CanSelfDestruct(); err != nil {
		return err
	}

	var errs []error
	stop := "true" // Unix: the detached script stops the service (see below)

	if goosFunc() == "windows" {
		// Windows service cleanup
		_ = execCommand("sc.exe", "stop", "rpatch-agent").Run()
		_ = execCommand("sc.exe", "delete", "rpatch-agent").Run()

		// Remove configuration and state
		pd := os.Getenv("PROGRAMDATA")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		if err := removeAllFunc(pd + `\rpatch`); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	} else {
		// Unix: disable and remove the service first. Stopping it ends this
		// process, so the stop runs in the detached script below.
		if _, err := statFunc("/etc/systemd/system/rpatch-agent.service"); err == nil {
			_ = execCommand("systemctl", "disable", "rpatch-agent").Run()
			if err := removeFunc("/etc/systemd/system/rpatch-agent.service"); err != nil {
				errs = append(errs, err)
			}
			_ = execCommand("systemctl", "daemon-reload").Run()
			stop = "systemctl stop rpatch-agent"
		}
		if _, err := statFunc("/etc/init.d/rpatch-agent"); err == nil {
			_ = execCommand("rc-update", "del", "rpatch-agent", "default").Run()
			// rc-service needs the init script to stop the service.
			stop = "rc-service rpatch-agent stop; rm -f /etc/init.d/rpatch-agent /var/log/rpatch-agent.log"
		}

		// Remove configuration and state
		if err := removeAllFunc("/etc/rpatch"); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
		if err := removeAllFunc("/var/lib/rpatch"); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}

	// Remove binary (spawn a detached process to delete the binary after a delay)
	var cmd *exec.Cmd
	exePath, err := osExecutableFunc()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %v", err)
	}

	if goosFunc() == "windows" {
		// Use proper quoting to avoid injection
		script := fmt.Sprintf(`ping 127.0.0.1 -n 3 > nul & del /F /Q "%s"`, exePath)
		cmd = execCommand("cmd.exe", "/C", script)
	} else {
		// Single-quote the path on Unix to prevent shell injection. The
		// second removal catches files the agent wrote before it stopped.
		escapedPath := "'" + strings.ReplaceAll(exePath, "'", "'\\''") + "'"
		script := fmt.Sprintf(`sleep 2; %s; rm -rf /etc/rpatch /var/lib/rpatch; rm -f %s`, stop, escapedPath)
		cmd = execCommand("sh", "-c", script)
	}
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		return fmt.Errorf("self destruct completed with errors: %v", errs)
	}
	return nil
}

// DetectPackageManager determines the underlying OS package manager.
func DetectPackageManager() (PackageManager, error) {
	// Check for apk (Alpine)
	if _, err := statFunc("/sbin/apk"); err == nil {
		return &ApkManager{}, nil
	}

	// Check for apt (Debian/Ubuntu)
	if _, err := statFunc("/usr/bin/apt-get"); err == nil {
		return &AptManager{}, nil
	}

	// Check for dnf (RHEL/CentOS/Rocky/Alma 8+)
	if _, err := statFunc("/usr/bin/dnf"); err == nil {
		return &DnfManager{}, nil
	}

	// Check for yum (Older RHEL/CentOS)
	if _, err := statFunc("/usr/bin/yum"); err == nil {
		return &YumManager{}, nil
	}

	// Check for pacman (Arch Linux)
	if _, err := statFunc("/usr/bin/pacman"); err == nil {
		return &PacmanManager{}, nil
	}

	// Check for zypper (SUSE)
	if _, err := statFunc("/usr/bin/zypper"); err == nil {
		return &ZypperManager{}, nil
	}

	// Check if running on Windows
	if isWindowsFunc() {
		return DetectWindowsManager()
	}

	return nil, fmt.Errorf("unsupported or unknown package manager")
}

// DetectWindowsManager returns the WindowsManager if compiled for Windows, else an error.
// This will be implemented conditionally.

// runningKernelReplaced reports whether the running kernel's module directory
// is gone, which happens when a kernel upgrade replaced it (Alpine has no
// reboot-required marker).
func runningKernelReplaced() bool {
	release, err := readFileFunc("/proc/sys/kernel/osrelease")
	if err != nil {
		return false
	}
	// Containers and VPS guests without their own kernel have no modules
	// directory at all; only a replaced kernel leaves other versions behind.
	entries, err := readDirFunc("/lib/modules")
	if err != nil || len(entries) == 0 {
		return false
	}
	_, err = statFunc("/lib/modules/" + strings.TrimSpace(string(release)))
	return os.IsNotExist(err)
}

// CountPending counts upgradable packages in CheckUpdates output, -1 if the
// package manager's output format is not known.
func CountPending(pm PackageManager, output string) int {
	var match func(string) bool
	switch pm.(type) {
	case *AptManager:
		match = func(l string) bool { return strings.HasPrefix(l, "Inst ") }
	case *ApkManager:
		match = func(l string) bool { return strings.Contains(l, " < ") }
	default:
		return -1
	}
	n := 0
	for _, l := range strings.Split(output, "\n") {
		if match(l) {
			n++
		}
	}
	return n
}
