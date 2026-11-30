package main

import (
	"context"
	"errors"
	"testing"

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
	if !r.Success || r.ContainersUpdated != 2 || r.ContainersPending != 0 || r.Pending != -1 || got.CheckOnly || got.Cleanup || got.StopTimeout.Seconds() != 60 {
		t.Fatalf("update: %+v opts %+v", r, got)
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
