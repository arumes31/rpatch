//go:build dockerlive

package containers

import (
	"context"
	"net/http"
	"os"
	"testing"
	"time"
)

// Available reports whether a Docker daemon answers on SocketPath().
func Available() bool {
	if _, err := os.Stat(SocketPath()); err != nil {
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	return newSocketClient().do(ctx, http.MethodGet, "/_ping", nil, nil) == nil
}

// TestLive runs against the real daemon on SocketPath(); only containers labelled
// com.centurylinklabs.watchtower.enable=true are touched.
func TestLive(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	if !Available() {
		t.Skip("no docker daemon")
	}
	check, err := Run(ctx, Options{LabelEnable: true, CheckOnly: true})
	t.Logf("check: %v\n%s", err, check)
	rep, err := Run(ctx, Options{LabelEnable: true, Keep: 0, StopTimeout: 10 * time.Second})
	t.Logf("update: %v\n%s", err, rep)
	if err != nil || rep.Updated != 1 || rep.Failed != 0 {
		t.Fatal("live update failed")
	}
}
