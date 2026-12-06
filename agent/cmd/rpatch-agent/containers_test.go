package main

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/arumes31/rpatch/agent/internal/containers"
)

func TestContainerJob(t *testing.T) {
	old := containerRunFunc
	t.Cleanup(func() { containerRunFunc = old })
	var got containers.Options
	containerRunFunc = func(_ context.Context, o containers.Options) (*containers.Report, error) {
		got = o
		return &containers.Report{Scanned: 5, Stale: 2, Updated: 2}, nil
	}
	r := containerJob(context.Background(), CommandPayload{ID: "j1", Action: "update_containers", Packages: []string{"stop_timeout=60", "cleanup=false"}})
	if !r.Success || r.ContainersUpdated != 2 || r.ContainersPending != 0 || r.Pending != -1 || got.CheckOnly || got.Keep != -1 || got.StopTimeout.Seconds() != 60 {
		t.Fatalf("update: %+v opts %+v", r, got)
	}
	if r = containerJob(context.Background(), CommandPayload{ID: "j1b", Action: "update_containers", Packages: []string{"only=web"}}); !r.Success || r.ContainersPending != -1 {
		t.Fatalf("an only= run must leave the host's pending count unknown: %+v", r)
	}
	containerRunFunc = func(_ context.Context, o containers.Options) (*containers.Report, error) {
		got = o
		return &containers.Report{Scanned: 5, Stale: 3, Failed: 1}, nil
	}
	r = containerJob(context.Background(), CommandPayload{ID: "j2", Action: "check_containers"})
	if r.Success || r.Error == "" || !got.CheckOnly || r.ContainersPending != 3 {
		t.Fatalf("check with a failure: %+v", r)
	}
	containerRunFunc = func(context.Context, containers.Options) (*containers.Report, error) {
		return &containers.Report{}, errors.New("no docker")
	}
	if r = containerJob(context.Background(), CommandPayload{ID: "j3", Action: "check_containers"}); r.Success || r.ContainersPending != -1 {
		t.Fatalf("daemon error: %+v", r)
	}
}

// waitProbeDone waits until the background probe stored its result.
func waitProbeDone(t *testing.T) {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		dockerMu.Lock()
		done := !dockerProbing
		dockerMu.Unlock()
		if done {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("probe did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestDockerInfoIsCachedAndProbedInBackground(t *testing.T) {
	oldProbe, oldSocket := dockerProbe, containers.Socket
	t.Cleanup(func() {
		dockerProbe, containers.Socket = oldProbe, oldSocket
		dockerMu.Lock()
		dockerLast, dockerProbed, dockerProbing = nil, time.Time{}, false
		dockerMu.Unlock()
	})
	containers.Socket = t.TempDir() // exists: a daemon is present
	dockerMu.Lock()
	dockerLast, dockerProbed, dockerProbing = nil, time.Time{}, false
	dockerMu.Unlock()
	probed := make(chan struct{}, 2)
	dockerProbe = func() *DockerMetrics { probed <- struct{}{}; return &DockerMetrics{Containers: 3, Running: 2} }
	if m := dockerInfoFunc(); m != nil {
		t.Fatal("first heartbeat must not wait for the probe")
	}
	<-probed
	waitProbeDone(t)
	if m := dockerInfoFunc(); m == nil || m.Containers != 3 {
		t.Fatalf("cached value: %+v", m)
	}
	// A failed probe keeps the last value while the socket exists.
	dockerProbe = func() *DockerMetrics { probed <- struct{}{}; return nil }
	dockerMu.Lock()
	dockerProbed = time.Time{}
	dockerMu.Unlock()
	_ = dockerInfoFunc()
	<-probed
	waitProbeDone(t)
	if m := dockerInfoFunc(); m == nil || m.Containers != 3 {
		t.Fatalf("a slow probe dropped Docker: %+v", m)
	}
}
