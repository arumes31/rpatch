package updater

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// PacmanManager implements the PackageManager interface for pacman (Arch Linux).
type PacmanManager struct{}

func (m *PacmanManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	var out bytes.Buffer
	// Never run `pacman -Sy` against the live sync DB: Arch does not support
	// partial upgrades left behind by syncing without upgrading.
	if _, err := lookPathFunc("checkupdates"); err == nil {
		cmd := execCommandContext(ctx, "checkupdates")
		cmd.Stdout = &out
		cmd.Stderr = &out
		err = cmd.Run()
		// checkupdates exits 2 when there are no updates available.
		if err != nil && cmd.ProcessState.ExitCode() != 2 {
			return UpdateResult{Success: false, Output: out.String(), Error: err}, err
		}
		return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
	}

	dbPath, err := os.MkdirTemp("", "rpatch-pacman-*")
	if err != nil {
		return UpdateResult{Success: false, Error: err}, err
	}
	defer func() { _ = os.RemoveAll(dbPath) }()
	if err := os.Symlink("/var/lib/pacman/local", filepath.Join(dbPath, "local")); err != nil {
		return UpdateResult{Success: false, Error: err}, err
	}

	cmd := execCommandContext(ctx, "pacman", "-Sy", "--dbpath", dbPath)
	cmd.Stdout = &out
	cmd.Stderr = &out
	if err := cmd.Run(); err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	cmd = execCommandContext(ctx, "pacman", "-Qu", "--dbpath", dbPath)
	out.Reset()
	cmd.Stdout = &out
	cmd.Stderr = &out
	err = cmd.Run()
	// pacman -Qu exits 1 when nothing is outdated.
	nothingOutdated := cmd.ProcessState != nil && cmd.ProcessState.ExitCode() == 1 && strings.TrimSpace(out.String()) == ""
	if err != nil && !nothingOutdated {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}
	return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
}

func (m *PacmanManager) ApplyUpdates(ctx context.Context) (UpdateResult, error) {
	// -Syu, not -Su: a partial upgrade against stale databases is unsupported on Arch.
	cmd := execCommandContext(ctx, "pacman", "-Syu", "--noconfirm")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *PacmanManager) RebootRequired() bool {
	return runningKernelReplaced()
}

func (m *PacmanManager) PreFlightCheck(ctx context.Context) error {
	if err := checkCacheAndBoot("/var/cache/pacman/pkg", 1024*1024*1024); err != nil {
		return err
	}

	if _, err := statFunc("/var/lib/pacman/db.lck"); err == nil {
		return fmt.Errorf("pacman is currently locked")
	}
	return nil
}
