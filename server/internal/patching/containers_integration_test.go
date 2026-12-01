//go:build integration

package patching

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/models"
)

// containerFleet answers host and container jobs like an agent would.
func containerFleet(t *testing.T, online ...string) *fakeFleet {
	f := &fakeFleet{online: map[string]bool{}}
	for _, id := range online {
		f.online[id] = true
	}
	f.respond = func(node string, cmd models.CommandPayload) {
		switch cmd.Action {
		case "update_containers":
			if !strings.Contains(strings.Join(cmd.Packages, ","), "stop_timeout=300") {
				t.Errorf("container options missing: %v", cmd.Packages)
			}
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: -1, ContainersPending: 0, ContainersUpdated: 2,
				Output: "Containers: 5 scanned, 2 with updates, 2 updated, 0 failed"})
		case "check_containers":
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: -1, ContainersPending: 3,
				Output: "Containers: 5 scanned, 3 with updates, 0 updated, 0 failed"})
		default:
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
		}
	}
	installFake(t, f)
	return f
}

func withDocker(t *testing.T, id string) {
	t.Helper()
	if err := db.SaveMetrics(id, []byte(`{"docker":{"containers":5,"running":5}}`)); err != nil {
		t.Fatal(err)
	}
}

func TestContainersFollowTheHostPatch(t *testing.T) {
	testDB(t)
	enroll(t, "d1", "docker-1", "boot", 10) // default: update after the host patch
	enroll(t, "d2", "docker-2", "boot", 20) // check only
	enroll(t, "d3", "docker-3", "boot", 30) // off
	enroll(t, "p1", "plain", "boot", 40)    // no Docker
	for _, id := range []string{"d1", "d2", "d3"} {
		withDocker(t, id)
	}
	if err := db.SetContainerPolicy("d2", "check", nil); err != nil {
		t.Fatal(err)
	}
	if err := db.SetContainerPolicy("d3", "off", nil); err != nil {
		t.Fatal(err)
	}
	f := containerFleet(t, "d1", "d2", "d3", "p1")

	if !Default.run(context.Background(), true, 0, "") {
		t.Fatal("window did not complete")
	}
	want := "d1:apply_updates,d1:update_containers,d2:apply_updates,d2:check_containers,d3:apply_updates,p1:apply_updates"
	if got := strings.Join(f.sent, ","); got != want {
		t.Fatalf("commands:\n got %s\nwant %s", got, want)
	}
	msg := lastNote(f, "window_summary")
	if !strings.Contains(msg, "4 ok") || !strings.Contains(msg, "Containers: 2 updated on docker-1 (2)") {
		t.Fatalf("summary: %q", msg)
	}
	n, _ := db.GetNode("d2")
	if n.ContainersPending != 3 || n.ContainersCheckedAt == nil || n.ContainersUpdatedAt != nil || n.PendingUpdates != 0 {
		t.Fatalf("check result: %+v", n)
	}
	if n, _ = db.GetNode("d1"); n.ContainersPending != 0 || n.ContainersUpdatedAt == nil {
		t.Fatalf("update result: %+v", n)
	}
	// A container job never touches the package state.
	if n.LastPatchAt == nil || n.RebootRequired {
		t.Fatalf("package state changed by container job: %+v", n)
	}
	if _, err := Dispatch("p1", "update_containers", "manual"); err != ErrNoDocker {
		t.Fatalf("container job to a host without Docker: %v", err)
	}
}

func TestContainerFailureDoesNotStopTheWindow(t *testing.T) {
	testDB(t)
	enroll(t, "d1", "docker-1", "boot", 10)
	enroll(t, "d2", "docker-2", "boot", 20)
	enroll(t, "d3", "docker-3", "boot", 30)
	for _, id := range []string{"d1", "d2", "d3"} {
		withDocker(t, id)
	}
	f := &fakeFleet{online: map[string]bool{"d1": true, "d2": true, "d3": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		if cmd.Action == "update_containers" {
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Error: "1 container step(s) failed", Pending: -1, ContainersPending: -1,
				Output: "Containers: 5 scanned, 1 with updates, 0 updated, 1 failed"})
			return
		}
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
	}
	installFake(t, f)
	Default.run(context.Background(), true, 0, "")
	if lastNote(f, "window_paused") != "" {
		t.Fatal("container failures stopped the window")
	}
	msg := lastNote(f, "window_summary")
	if !strings.Contains(msg, "3 ok, 0 rebooted, 0 failed") || strings.Count(msg, "container step(s) failed") != 3 {
		t.Fatalf("summary: %q", msg)
	}
}

func TestContainerScheduleWindow(t *testing.T) {
	testDB(t)
	enroll(t, "d1", "docker-1", "boot", 10)
	enroll(t, "d2", "docker-2", "boot", 20)
	withDocker(t, "d1")
	withDocker(t, "d2")
	id, err := db.CreateSchedule(db.Schedule{Name: "Containers nightly", Kind: db.KindContainers, WindowStart: "00:00", WindowEnd: "23:59", Timezone: "UTC", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := db.SetContainerPolicy("d2", "schedule", &id); err != nil {
		t.Fatal(err)
	}
	if err := db.SetNodeSchedule("d1", id); err == nil {
		t.Fatal("a container schedule was accepted as host schedule")
	}
	f := containerFleet(t, "d1", "d2")
	// A fixed midday: the real clock would end the window near midnight.
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	oldNow, oldStart := now, startedAt
	t.Cleanup(func() { now, startedAt = oldNow, oldStart })
	now = func() time.Time { return noon }
	startedAt = noon.Add(-time.Hour)
	if !Default.run(context.Background(), false, id, noon.Format("2006-01-02")) {
		t.Fatal("container window did not complete")
	}
	if got := strings.Join(f.sent, ","); got != "d2:update_containers" {
		t.Fatalf("commands: %s; summary %q missed %q", got, lastNote(f, "window_summary"), lastNote(f, "window_missed"))
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, `Container window "Containers nightly" done: 1 host(s). Containers: 2 updated on docker-2 (2).`) {
		t.Fatalf("summary: %q", msg)
	}
	// The host window leaves d2's containers to their own schedule.
	f.mu.Lock()
	f.sent = nil
	f.mu.Unlock()
	Default.run(context.Background(), true, 0, "")
	if got := strings.Join(f.sent, ","); got != "d1:apply_updates,d1:update_containers,d2:apply_updates" {
		t.Fatalf("host window commands: %s", got)
	}
	if err := db.DeleteSchedule(id); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.GetNode("d2"); n.ContainerMode != "after_host" || n.ContainerScheduleID != nil {
		t.Fatalf("deleting the container schedule left %+v", n)
	}
}
