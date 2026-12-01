//go:build dockerlive

package containers

import (
	"context"
	"testing"
	"time"
)

// TestLive runs against the real daemon on Socket; only containers labelled
// com.centurylinklabs.watchtower.enable=true are touched.
func TestLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if !Available() {
		t.Skip("no docker daemon")
	}
	check, err := Run(ctx, Options{LabelEnable: true, CheckOnly: true})
	t.Logf("check: %v\n%s", err, check)
	rep, err := Run(ctx, Options{LabelEnable: true, Cleanup: true, StopTimeout: 10 * time.Second})
	t.Logf("update: %v\n%s", err, rep)
	if err != nil || rep.Updated != 1 || rep.Failed != 0 {
		t.Fatal("live update failed")
	}
}
