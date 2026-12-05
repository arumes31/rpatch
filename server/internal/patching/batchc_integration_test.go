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

func noonUTC(t *testing.T) time.Time {
	t.Helper()
	noon := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	old := now
	t.Cleanup(func() { now = old })
	now = func() time.Time { return noon }
	startedAt = noon.Add(-time.Hour) // restored by installFake
	return noon
}

func countNotes(f *fakeFleet, event string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, p := range f.notes {
		if p.Event == event {
			n++
		}
	}
	return n
}

func TestRingWaitsForItsPredecessor(t *testing.T) {
	testDB(t)
	enroll(t, "n2", "second", "boot", 1)
	f := &fakeFleet{online: map[string]bool{"n2": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
	}
	installFake(t, f)
	today := noonUTC(t).Format("2006-01-02")
	if err := allDay(); err != nil {
		t.Fatal(err)
	}
	first, _ := db.GetSchedule(db.DefaultSchedule)
	first.Enabled = false // the predecessor does not run today
	if err := db.SaveSchedule(first); err != nil {
		t.Fatal(err)
	}
	pred := db.DefaultSchedule
	ring, err := db.CreateSchedule(db.Schedule{Name: "Ring 2", WindowStart: "00:00", WindowEnd: "23:59", Timezone: "UTC", Enabled: true, AfterScheduleID: &pred})
	if err != nil {
		t.Fatal(err)
	}
	if err := moveTo("n2", ring); err != nil {
		t.Fatal(err)
	}

	Default.runDue(context.Background())
	Default.runDue(context.Background())
	if len(f.sent) != 0 || countNotes(f, "window_blocked") != 1 || !strings.Contains(lastNote(f, "window_blocked"), `"Default" has not completed`) {
		t.Fatalf("sent %v, notes %+v", f.sent, f.notes)
	}

	// A failed predecessor still blocks; a successful one lets the ring run.
	if err := db.MarkScheduleDone(pred, today, 1); err != nil {
		t.Fatal(err)
	}
	Default.runDue(context.Background())
	if len(f.sent) != 0 {
		t.Fatalf("ran after a failed predecessor: %v", f.sent)
	}
	if err := db.MarkScheduleDone(pred, today, 0); err != nil {
		t.Fatal(err)
	}
	Default.runDue(context.Background())
	if strings.Join(f.sent, ",") != "n2:apply_updates" {
		t.Fatalf("sent %v", f.sent)
	}
	if s, _ := db.GetSchedule(ring); s.LastRunDate == nil || *s.LastRunDate != today || s.LastRunFailed != 0 {
		t.Fatalf("ring not marked done: %+v", s)
	}

	// run checks the link as stored now, not as runDue collected it.
	failing, _ := db.CreateSchedule(db.Schedule{Name: "Failing", WindowStart: "01:00", WindowEnd: "02:00", Timezone: "UTC"})
	if err := db.MarkScheduleDone(failing, today, 2); err != nil {
		t.Fatal(err)
	}
	s, _ := db.GetSchedule(ring)
	s.AfterScheduleID = &failing
	if err := db.SaveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if Default.run(context.Background(), false, ring, today) || len(f.sent) != 1 {
		t.Fatalf("ran after its new predecessor failed: %v", f.sent)
	}
	if !Default.run(context.Background(), true, ring, "") {
		t.Fatal("a manual window must ignore the ring")
	}

	// A deleted predecessor clears the link.
	other, _ := db.CreateSchedule(db.Schedule{Name: "Other", WindowStart: "01:00", WindowEnd: "02:00", Timezone: "UTC"})
	s, _ = db.GetSchedule(ring)
	s.AfterScheduleID = &other
	if err := db.SaveSchedule(s); err != nil {
		t.Fatal(err)
	}
	if err := db.DeleteSchedule(other); err != nil {
		t.Fatal(err)
	}
	if s, _ := db.GetSchedule(ring); s.AfterScheduleID != nil {
		t.Fatalf("link kept: %+v", s)
	}
}

func TestDailyCheckRunsOncePerDay(t *testing.T) {
	testDB(t)
	enroll(t, "c1", "one", "boot", 1)
	enroll(t, "c2", "two", "boot", 2) // offline
	f := &fakeFleet{online: map[string]bool{"c1": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
	}
	installFake(t, f)
	noonUTC(t)
	sch, _ := db.GetSchedule(db.DefaultSchedule)
	sch.WindowStart, sch.WindowEnd, sch.Timezone = "22:00", "23:00", "UTC"
	if err := db.SaveSchedule(sch); err != nil {
		t.Fatal(err)
	}
	if err := db.SaveDailyCheck(db.DailyCheck{Enabled: true, Time: "11:00"}); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{}
	for range 2 {
		s.dailyCheck(context.Background())
		for s.checking.Load() {
			time.Sleep(10 * time.Millisecond)
		}
	}
	if strings.Join(f.sent, ",") != "c1:check_updates" {
		t.Fatalf("sent %v", f.sent)
	}
	if d, err := db.GetDailyCheck(); err != nil || !d.Enabled || d.Time != "11:00" {
		t.Fatalf("setting %+v %v", d, err)
	}
}

func TestConditionsNotifyOnceAndResolve(t *testing.T) {
	testDB(t)
	enroll(t, "o1", "old-host", "boot", 1)
	if _, err := db.DB.Exec(`UPDATE nodes SET last_heartbeat = CURRENT_TIMESTAMP - INTERVAL '30 hours' WHERE mac_address = 'o1';
		UPDATE node_enrollments SET expires_at = CURRENT_TIMESTAMP + INTERVAL '90 days'`); err != nil {
		t.Fatal(err)
	}
	f := &fakeFleet{online: map[string]bool{}}
	installFake(t, f)

	// Off: tracked, not sent, not marked.
	checkConditions()
	if countNotes(f, "host_offline") != 0 {
		t.Fatal("sent while notifications are off")
	}
	if c, _ := db.ListConditions(); len(c) != 1 || c[0].NotifiedAt != nil {
		t.Fatalf("conditions %+v", c)
	}
	if err := db.SaveNotifications(db.Notifications{Enabled: true}); err != nil {
		t.Fatal(err)
	}
	checkConditions()
	checkConditions()
	if countNotes(f, "host_offline") != 1 || !strings.Contains(lastNote(f, "host_offline"), "old-host: offline for more than 24 hours") {
		t.Fatalf("notes %+v", f.notes)
	}
	f.mu.Lock()
	f.online["o1"] = true
	f.mu.Unlock()
	checkConditions()
	if countNotes(f, "host_offline") != 2 || !strings.HasPrefix(lastNote(f, "host_offline"), "Resolved: old-host") {
		t.Fatalf("notes %+v", f.notes)
	}
	if c, _ := db.ListConditions(); len(c) != 0 {
		t.Fatalf("conditions left %+v", c)
	}

	// A heartbeat without disk data is no recovery.
	for _, m := range []string{`{"disks":[{"path":"/","free":1,"total":100}]}`, `{"uptime_sec":5}`} {
		if _, err := db.DB.Exec(`UPDATE nodes SET metrics = $1::jsonb WHERE mac_address = 'o1'`, m); err != nil {
			t.Fatal(err)
		}
		checkConditions()
	}
	if countNotes(f, "disk_full") != 1 || strings.HasPrefix(lastNote(f, "disk_full"), "Resolved") {
		t.Fatalf("disk notes %+v", f.notes)
	}
	if c, _ := db.ListConditions(); len(c) != 1 {
		t.Fatalf("disk condition dropped: %+v", c)
	}
}
