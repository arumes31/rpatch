package patching

import (
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

func vienna(t *testing.T, s string) time.Time {
	t.Helper()
	loc, err := time.LoadLocation("Europe/Vienna")
	if err != nil {
		t.Fatal(err)
	}
	v, err := time.ParseInLocation("2006-01-02 15:04", s, loc)
	if err != nil {
		t.Fatal(err)
	}
	return v
}

func TestDue(t *testing.T) {
	set := db.Schedule{WindowStart: "03:00", WindowEnd: "05:30", Timezone: "Europe/Vienna", Enabled: true}
	done := "2026-11-28"
	cases := []struct {
		name string
		set  func(db.Schedule) db.Schedule
		at   string
		want bool
	}{
		{"before window", nil, "2026-11-28 02:59", false},
		{"window start", nil, "2026-11-28 03:00", true},
		{"inside", nil, "2026-11-28 05:29", true},
		{"window end", nil, "2026-11-28 05:30", false},
		{"already ran today", func(s db.Schedule) db.Schedule { s.LastRunDate = &done; return s }, "2026-11-28 04:00", false},
		{"disabled", func(s db.Schedule) db.Schedule { s.Enabled = false; return s }, "2026-11-28 04:00", false},
		{"bad timezone", func(s db.Schedule) db.Schedule { s.Timezone = "Mars/Base"; return s }, "2026-11-28 04:00", false},
		// 03:30 Vienna is 02:30 UTC: the window must use local time.
		{"utc clock", nil, "2026-11-28 03:30", true},
	}
	for _, c := range cases {
		s := set
		if c.set != nil {
			s = c.set(s)
		}
		at := vienna(t, c.at)
		if c.name == "utc clock" {
			at = at.UTC()
		}
		date, got := due(s, at)
		if got != c.want {
			t.Errorf("%s: due=%v want %v", c.name, got, c.want)
		}
		if got && date != "2026-11-28" {
			t.Errorf("%s: date=%s", c.name, date)
		}
	}
}

func TestNextStart(t *testing.T) {
	set := db.Schedule{WindowStart: "03:00", WindowEnd: "05:30", Timezone: "Europe/Vienna", Enabled: true}
	for at, want := range map[string]string{
		"2026-11-28 01:00": "2026-11-28 03:00",
		"2026-11-28 04:00": "2026-11-28 03:00", // running now
		"2026-11-28 12:00": "2026-11-29 03:00",
	} {
		got, err := nextStart(set, vienna(t, at))
		if err != nil || !got.Equal(vienna(t, want)) {
			t.Errorf("at %s: got %v %v, want %s", at, got, err, want)
		}
	}
}

func TestSkipReason(t *testing.T) {
	start := vienna(t, "2026-11-28 03:00")
	before, after := start.Add(-time.Hour), start.Add(time.Minute)
	cases := []struct {
		name   string
		n      db.Node
		online bool
		want   string
	}{
		{"excluded", db.Node{Excluded: true}, true, "excluded"},
		{"offline", db.Node{}, false, "offline"},
		{"never patched", db.Node{}, true, ""},
		{"patched yesterday", db.Node{LastPatchAt: &before}, true, ""},
		{"patched this window", db.Node{LastPatchAt: &after}, true, "already patched"},
		{"patched, reboot pending", db.Node{LastPatchAt: &after, RebootRequired: true, AutoReboot: true}, true, ""},
		{"patched, reboot pending, manual reboot", db.Node{LastPatchAt: &after, RebootRequired: true}, true, "already patched"},
	}
	for _, c := range cases {
		if got := skipReason(c.n, c.online, start); got != c.want {
			t.Errorf("%s: got %q want %q", c.name, got, c.want)
		}
	}
}

func TestDispatchRejectsUnknownAndOffline(t *testing.T) {
	old := isOnline
	t.Cleanup(func() { isOnline = old })
	isOnline = func(string) bool { return false }
	if _, err := Dispatch("n1", "rm -rf", "manual"); err == nil {
		t.Error("unknown action accepted")
	}
	if _, err := Dispatch("n1", "reboot", "manual"); err != ErrOffline {
		t.Errorf("offline node: got %v", err)
	}
}

func TestBlackoutDates(t *testing.T) {
	set := db.Schedule{WindowStart: "03:00", WindowEnd: "05:30", Timezone: "UTC", Enabled: true, BlackoutDates: []string{"2026-12-24", "2026-12-25"}}
	at := time.Date(2026, 12, 24, 4, 0, 0, 0, time.UTC)
	if _, ok := due(set, at); ok {
		t.Fatal("window due on a blackout date")
	}
	next, err := nextStart(set, at)
	if err != nil || !next.Equal(time.Date(2026, 12, 26, 3, 0, 0, 0, time.UTC)) {
		t.Fatalf("next start: %v %v", next, err)
	}
}

func TestPackageList(t *testing.T) {
	ok := packageList("check_updates", Result{Packages: []byte(`[{"name":"libc6","from":"1","to":"2","security":true,"extra":"<script>"}]`)})
	if string(ok) != `[{"name":"libc6","from":"1","to":"2","security":true}]` {
		t.Fatalf("list: %s", ok)
	}
	for _, r := range []Result{
		{Action: "check_updates"},
		{Action: "check_updates", Packages: []byte(`null`)},
		{Action: "apply_updates", Packages: []byte(`[]`)},
	} {
		if got := packageList(r.Action, r); got != nil {
			t.Errorf("%s %s: got %s", r.Action, r.Packages, got)
		}
	}
	if got := packageList("check_updates", Result{Packages: []byte(`{"name":"x"}`)}); string(got) != "null" {
		t.Errorf("rejected report must mark the list unknown: %s", got)
	}
	if got := packageList("check_updates", Result{Packages: []byte(`[]`)}); string(got) != "[]" {
		t.Errorf("empty list: %s", got)
	}
	// DB job action wins over an empty/mismatched agent r.Action.
	if got := packageList("check_updates", Result{Action: "apply_updates", Packages: []byte(`[{"name":"openssl"}]`)}); string(got) != `[{"name":"openssl"}]` {
		t.Errorf("job action ignored: %s", got)
	}
}

func TestNextRunAndEffectiveMode(t *testing.T) {
	if NextRun(db.Schedule{Enabled: false, WindowStart: "03:00", WindowEnd: "05:00", Timezone: "UTC"}) != "" {
		t.Error("disabled schedule has a next run")
	}
	if NextRun(db.Schedule{Enabled: true, WindowStart: "03:00", WindowEnd: "05:00", Timezone: "Mars/Base"}) != "" {
		t.Error("bad timezone has a next run")
	}
	if NextRun(db.Schedule{Enabled: true, WindowStart: "03:00", WindowEnd: "05:00", Timezone: "UTC"}) == "" {
		t.Error("enabled schedule without next run")
	}
	id := 3
	for _, tc := range []struct {
		n    db.Node
		want string
	}{
		{db.Node{ContainerMode: "schedule"}, "after_host"},
		{db.Node{ContainerMode: "schedule", ContainerScheduleID: &id}, "schedule"},
		{db.Node{ContainerMode: "off"}, "off"},
	} {
		if got := effectiveContainerMode(tc.n); got != tc.want {
			t.Errorf("%+v: %s want %s", tc.n, got, tc.want)
		}
	}
	if s := containerSummary(map[string]int{"b": 1, "a": 2}, []string{"c: boom"}); s != " Containers: 3 updated on a (2), b (1). Container failures: c: boom." {
		t.Errorf("summary: %q", s)
	}
}

func TestWindowPastMidnight(t *testing.T) {
	set := db.Schedule{WindowStart: "23:00", WindowEnd: "02:00", Timezone: "Europe/Vienna", Enabled: true}
	for at, want := range map[string]string{
		"2026-11-28 22:59": "",
		"2026-11-28 23:00": "2026-11-28",
		"2026-11-29 01:59": "2026-11-28", // still the window that started yesterday
		"2026-11-29 02:00": "",
	} {
		date, ok := due(set, vienna(t, at))
		if ok != (want != "") || (ok && date != want) {
			t.Errorf("%s: due=%v date=%s want %q", at, ok, date, want)
		}
	}
	ran := "2026-11-28"
	set.LastRunDate = &ran
	if _, ok := due(set, vienna(t, "2026-11-29 01:00")); ok {
		t.Error("the window ran twice in one night")
	}
	if next, err := nextStart(set, vienna(t, "2026-11-29 01:00")); err != nil || !next.Equal(vienna(t, "2026-11-29 23:00")) {
		t.Errorf("next start %v %v", next, err)
	}
	if _, _, err := window(db.Schedule{WindowStart: "03:00", WindowEnd: "03:00", Timezone: "UTC"}, time.Now()); err == nil {
		t.Error("empty window accepted")
	}
	// 02:30 does not exist on 2027-03-28 in Vienna; the window must not grow to a day.
	if _, _, err := window(db.Schedule{WindowStart: "02:30", WindowEnd: "03:00", Timezone: "Europe/Vienna"}, vienna(t, "2027-03-28 12:00")); err == nil {
		t.Error("a window lost in the DST change became an overnight window")
	}
}

func TestFinalOutput(t *testing.T) {
	stream := "line 1\nline 2\nline 3\n"
	job := db.Job{Action: "apply_updates", Output: stream}
	if got := finalOutput(job, Result{Output: "…line 3\n"}); got != stream {
		t.Errorf("complete stream not kept: %q", got)
	}
	// The stream stops early (agent offline at the end): the result wins.
	if got := finalOutput(job, Result{Output: "…line 4\n"}); got != "…line 4\n" {
		t.Errorf("incomplete stream kept: %q", got)
	}
	job.Action = "check_updates"
	if got := finalOutput(job, Result{Output: "3\n"}); got != "3\n" {
		t.Errorf("check output replaced: %q", got)
	}
}

func TestReviewFindings(t *testing.T) {
	// A stream cut at the size limit keeps its start and gets the reported end.
	long := strings.Repeat("a", db.MaxJobOutput)
	got := finalOutput(db.Job{Action: "apply_updates", Output: long}, Result{Output: "…the end"})
	if !strings.HasPrefix(got, long[:1000]) || !strings.HasSuffix(got, "the end") || len(got) > db.MaxJobOutput {
		t.Errorf("capped log lost its start or end (%d bytes)", len(got))
	}
	// 02:30 does not exist on 2027-03-28 in Vienna: the next run is the day after.
	sch := db.Schedule{WindowStart: "02:30", WindowEnd: "03:00", Timezone: "Europe/Vienna", Enabled: true}
	start, err := nextStart(sch, vienna(t, "2027-03-28 00:10"))
	if err != nil || start.Format("2006-01-02 15:04") != "2027-03-29 02:30" {
		t.Errorf("next start after a lost window: %v %v", start, err)
	}
}
