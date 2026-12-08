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
	removeAllFunc      = os.RemoveAll
	lookPathFunc       = exec.LookPath
	osExecutableFunc   = os.Executable
	goosFunc           = func() string { return runtime.GOOS }
	checkDiskSpaceFunc = CheckDiskSpace
	isWindowsFunc      = func() bool { return os.PathSeparator == '\\' }
)

// PackageManager defines the interface for OS-specific package managers.
type PackageManager interface {
	// CheckUpdates checks for available updates.
	CheckUpdates(ctx context.Context) (UpdateResult, error)
	// ApplyUpdates applies all available updates.
	ApplyUpdates(ctx context.Context) (UpdateResult, error)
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

	exePath, err := osExecutableFunc()
	if err != nil {
		return fmt.Errorf("failed to get executable path: %v", err)
	}

	var errs []error
	var cmd *exec.Cmd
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
		// Remove the binary from a detached process after a delay.
		script := fmt.Sprintf(`ping 127.0.0.1 -n 3 > nul & del /F /Q "%s" "%s.bak"`, exePath, exePath)
		cmd = execCommand("cmd.exe", "/C", script)
	} else {
		// Unix: stopping the service ends this process, so a detached worker
		// does everything (stop, remove the service, files and binary); if it
		// cannot start, the installation stays intact.
		_, statErr := statFunc("/run/systemd/system")
		systemd := statErr == nil
		_, unitErr := statFunc("/etc/systemd/system/rpatch-agent.service")
		_, initErr := statFunc("/etc/init.d/rpatch-agent")
		service := "true"
		switch {
		case unitErr == nil && (systemd || initErr != nil):
			service = "systemctl stop rpatch-agent; systemctl disable rpatch-agent; rm -f /etc/systemd/system/rpatch-agent.service; systemctl daemon-reload"
		case initErr == nil:
			// rc-service needs the init script to stop the service.
			service = "rc-service rpatch-agent stop; rc-update del rpatch-agent default; rm -f /etc/init.d/rpatch-agent /var/log/rpatch-agent.log"
		}
		// Single-quote the path to prevent shell injection.
		quote := func(p string) string { return "'" + strings.ReplaceAll(p, "'", "'\\''") + "'" }
		// .bak: left by agent versions that updated with two renames.
		script := fmt.Sprintf(`sleep 2; %s; rm -rf /etc/rpatch /var/lib/rpatch; rm -f %s %s`, service, quote(exePath), quote(exePath+".bak"))
		args := []string{"sh", "-c", script}
		if _, err := lookPathFunc("systemd-run"); err == nil && systemd {
			// A transient unit outside the agent's cgroup survives its stop.
			args = append([]string{"systemd-run", "--no-block", "--collect"}, args...)
		}
		cmd = execCommand(args[0], args[1:]...)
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
