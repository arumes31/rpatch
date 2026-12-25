package updater

import (
	"context"
	"os"
	"testing"
)

func TestLinuxManagers(t *testing.T) {
	exists := func(string) (os.FileInfo, error) { return nil, nil }
	missing := func(string) (os.FileInfo, error) { return nil, os.ErrNotExist }
	for _, tt := range []struct {
		name          string
		m             PackageManager
		preFlightStat func(string) (os.FileInfo, error)
	}{
		// apk leaves /lib/apk/db/lock in place on idle hosts; it must not fail the check.
		{"apk", &ApkManager{}, exists},
		{"apt", &AptManager{}, missing},
		{"dnf", &DnfManager{}, missing},
		{"yum", &YumManager{}, missing},
		{"pacman", &PacmanManager{}, missing},
		{"zypper", &ZypperManager{}, missing},
	} {
		t.Run(tt.name, func(t *testing.T) {
			oldExec, oldExecNoCtx, oldStat := execCommandContext, execCommand, statFunc
			t.Cleanup(func() { execCommandContext, execCommand, statFunc = oldExec, oldExecNoCtx, oldStat })
			execCommandContext = getMockCommand
			execCommand = getMockCommandNoCtx
			ctx := context.Background()

			t.Run("CheckUpdates", func(t *testing.T) {
				if _, err := tt.m.CheckUpdates(ctx); err != nil {
					t.Errorf("CheckUpdates failed: %v", err)
				}
			})
			t.Run("ApplyUpdates", func(t *testing.T) {
				if _, err := tt.m.ApplyUpdates(ctx); err != nil {
					t.Errorf("ApplyUpdates failed: %v", err)
				}
			})
			t.Run("RebootRequired", func(t *testing.T) {
				statFunc = exists
				tt.m.RebootRequired()
			})
			t.Run("PreFlightCheck", func(t *testing.T) {
				statFunc = tt.preFlightStat
				if err := tt.m.PreFlightCheck(ctx); err != nil {
					t.Errorf("PreFlightCheck failed: %v", err)
				}
			})
		})
	}
}
