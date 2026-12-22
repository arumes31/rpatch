package patching

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

func TestRingDepthsOrderPredecessorsFirst(t *testing.T) {
	id := func(n int) *int { return &n }
	// 2 -> 3 -> 1 (2 follows 3, 3 follows 1), 4 -> 1, 5 <-> 6 (a cycle).
	d := ringDepths([]db.Schedule{{ID: 1}, {ID: 2, AfterScheduleID: id(3)}, {ID: 3, AfterScheduleID: id(1)}, {ID: 4, AfterScheduleID: id(1)},
		{ID: 5, AfterScheduleID: id(6)}, {ID: 6, AfterScheduleID: id(5)}, {ID: 7, AfterScheduleID: id(99)}})
	if d[1] != 0 || d[3] != 1 || d[4] != 1 || d[2] != 2 || d[7] != 1 || d[5] > 7 {
		t.Fatalf("depths: %v", d)
	}
}

func TestRingReason(t *testing.T) {
	day, other := "2026-12-05", "2026-12-04"
	for _, tc := range []struct {
		pred db.Schedule
		ok   bool
	}{
		{db.Schedule{Name: "A", LastRunDate: &day}, true},
		{db.Schedule{Name: "A", LastRunDate: &day, LastRunFailed: 1}, false},
		{db.Schedule{Name: "A", LastRunDate: &other}, false},
		{db.Schedule{Name: "A"}, false},
	} {
		if got := ringReason(tc.pred, day); (got == "") != tc.ok {
			t.Errorf("%+v: %q", tc.pred, got)
		}
	}
	if ringBlocked(db.Schedule{}, day) != "" {
		t.Error("a schedule without predecessor is never blocked")
	}
}

func TestCheckDue(t *testing.T) {
	sch := db.Schedule{Kind: db.KindHosts, Enabled: true, WindowStart: "22:00", WindowEnd: "02:00", Timezone: "Europe/Vienna"}
	for at, want := range map[string]bool{"2026-12-05 11:59": false, "2026-12-05 12:00": true, "2026-12-05 21:00": true,
		"2026-12-05 23:00": false /* window open */, "2026-12-06 01:00": false /* still open */} {
		date, ok := checkDue(sch, "12:00", vienna(t, at))
		if ok != want || (ok && date != at[:10]) {
			t.Errorf("%s: %s %v", at, date, ok)
		}
	}
	// A check time inside the late part of an overnight window runs once
	// that window closed, for the day the window started.
	for at, want := range map[string]bool{"2026-12-05 23:30": false, "2026-12-06 01:00": false, "2026-12-06 02:30": true} {
		if date, ok := checkDue(sch, "23:00", vienna(t, at)); ok != want || (ok && date != "2026-12-05") {
			t.Errorf("23:00 check at %s: %s %v", at, date, ok)
		}
	}
	off := sch
	off.Enabled = false
	if _, ok := checkDue(off, "12:00", vienna(t, "2026-12-05 13:00")); ok {
		t.Error("disabled schedule checked")
	}
	off = sch
	off.Kind = db.KindContainers
	if _, ok := checkDue(off, "12:00", vienna(t, "2026-12-05 13:00")); ok {
		t.Error("container schedule checked")
	}
}

func TestRunNowQueue(t *testing.T) {
	s := &Scheduler{wake: make(chan struct{}, 1)}
	if queued, err := s.RunNow(1, "one"); err != nil || queued {
		t.Fatalf("first: %v %v", queued, err)
	}
	if _, err := s.RunNow(1, "one"); !errors.Is(err, ErrQueued) {
		t.Fatalf("duplicate: %v", err)
	}
	for id := 2; id <= 5; id++ {
		if queued, err := s.RunNow(id, "x"); err != nil || !queued {
			t.Fatalf("%d: %v %v", id, queued, err)
		}
	}
	if _, err := s.RunNow(6, "x"); !errors.Is(err, ErrQueueFull) {
		t.Fatalf("full: %v", err)
	}
	if !s.CancelQueued(3) || s.CancelQueued(3) || len(s.queue) != 4 || s.queue[2].ScheduleID != 4 {
		t.Fatalf("cancel: %+v", s.queue)
	}
}

func TestEvaluateConditions(t *testing.T) {
	oldVersion := AgentVersion
	t.Cleanup(func() { AgentVersion = oldVersion })
	AgentVersion = "v2"
	at := time.Date(2026, 12, 5, 12, 0, 0, 0, time.UTC)
	skew, small := -400, 30
	soon := at.Add(48 * time.Hour)
	nodes := []db.Node{
		{ID: "a", Hostname: "alpha", LastHeartbeat: at.Add(-25 * time.Hour), AgentVersion: "v2",
			Metrics: json.RawMessage(`{"disks":[{"path":"/","free":5,"total":100},{"path":"/srv","free":50,"total":100}]}`)},
		{ID: "b", Hostname: "bravo", LastHeartbeat: at, RebootRequired: true, AgentVersion: "v1", ClockSkew: &skew,
			PendingPackages: json.RawMessage(`[{"name":"openssl","security":true}]`), EnrollmentExpires: &soon},
		{ID: "c", Hostname: "charlie", LastHeartbeat: at.Add(-25 * time.Hour), AgentVersion: "v2", ClockSkew: &small,
			Metrics: json.RawMessage(`{"disks":[{"path":"/","free":50,"total":100}]}`)},
		// Enrolled, never connected: last_heartbeat is the enrollment time.
		{ID: "d", Hostname: "d", LastHeartbeat: at.Add(-48 * time.Hour)},
	}
	rules := db.Notifications{}.WithDefaults().Events
	got := evaluate(nodes, func(id string) bool { return id != "a" && id != "d" }, rules, at)
	want := map[conditionKey]time.Duration{
		{"a", "host_offline"}: 0, {"a", "disk_full"}: 0,
		{"b", "reboot_pending"}: 7 * 24 * time.Hour, {"b", "security_pending"}: 7 * 24 * time.Hour,
		{"b", "agent_outdated"}: 7 * 24 * time.Hour, {"b", "clock_skew"}: 0, {"b", "enrollment_expiring"}: 0,
		// nothing for d: neither host_offline nor agent_outdated
	}
	if len(got) != len(want) {
		t.Fatalf("got %+v", got)
	}
	for k, d := range want {
		if c, ok := got[k]; !ok || c.delay != d {
			t.Errorf("%v: %+v", k, c)
		}
	}
	if !strings.Contains(got[conditionKey{"a", "disk_full"}].msg, "alpha: filesystem / is 95% full") {
		t.Errorf("disk message %q", got[conditionKey{"a", "disk_full"}].msg)
	}
	if p, used := fullestDisk(json.RawMessage(`{"disks":[{"path":"/","free":100,"total":100}]}`)); p != "/" || used != 0 {
		t.Errorf("0%% used disk: got %q %.1f", p, used)
	}
	if p, used := fullestDisk(json.RawMessage(`{"disks":[{"path":"/bad","free":0,"total":0}]}`)); p != "" || used != 0 {
		t.Errorf("zero-total disk: got %q %.1f", p, used)
	}
	off := false
	rules["disk_full"] = db.EventRule{On: &off, Threshold: 90}
	if _, ok := evaluate(nodes, func(string) bool { return false }, rules, at)[conditionKey{"a", "disk_full"}]; ok {
		t.Error("switched-off event evaluated")
	}
	AgentVersion = "dev"
	if _, ok := evaluate(nodes, func(string) bool { return true }, rules, at)[conditionKey{"b", "agent_outdated"}]; ok {
		t.Error("a dev server compares agent versions")
	}
}

func TestConditionsWaitForReconnects(t *testing.T) {
	oldNow, oldStarted := now, startedAt
	t.Cleanup(func() { now, startedAt = oldNow, oldStarted })
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	startedAt = start
	for _, tc := range []struct {
		at, last time.Duration
		want     bool
	}{
		{0, -time.Hour, false},               // agents have not reconnected yet
		{4 * time.Minute, -time.Hour, false}, // still within the start delay
		{5 * time.Minute, -time.Hour, true},
		{10 * time.Minute, 5 * time.Minute, false}, // interval not over
		{15 * time.Minute, 5 * time.Minute, true},
	} {
		now = func() time.Time { return start.Add(tc.at) }
		if got := conditionsDue(start.Add(tc.last)); got != tc.want {
			t.Errorf("at +%v, last +%v: %v", tc.at, tc.last, got)
		}
	}
}
