//go:build integration

package db

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// The TestMigrations prefix keeps this in the CI integration run.
func TestMigrationsSchedules(t *testing.T) {
	conn, m := migrationDatabase(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = conn
	t.Cleanup(func() { DB = previous })

	nodes := []string{"node-a", "node-b", "node-c"}
	for i, n := range nodes {
		if err := EnrollNode(n, "nonce-"+n, time.Now().Add(10*time.Minute), "tok-"+n, time.Now().Add(time.Hour)); err != nil {
			t.Fatal(err)
		}
		if _, err := UpdateHeartbeat(n, "host-"+string(rune('a'+i)), "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
			t.Fatal(err)
		}
	}
	if got, _ := ListNodes(); len(got) != 3 || got[0].ScheduleID != DefaultSchedule {
		t.Fatalf("new nodes not on the default schedule: %+v", got)
	}

	id, err := CreateSchedule(Schedule{Name: "Evening", WindowStart: "20:00", WindowEnd: "21:00", Timezone: "UTC", Enabled: true, BlackoutDates: []string{}})
	if err != nil || id == DefaultSchedule {
		t.Fatalf("CreateSchedule = %d, %v", id, err)
	}
	if _, err := CreateSchedule(Schedule{Name: "Evening", WindowStart: "20:00", WindowEnd: "21:00", Timezone: "UTC"}); !errors.Is(err, ErrDuplicateName) {
		t.Fatalf("duplicate name: %v", err)
	}
	if err := SetScheduleOrder(id, []string{}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("empty order: %v", err)
	}
	if err := SetScheduleOrder(id, []string{"node-c", "node-a"}); err != nil {
		t.Fatal(err)
	}
	if err := SetScheduleOrder(id, []string{"node-b", "missing"}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown node: %v", err)
	}
	if n, _ := GetNode("node-b"); n.ScheduleID != DefaultSchedule {
		t.Fatal("failed order change was not rolled back")
	}
	got, _ := ListNodes()
	if got[0].ID != "node-c" || got[0].Slot != 10 || got[0].ScheduleID != id || got[1].ID != "node-a" || got[1].Slot != 20 {
		t.Fatalf("order: %+v", got)
	}
	unknown := 999
	if err := PatchNode("node-b", NodePatch{ScheduleID: &unknown}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown schedule: %v", err)
	}
	if err := MarkScheduleDone(id, "2026-12-01", 0); err != nil {
		t.Fatal(err)
	}
	if s, _ := GetSchedule(id); s.LastRunDate == nil || *s.LastRunDate != "2026-12-01" {
		t.Fatalf("schedule: %+v", s)
	}
	if s, _ := GetSchedule(DefaultSchedule); s.LastRunDate != nil {
		t.Fatal("marking one schedule done touched the default schedule")
	}
	if err := DeleteSchedule(DefaultSchedule); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("default schedule deleted: %v", err)
	}
	if err := DeleteSchedule(id); err != nil {
		t.Fatal(err)
	}
	if n, _ := GetNode("node-c"); n.ScheduleID != DefaultSchedule {
		t.Fatalf("node of a deleted schedule: %+v", n)
	}
	if list, _ := ListSchedules(); len(list) != 1 || list[0].Name != "Default" {
		t.Fatalf("schedules: %+v", list)
	}
}

func TestMigrationsContainerPolicyAndSettings(t *testing.T) {
	conn, m := migrationDatabase(t)
	if err := m.Up(); err != nil {
		t.Fatal(err)
	}
	previous := DB
	DB = conn
	t.Cleanup(func() { DB = previous })

	if err := EnrollNode("node-a", "nonce-a", time.Now().Add(10*time.Minute), "tok-a", time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := UpdateHeartbeat("node-a", "host-a", "linux", "Debian", "6.1", "boot", "v1", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	n, _ := GetNode("node-a")
	if n.HasDocker() || n.ContainerMode != "after_host" || n.ContainersPending != -1 {
		t.Fatalf("defaults: %+v", n)
	}
	if _, err := UpdateHeartbeat("node-a", "host-a", "linux", "Debian", "6.1", "boot", "v1", false, []byte(`{"docker":{"containers":2,"running":1}}`), nil); err != nil {
		t.Fatal(err)
	}
	if n, _ = GetNode("node-a"); !n.HasDocker() {
		t.Fatal("docker metrics not detected")
	}

	cs, err := CreateSchedule(Schedule{Name: "C", Kind: KindContainers, WindowStart: "04:00", WindowEnd: "05:00", Timezone: "UTC", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	host, modeSchedule, modeCheck, modeOff := DefaultSchedule, "schedule", "check", "off"
	if err := PatchNode("node-a", NodePatch{ContainerMode: &modeSchedule, ContainerScheduleID: &host}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("host schedule as container schedule: %v", err)
	}
	if err := PatchNode("node-a", NodePatch{ContainerMode: &modeSchedule, ContainerScheduleID: &cs}); err != nil {
		t.Fatal(err)
	}
	if n, _ = GetNode("node-a"); n.ContainerMode != "schedule" || n.ContainerScheduleID == nil || *n.ContainerScheduleID != cs {
		t.Fatalf("policy: %+v", n)
	}
	if err := PatchNode("node-a", NodePatch{ContainerMode: &modeCheck}); err != nil {
		t.Fatal(err)
	}
	if n, _ = GetNode("node-a"); n.ContainerMode != "check" || n.ContainerScheduleID != nil {
		t.Fatalf("check mode keeps no schedule: %+v", n)
	}
	if err := PatchNode("missing", NodePatch{ContainerMode: &modeOff}); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown node: %v", err)
	}

	c, err := GetContainerSettings()
	if err != nil || c.KeepImages != 1 || !c.IncludeStopped || c.ReviveStopped || c.LabelEnable || c.StopTimeout != 300 {
		t.Fatalf("container defaults: %+v %v", c, err)
	}
	c.LabelEnable, c.StopTimeout = true, 60
	if err := SaveContainerSettings(c); err != nil {
		t.Fatal(err)
	}
	if c, _ = GetContainerSettings(); !c.LabelEnable || c.StopTimeout != 60 {
		t.Fatalf("saved: %+v", c)
	}
	if p, err := IsPaused(); err != nil || p {
		t.Fatalf("paused default: %v %v", p, err)
	}
	if err := SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if p, _ := IsPaused(); !p {
		t.Fatal("pause not stored")
	}

	// Container results update container counts only.
	id, err := CreateJob("node-a", "update_containers", "manual", "boot")
	if err != nil {
		t.Fatal(err)
	}
	if err := RecordResult("node-a", id, "update_containers", true, "", "Containers: 2 scanned, 1 with updates, 1 updated, 0 failed", false, -1, 0, 1, nil); err != nil {
		t.Fatal(err)
	}
	if n, _ = GetNode("node-a"); n.ContainersPending != 0 || n.ContainersUpdatedAt == nil || n.PendingUpdates != -1 {
		t.Fatalf("after container update: %+v", n)
	}
	if d, err := LongestPatch("node-a"); err != nil || d != 0 {
		t.Fatalf("longest patch without patches: %v %v", d, err)
	}
	if n, err := PurgeJobs(180); err != nil || n != 0 {
		t.Fatalf("purge: %d %v", n, err)
	}
}
