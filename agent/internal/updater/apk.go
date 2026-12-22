package updater

import (
	"bytes"
	"context"
)

// ApkManager implements the PackageManager interface for apk (Alpine).
type ApkManager struct{}

func (m *ApkManager) CheckUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "apk", "update")

	var out bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &out

	err := cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}

	cmd = execCommandContext(ctx, "apk", "version", "-l", "<")
	out.Reset()
	cmd.Stdout = &out
	cmd.Stderr = &out

	err = cmd.Run()
	if err != nil {
		return UpdateResult{Success: false, Output: out.String(), Error: err}, err
	}
	return UpdateResult{Success: true, Output: out.String(), Error: nil}, nil
}

func (m *ApkManager) ApplyUpdates(ctx context.Context) (UpdateResult, error) {
	cmd := execCommandContext(ctx, "apk", "upgrade", "-U")

	var out bytes.Buffer
	w := outputTo(ctx, &out)
	cmd.Stdout = w
	cmd.Stderr = w

	err := cmd.Run()
	return UpdateResult{Success: err == nil, Output: out.String(), Error: err}, err
}

func (m *ApkManager) RebootRequired() bool {
	return runningKernelReplaced()
}

func (m *ApkManager) PreFlightCheck(ctx context.Context) error {
	// Check disk space (require 500MB for Alpine)
	// No lock-file check: apk flocks /lib/apk/db/lock and leaves the file in place, so apk enforces its own lock.
	return checkDiskSpaceFunc("/", 500*1024*1024)
}
