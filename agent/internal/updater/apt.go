package updater

import (
	"bytes"
	"context"
	"fmt"
	"os"

	"strings"
)

// lockWait makes apt wait for the dpkg lock (held by unattended-upgrades,
// for example) instead of failing at once with exit status 100.
var lockWait = []string{"-o", "DPkg::Lock::Timeout=900"}

// AptManager implements the PackageManager interface for apt (Debian/Ubuntu).
type AptManager struct{}

func (m *AptManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "apt-get", append(lockWait, "update")...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	// Simulate the same upgrade ApplyUpdates runs, so the count includes
	// packages that need new dependencies (new kernels).
	cmd = execCommandContext(ctx, "apt-get", "-s", "upgrade", "--with-new-pkgs")
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")

	out.Reset()
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *AptManager) ApplyUpdates(ctx context.Context, packages []string) (UpdateResult, error) {
	// Feature 1: Dependency-aware ordering (Kernel should typically be last)
	ordered := orderPackages(packages)

	// --with-new-pkgs installs new dependencies such as a new kernel ABI,
	// which plain "upgrade" holds back; it never removes packages. Keep
	// local config files instead of prompting.
	args := append([]string{"-y", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold"}, "upgrade", "--with-new-pkgs")
	if len(ordered) > 0 {
		args = append([]string{"-y", "-o", "Dpkg::Options::=--force-confdef", "-o", "Dpkg::Options::=--force-confold", "install"}, ordered...)
	}

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	run := func(env []string, name string, arg ...string) error {
		cmd := execCommandContext(ctx, name, arg...)
		cmd.Env = append(os.Environ(), env...)
		cmd.Stdout = w
		cmd.Stderr = w
		return cmd.Run()
	}
	env := []string{"DEBIAN_FRONTEND=noninteractive", "NEEDRESTART_MODE=a"}
	if err := run(env, "apt-get", append(lockWait, "update")...); err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	upgrade := append(append([]string{}, lockWait...), args...)
	before := out.Len()
	err := run(env, "apt-get", upgrade...)
	if err != nil && strings.Contains(out.String()[before:], "dpkg was interrupted") {
		_, _ = fmt.Fprintln(w, "rpatch: dpkg was interrupted; running dpkg --configure -a and retrying")
		if err = run(env, "dpkg", "--configure", "-a"); err == nil {
			err = run(env, "apt-get", upgrade...)
		}
	}
	if err == nil {
		if _, serr := statFunc("/usr/sbin/needrestart"); serr == nil {
			// Restart services still running outdated libraries (not -b:
			// batch mode only lists them). Its config keeps docker,
			// systemd-logind and similar services out.
			_, _ = fmt.Fprintln(w, "rpatch: needrestart")
			// The upgrade itself succeeded; a restart failure is reported, not fatal.
			if nerr := run(env, "needrestart", "-r", "a"); nerr != nil {
				_, _ = fmt.Fprintf(w, "rpatch: needrestart failed, some services may still run old libraries: %v\n", nerr)
			}
		}
	}
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func orderPackages(packages []string) []string {
	if len(packages) == 0 {
		return packages
	}

	var normal, late []string
	for _, p := range packages {
		if strings.Contains(p, "linux-image") || strings.Contains(p, "kernel") {
			late = append(late, p)
		} else {
			normal = append(normal, p)
		}
	}
	return append(normal, late...)
}

func (m *AptManager) RebootRequired() bool {
	_, err := statFunc("/var/run/reboot-required")
	return err == nil
}

func (m *AptManager) PreFlightCheck(ctx context.Context) error {
	// Downloads land in /var/cache/apt; a new kernel and initramfs in /boot.
	if err := checkDiskSpaceFunc("/var/cache/apt", 1024*1024*1024); err != nil {
		// Old downloaded .debs often fill a small disk; drop them and retry.
		if cerr := execCommandContext(ctx, "apt-get", append(lockWait, "clean")...).Run(); cerr != nil {
			return fmt.Errorf("/var/cache/apt: %w (apt-get clean: %v)", err, cerr)
		}
		if err := checkDiskSpaceFunc("/var/cache/apt", 1024*1024*1024); err != nil {
			return fmt.Errorf("/var/cache/apt: %w (after apt-get clean)", err)
		}
	}
	if _, err := statFunc("/boot"); err == nil {
		if err := checkDiskSpaceFunc("/boot", 150*1024*1024); err != nil {
			return fmt.Errorf("/boot: %w", err)
		}
	}

	// A busy dpkg lock is not an error: apt waits for it (lockWait).
	return nil
}

func (m *AptManager) Cleanup(ctx context.Context) error {
	cmd := execCommandContext(ctx, "apt-get", append(lockWait, "autoremove", "-y")...)
	cmd.Env = append(os.Environ(), "DEBIAN_FRONTEND=noninteractive")
	return cmd.Run()
}
