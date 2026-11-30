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
		if err := UpdateHeartbeat(n, "host-"+string(rune('a'+i)), "linux", "Debian", "6.1", "boot", "v1", false); err != nil {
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
	if err := SetNodeSchedule("node-b", 999); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("unknown schedule: %v", err)
	}
	if err := MarkScheduleDone(id, "2026-12-01"); err != nil {
		t.Fatal(err)
	}
	if s, _ := GetSchedule(id); s.LastRunDate == nil || *s.LastRunDate != "2026-12-01" {
		t.Fatalf("schedule: %+v", s)
	}
	if s, _ := GetSettings(); s.LastRunDate != nil {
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
