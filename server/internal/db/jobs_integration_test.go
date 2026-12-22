//go:build integration

package db

import (
	"database/sql"
	"errors"
	"strings"
	"testing"
	"time"
)

// The TestMigrations prefix keeps this in the CI integration run.
func TestMigrationsPatchJobs(t *testing.T) {
	conn, m := migrationDatabase(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = conn
	t.Cleanup(func() { DB = previous })

	const node = "0b5e2c1a-7d4f-4e2b-9c3a-1f2e3d4c5b6a"
	if err := EnrollNode(node, "jobs-nonce", time.Now().Add(10*time.Minute), "tok", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateHeartbeat(node, "host-a", "linux", "Debian GNU/Linux 12 (bookworm)", "6.1.0", "boot-1", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	nodes, err := ListNodes()
	if err != nil || len(nodes) != 1 || nodes[0].BootID != "boot-1" || nodes[0].PendingUpdates != -1 || !nodes[0].AutoReboot {
		t.Fatalf("ListNodes: %+v %v", nodes, err)
	}

	// check -> ok with a pending count
	id, err := CreateJob(node, "check_updates", "manual", "boot-1")
	if err != nil {
		t.Fatal(err)
	}
	if open, _ := OpenJob(node); open != id {
		t.Fatalf("OpenJob = %q want %q", open, id)
	}
	if err := RecordResult(node, id, "check_updates", true, "", "Inst foo", false, 3, -1, 0, []byte(`[{"name":"foo","to":"2","security":true}]`)); err != nil {
		t.Fatal(err)
	}
	if j, _ := GetJob(id); j.State != "ok" || j.FinishedAt == nil || j.Output != "Inst foo" {
		t.Fatalf("check job: %+v", j)
	}
	if n, _ := GetNode(node); n.PendingUpdates != 3 || n.LastCheckAt == nil || n.LastPatchAt != nil || !strings.Contains(string(n.PendingPackages), `"name": "foo"`) {
		t.Fatalf("after check: %+v %s", n, n.PendingPackages)
	}
	// A rejected report marks the list unknown; an absent one keeps it.
	cid, _ := CreateJob(node, "check_updates", "manual", "boot-1")
	if err := RecordResult(node, cid, "check_updates", true, "", "", false, 3, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); string(n.PendingPackages) == "null" {
		t.Fatal("an absent report dropped the list")
	}
	cid, _ = CreateJob(node, "check_updates", "manual", "boot-1")
	if err := RecordResult(node, cid, "check_updates", true, "", "", false, 3, -1, 0, []byte("null")); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); string(n.PendingPackages) != "null" {
		t.Fatalf("a rejected report kept the old list: %s", n.PendingPackages)
	}
	if err := RecordResult("other-node", id, "check_updates", false, "x", "", false, 0, -1, 0, nil); err == nil {
		t.Fatal("a node recorded a result for another node's job")
	}

	// patch -> ok, reboot needed
	id, _ = CreateJob(node, "apply_updates", "schedule", "boot-1")
	if err := RecordResult(node, id, "apply_updates", true, "", "done", true, 0, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); n.PendingUpdates != 0 || !n.RebootRequired || n.LastPatchAt == nil || string(n.PendingPackages) != "[]" {
		t.Fatalf("after patch: %+v %s", n, n.PendingPackages)
	}
	// A failed job must not clear reboot_required.
	fid, _ := CreateJob(node, "check_updates", "manual", "boot-1")
	if err := RecordResult(node, fid, "check_updates", false, "boom", "", false, -1, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); !n.RebootRequired {
		t.Fatal("failed job overwrote reboot_required")
	}

	// reboot -> rebooting -> ok once the boot ID changes
	id, _ = CreateJob(node, "reboot", "schedule", "boot-1")
	if err := RecordResult(node, id, "reboot", true, "", "rebooting", true, -1, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	if j, _ := GetJob(id); j.State != "rebooting" || j.FinishedAt != nil {
		t.Fatalf("reboot job before return: %+v", j)
	}
	if done, err := UpdateHeartbeat(node, "host-a", "linux", "Debian", "6.1.0", "boot-1", "v1", true, nil, nil); err != nil || len(done) != 0 {
		t.Fatalf("same boot ID confirmed a reboot: %v %v", done, err)
	}
	if j, _ := GetJob(id); j.State != "rebooting" {
		t.Fatal("same boot ID confirmed a reboot")
	}
	if done, err := UpdateHeartbeat(node, "host-a", "linux", "Debian", "6.1.0", "boot-2", "v1", false, nil, nil); err != nil || len(done) != 1 || done[0] != id {
		t.Fatalf("confirmed: %v %v", done, err)
	}
	if j, _ := GetJob(id); j.State != "ok" || j.FinishedAt == nil {
		t.Fatalf("reboot job after return: %+v", j)
	}

	// failure, expiry and listing
	id, _ = CreateJob(node, "apply_updates", "manual", "boot-2")
	_ = FailJob(id, "could not send")
	if j, _ := GetJob(id); j.State != "failed" || j.Error != "could not send" {
		t.Fatalf("FailJob: %+v", j)
	}
	// A late reboot result does not reopen a finished job.
	late, _ := CreateJob(node, "reboot", "manual", "boot-2")
	_ = FailJob(late, "deleted")
	if err := RecordResult(node, late, "reboot", true, "", "rebooting", false, -1, -1, 0, nil); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("late reboot result: %v", err)
	}
	if j, _ := GetJob(late); j.State != "failed" {
		t.Fatalf("late reboot result reopened the job: %+v", j)
	}
	stale, _ := CreateJob(node, "reboot", "manual", "boot-2")
	if open, err := ListOpenJobs(); err != nil || len(open) != 1 || open[node].ID != stale || open[node].Action != "reboot" {
		t.Fatalf("open jobs: %+v %v", open, err)
	}
	if _, err := conn.Exec(`UPDATE jobs SET created_at = now() - interval '1 hour' WHERE id = $1`, stale); err != nil {
		t.Fatal(err)
	}
	if expired, err := ExpireJobs(); err != nil || len(expired) != 1 || expired[0].ID != stale || expired[0].Hostname != "host-a" {
		t.Fatalf("ExpireJobs: %+v %v", expired, err)
	}
	if j, _ := GetJob(stale); j.State != "failed" {
		t.Fatalf("stale reboot not expired: %+v", j)
	}
	if jobs, err := ListJobs(node, 10); err != nil || len(jobs) != 9 || jobs[8].ID != stale {
		t.Fatalf("ListJobs: %d %v", len(jobs), err)
	}
	if jobs, err := ListJobs("", 2); err != nil || len(jobs) != 2 {
		t.Fatalf("ListJobs all: %d %v", len(jobs), err)
	}
	// A container update may run for 3 hours; other jobs expire after 2.
	long, _ := CreateJob(node, "update_containers", "manual", "boot-2")
	if _, err := conn.Exec(`UPDATE jobs SET created_at = now() - interval '150 minutes' WHERE id = $1`, long); err != nil {
		t.Fatal(err)
	}
	if expired, _ := ExpireJobs(); len(expired) != 0 {
		t.Fatalf("running container update expired: %+v", expired)
	}
	// One open job per node, also when two requests race.
	if _, err := CreateJob(node, "check_updates", "manual", "boot-2"); !errors.Is(err, ErrNodeBusy) {
		t.Fatalf("second open job: %v", err)
	}
	_ = FailJob(long, "test")

	// policy: only the given fields change, and all or nothing
	no, yes, slot, name := false, true, 999, "Mail server"
	if err := PatchNode(node, NodePatch{AutoReboot: &no, Excluded: &yes, Slot: &slot, DisplayName: &name}); err != nil {
		t.Fatal(err)
	}
	if err := PatchNode(node, NodePatch{Excluded: &no}); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); n.AutoReboot || n.Excluded || n.Slot != 999 || n.Name() != "Mail server" {
		t.Fatalf("policy: %+v", n)
	}
	unknown, empty := 4711, ""
	if err := PatchNode(node, NodePatch{Excluded: &yes, DisplayName: &empty, ScheduleID: &unknown}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown schedule: %v", err)
	}
	if n, _ := GetNode(node); n.Excluded || n.DisplayName != "Mail server" {
		t.Fatalf("a rejected change was applied in part: %+v", n)
	}
	if err := PatchNode(node, NodePatch{DisplayName: &empty}); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); n.Name() != "host-a" {
		t.Fatalf("name not reset: %+v", n)
	}
	if err := PatchNode("missing", NodePatch{Slot: &slot}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("policy for unknown node: %v", err)
	}
	s, err := GetSchedule(DefaultSchedule)
	if err != nil || s.WindowStart != "03:00" || s.WindowEnd != "05:30" || s.Timezone != "Europe/Vienna" || !s.Enabled || s.LastRunDate != nil {
		t.Fatalf("default schedule: %+v %v", s, err)
	}
	if n, saved, err := GetNotifications(); err != nil || saved || n.Enabled {
		t.Fatalf("notifications must be off until saved: %+v %v %v", n, saved, err)
	}
	if err := SaveNotifications(Notifications{Enabled: true, SlackURL: "https://hooks.example.test/x"}); err != nil {
		t.Fatal(err)
	}
	if n, saved, err := GetNotifications(); err != nil || !saved || !n.Enabled || n.SlackURL != "https://hooks.example.test/x" {
		t.Fatalf("saved notifications: %+v %v %v", n, saved, err)
	}
}

func TestMigrationsHostMetricsAndWindowControls(t *testing.T) {
	conn, m := migrationDatabase(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = conn
	t.Cleanup(func() { DB = previous })

	const node = "5c1d9e2f-3a4b-4c5d-8e6f-7a8b9c0d1e2f"
	if err := EnrollNode(node, "metrics-nonce", time.Now().Add(10*time.Minute), "tok", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateHeartbeat(node, "host-m", "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); string(n.Metrics) != "null" || n.DisplayName != "" {
		t.Fatalf("defaults: %q %q", n.Metrics, n.DisplayName)
	}
	if _, err := UpdateHeartbeat(node, "host-m", "linux", "Debian", "6.1", "boot", "v1", false, []byte(`{"load1":1.5}`), nil); err != nil {
		t.Fatal(err)
	}
	// Without metrics (older agents) the stored ones stay.
	if _, err := UpdateHeartbeat(node, "host-m", "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); !strings.Contains(string(n.Metrics), `"load1": 1.5`) {
		t.Fatalf("node: %q", n.Metrics)
	}
	// Changed metrics replace the stored ones.
	if _, err := UpdateHeartbeat(node, "host-m", "linux", "Debian", "6.1", "boot", "v1", false, []byte(`{"load1": 2}`), nil); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode(node); !strings.Contains(string(n.Metrics), `"load1": 2`) {
		t.Fatalf("changed metrics not stored: %q", n.Metrics)
	}

	id, err := CreateJob(node, "apply_updates", "manual", "boot")
	if err != nil {
		t.Fatal(err)
	}
	// Old agents replace the output, current ones append to it.
	_ = UpdateJobProgress(node, id, "whole tail", false)
	_ = UpdateJobProgress(node, id, "Unpacking ", false)
	if err := UpdateJobProgress(node, id, "libc6...", true); err != nil {
		t.Fatal(err)
	}
	if j, _ := GetJob(id); j.Output != "Unpacking libc6..." {
		t.Fatalf("progress: %q", j.Output)
	}
	if err := RecordResult(node, id, "apply_updates", true, "", "done", false, 0, -1, 0, nil); err != nil {
		t.Fatal(err)
	}
	_ = UpdateJobProgress(node, id, "late", true)
	if j, _ := GetJob(id); j.Output != "done" {
		t.Fatalf("progress overwrote a finished job: %q", j.Output)
	}

	if err := SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if paused, err := IsPaused(); err != nil || !paused {
		t.Fatalf("paused: %v %v", paused, err)
	}
}
