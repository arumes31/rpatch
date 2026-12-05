//go:build integration

package patching

import (
	"context"
	"errors"
	"strings"
	"sync"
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
	if _, err := db.DB.Exec(`UPDATE nodes SET metrics = '{"docker":{"containers":5,"running":5}}' WHERE mac_address = $1`, id); err != nil {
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
	check, off := "check", "off"
	if err := db.PatchNode("d2", db.NodePatch{ContainerMode: &check}); err != nil {
		t.Fatal(err)
	}
	if err := db.PatchNode("d3", db.NodePatch{ContainerMode: &off}); err != nil {
		t.Fatal(err)
	}
	f := containerFleet(t, "d1", "d2", "d3", "p1")

	if !Default.run(context.Background(), true, 0, "") {
		t.Fatal("window did not complete")
	}
	want := "d1:apply_updates,d1:update_containers,d2:apply_updates,d2:check_containers,d3:apply_updates,p1:apply_updates"
	if got := sentInOrder(f); got != want {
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
	mode := "schedule"
	if err := db.PatchNode("d2", db.NodePatch{ContainerMode: &mode, ContainerScheduleID: &id}); err != nil {
		t.Fatal(err)
	}
	if err := db.PatchNode("d1", db.NodePatch{ScheduleID: &id}); err == nil {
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
	if got := sentInOrder(f); got != "d1:apply_updates,d1:update_containers,d2:apply_updates" {
		t.Fatalf("host window commands: %s", got)
	}
	if err := db.DeleteSchedule(id); err != nil {
		t.Fatal(err)
	}
	if n, _ := db.GetNode("d2"); n.ContainerMode != "after_host" || n.ContainerScheduleID != nil {
		t.Fatalf("deleting the container schedule left %+v", n)
	}
}

// sentInOrder lists the commands grouped per host in first-seen host order.
// Container steps run in the background, so commands of different hosts may
// interleave; within a host the order must hold (patch before containers).
func sentInOrder(f *fakeFleet) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var hosts []string
	per := map[string][]string{}
	for _, c := range f.sent {
		h := strings.SplitN(c, ":", 2)[0]
		if _, ok := per[h]; !ok {
			hosts = append(hosts, h)
		}
		per[h] = append(per[h], c)
	}
	var out []string
	for _, h := range hosts {
		out = append(out, per[h]...)
	}
	return strings.Join(out, ",")
}

func TestSlowContainerStepDoesNotBlockOtherHosts(t *testing.T) {
	testDB(t)
	enroll(t, "d1", "docker-1", "boot", 10)
	enroll(t, "d2", "docker-2", "boot", 20)
	withDocker(t, "d1")
	f := &fakeFleet{online: map[string]bool{"d1": true, "d2": true}}
	release := make(chan struct{})
	f.respond = func(node string, cmd models.CommandPayload) {
		if cmd.Action == "update_containers" {
			<-release // a long container step on d1
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: -1, ContainersUpdated: 1, Output: "Containers: 1 scanned"})
			return
		}
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
	}
	installFake(t, f)
	done := make(chan bool, 1)
	go func() { done <- Default.run(context.Background(), true, 0, "") }()
	deadline := time.Now().Add(5 * time.Second)
	for {
		f.mu.Lock()
		got := strings.Join(f.sent, ",")
		f.mu.Unlock()
		if strings.Contains(got, "d2:apply_updates") {
			break
		}
		if time.Now().After(deadline) {
			close(release)
			t.Fatalf("d2 waited for the container step of d1: %s", got)
		}
		time.Sleep(10 * time.Millisecond)
	}
	select {
	case <-done:
		t.Fatal("window ended before the container step finished")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	if !<-done {
		t.Fatal("window did not complete")
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, "Containers: 1 updated on docker-1 (1)") {
		t.Fatalf("summary: %q", msg)
	}
}

// Started work finishes past the window end: a host patched late still gets
// its container step, and a control host reached in time is patched after a
// long container step, while hosts not yet started are skipped.
func TestStartedWorkFinishesAfterTheWindow(t *testing.T) {
	for _, late := range []bool{true, false} {
		testDB(t)
		enroll(t, "d1", "docker-1", "boot", 10)
		enroll(t, "d2", "docker-2", "boot", 20)
		enroll(t, "ctl", "ctl", "boot", 30)
		withDocker(t, "d1")
		oldCtl, oldNow, oldDecided := ControlHost, now, controlDecided
		ControlHost = "ctl"
		base := time.Now()
		var clock sync.Mutex
		offset := time.Duration(0)
		now = func() time.Time { clock.Lock(); defer clock.Unlock(); return base.Add(offset) }
		advance := func(d time.Duration) { clock.Lock(); offset = d; clock.Unlock() }
		decided := make(chan struct{})
		controlDecided = func() { close(decided) }

		f := &fakeFleet{online: map[string]bool{"d1": true, "d2": true, "ctl": true}}
		installFake(t, f)
		// Answers are synchronous so each clock move lands before the
		// scheduler's next decision; the container step ends (3h, past the
		// cutoff at 2h50) only after the control host decision.
		sendCommand = func(node string, cmd models.CommandPayload) error {
			f.mu.Lock()
			f.sent = append(f.sent, node+":"+cmd.Action)
			f.mu.Unlock()
			if cmd.Action == "update_containers" {
				f.wg.Add(1)
				go func() {
					defer f.wg.Done()
					<-decided
					advance(3 * time.Hour)
					_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: -1, ContainersUpdated: 1, Output: "Containers: 1 scanned"})
				}()
				return nil
			}
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
			if late && node == "d1" {
				advance(2*time.Hour + 55*time.Minute) // the manual window ends at 3h
			}
			return nil
		}
		if !Default.run(context.Background(), true, 0, "") {
			t.Fatal("window did not complete")
		}
		f.wg.Wait()
		ControlHost, now, controlDecided = oldCtl, oldNow, oldDecided
		want := "d1:apply_updates,d1:update_containers,d2:apply_updates,ctl:apply_updates"
		if late {
			want = "d1:apply_updates,d1:update_containers"
		}
		if got := sentInOrder(f); got != want {
			t.Fatalf("late=%v commands: got %s want %s", late, got, want)
		}
		if msg := lastNote(f, "window_summary"); !strings.Contains(msg, "Containers: 1 updated on docker-1 (1)") || late != strings.Contains(msg, "docker-2 (window ended)") {
			t.Fatalf("late=%v summary: %q", late, msg)
		}
	}
}

func TestContainerOptionsCarryExclusionsAndOnly(t *testing.T) {
	testDB(t)
	enroll(t, "d1", "docker-1", "boot", 10)
	withDocker(t, "d1")
	if err := db.SetContainerExcluded("d1", "db", true); err != nil {
		t.Fatal(err)
	}
	f := &fakeFleet{online: map[string]bool{"d1": true}}
	sent := make(chan []string, 1)
	f.respond = func(node string, cmd models.CommandPayload) {
		sent <- cmd.Packages
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: -1})
	}
	installFake(t, f)
	// An agent without a container list may ignore only=: refused.
	if _, err := DispatchContainer("d1", "web", "manual"); !errors.Is(err, ErrUnknownContainer) {
		t.Fatalf("agent without a list: %v", err)
	}
	if _, err := db.DB.Exec(`UPDATE nodes SET metrics = '{"docker":{"containers":1,"running":1,"list":[{"name":"web"}]}}' WHERE mac_address = 'd1'`); err != nil {
		t.Fatal(err)
	}
	if _, err := DispatchContainer("d1", "web", "manual"); err != nil {
		t.Fatal(err)
	}
	if s := strings.Join(<-sent, ","); s != "cleanup=true,keep=1,include_stopped=true,revive_stopped=false,label_enable=false,stop_timeout=300,exclude=db,only=web" {
		t.Fatalf("options: %s", s)
	}
	if _, err := DispatchContainer("d1", "a=b", "manual"); err == nil {
		t.Fatal("invalid name dispatched")
	}
}
