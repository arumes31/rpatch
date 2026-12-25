//go:build integration

package patching

import (
	"context"
	"database/sql"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// testDB migrates a fresh schema of the disposable test database.
func testDB(t *testing.T) {
	t.Helper()
	raw := os.Getenv("RPATCH_MIGRATION_TEST_URL")
	if raw == "" {
		t.Skip("RPATCH_MIGRATION_TEST_URL is not set")
	}
	u, err := url.Parse(raw)
	if err != nil || (u.Hostname() != "localhost" && u.Hostname() != "127.0.0.1") {
		t.Fatal("integration tests require a local disposable PostgreSQL instance")
	}
	admin, err := sql.Open("pgx", raw)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Close() })
	schema := fmt.Sprintf("patching_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE SCHEMA " + schema); err != nil {
		t.Fatal(err)
	}
	previous := db.DB
	t.Cleanup(func() {
		if db.DB != nil && db.DB != previous {
			_ = db.DB.Close()
		}
		db.DB = previous
		_, _ = admin.Exec("DROP SCHEMA " + schema + " CASCADE")
	})
	q := u.Query()
	q.Set("search_path", schema)
	u.RawQuery = q.Encode()
	if err := db.Init(u.String()); err != nil {
		t.Fatal(err)
	}
}

type fakeFleet struct {
	wg      sync.WaitGroup // running responders
	mu      sync.Mutex
	online  map[string]bool
	sent    []string
	respond func(node string, cmd models.CommandPayload)
	notes   []webhooks.WebhookPayload
}

func installFake(t *testing.T, f *fakeFleet) {
	t.Helper()
	oldSend, oldOnline, oldNotify, oldPoll, oldStart := sendCommand, isOnline, notify, pollInterval, startedAt
	t.Cleanup(func() {
		f.wg.Wait() // responders still use the hooks and the database
		sendCommand, isOnline, notify, pollInterval, startedAt = oldSend, oldOnline, oldNotify, oldPoll, oldStart
	})
	pollInterval = 10 * time.Millisecond
	startedAt = time.Now().Add(-time.Hour)
	isOnline = func(id string) bool { f.mu.Lock(); defer f.mu.Unlock(); return f.online[id] }
	notify = func(p webhooks.WebhookPayload) { f.mu.Lock(); f.notes = append(f.notes, p); f.mu.Unlock() }
	sendCommand = func(node string, cmd models.CommandPayload) error {
		f.mu.Lock()
		f.sent = append(f.sent, node+":"+cmd.Action)
		respond := f.respond
		f.mu.Unlock()
		if respond != nil {
			f.wg.Add(1)
			go func() { defer f.wg.Done(); respond(node, cmd) }()
		}
		return nil
	}
}

func enroll(t *testing.T, id, host, boot string, slot int) {
	t.Helper()
	if err := db.EnrollNode(id, "nonce-"+id, time.Now().Add(10*time.Minute), "tok-"+id, time.Now(), time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}
	if _, err := db.UpdateHeartbeat(id, host, "linux", "Debian", "6.1", boot, "test", false, nil, nil); err != nil {
		t.Fatal(err)
	}
	if err := db.PatchNode(id, db.NodePatch{Slot: &slot}); err != nil {
		t.Fatal(err)
	}
}

// allDay makes the default schedule's window span the whole (UTC) day.
func allDay() error {
	s, err := db.GetSchedule(db.DefaultSchedule)
	if err != nil {
		return err
	}
	s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled = "00:00", "23:59", "UTC", true
	return db.SaveSchedule(s)
}

func moveTo(node string, schedule int) error {
	return db.PatchNode(node, db.NodePatch{ScheduleID: &schedule})
}

func lastNote(f *fakeFleet, event string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for i := len(f.notes) - 1; i >= 0; i-- {
		if f.notes[i].Event == event {
			return f.notes[i].Message
		}
	}
	return ""
}

func TestWindowPatchesRebootsAndSkips(t *testing.T) {
	testDB(t)
	enroll(t, "node-a", "alpha", "boot-a1", 10) // needs a reboot
	enroll(t, "node-b", "bravo", "boot-b1", 20) // just patches
	enroll(t, "node-c", "charlie", "boot-c1", 30)

	f := &fakeFleet{online: map[string]bool{"node-a": true, "node-b": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		switch cmd.Action {
		case "apply_updates":
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Output: "upgraded", RebootNeeded: node == "node-a", Pending: 0})
		case "reboot":
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, RebootNeeded: true, Pending: -1})
			// came back with a new boot ID (what the WebSocket handler does per heartbeat)
			HandleHeartbeat(node, models.HeartbeatPayload{Hostname: "alpha", OS: "linux", OSVersion: "Debian", Kernel: "6.2", BootID: "boot-a2", AgentVersion: "test"})
		}
	}
	installFake(t, f)

	if !Default.run(context.Background(), true, 0, "") {
		t.Fatal("window did not complete")
	}

	if got := strings.Join(f.sent, ","); got != "node-a:apply_updates,node-a:reboot,node-b:apply_updates" {
		t.Fatalf("commands sent: %s", got)
	}
	msg := lastNote(f, "window_summary")
	if !strings.Contains(msg, "1 ok, 1 rebooted, 0 failed, 1 skipped") || !strings.Contains(msg, "charlie (offline)") {
		t.Fatalf("summary: %q", msg)
	}
	jobs, err := db.ListJobs("node-a", 10)
	if err != nil || len(jobs) != 2 || jobs[0].State != "ok" || jobs[0].Action != "reboot" {
		t.Fatalf("node-a jobs: %+v %v", jobs, err)
	}
	if st := Default.Status(); st.Running {
		t.Fatalf("status after run: %+v", st)
	}

	// The same window again (e.g. after the control plane rebooted itself):
	// nothing is re-patched, the hosts count as done.
	if err := allDay(); err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.sent = nil
	f.mu.Unlock()
	Default.run(context.Background(), false, db.DefaultSchedule, time.Now().UTC().Format("2006-01-02"))
	if len(f.sent) != 0 {
		t.Fatalf("resumed window re-sent commands: %v", f.sent)
	}
}

func TestWindowStopsAfterTwoFailures(t *testing.T) {
	testDB(t)
	for i, id := range []string{"n1", "n2", "n3"} {
		enroll(t, id, "host-"+id, "boot", i)
	}
	f := &fakeFleet{online: map[string]bool{"n1": true, "n2": true, "n3": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Error: "dpkg was interrupted", Pending: -1})
	}
	installFake(t, f)

	Default.run(context.Background(), true, 0, "")

	if len(f.sent) != 2 {
		t.Fatalf("window continued after two failures: %v", f.sent)
	}
	if lastNote(f, "window_paused") == "" || lastNote(f, "job_failed") == "" {
		t.Fatalf("missing failure notifications: %+v", f.notes)
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, "2 failed") || !strings.Contains(msg, "stopped after failures") {
		t.Fatalf("summary: %q", msg)
	}
}

func TestDispatchBusyAndWaitTimeout(t *testing.T) {
	testDB(t)
	enroll(t, "n1", "host", "boot", 1)
	f := &fakeFleet{online: map[string]bool{"n1": true}} // agent never answers
	installFake(t, f)

	id, err := Dispatch("n1", "check_updates", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if again, err := Dispatch("n1", "reboot", "manual"); err != ErrBusy || again != id {
		t.Fatalf("second job: %q %v", again, err)
	}
	// Waiting for another window's job leaves it open at the timeout.
	if j, err := waitJob(context.Background(), id, 50*time.Millisecond, false); err != nil || j.State != "sent" {
		t.Fatalf("foreign wait: %+v %v", j, err)
	}
	j, err := Wait(context.Background(), id, 50*time.Millisecond)
	if err != nil || j.State != "failed" || !strings.Contains(j.Error, "timeout") {
		t.Fatalf("Wait: %+v %v", j, err)
	}
	// A late result from another node is ignored.
	if !HandleResult("intruder", Result{JobID: id, Success: true}) {
		t.Error("a result that can never be stored must be acknowledged")
	}
	if j, _ := db.GetJob(id); j.State != "failed" {
		t.Fatalf("foreign result changed the job: %+v", j)
	}
	if n := watchCount(); n != 0 {
		t.Fatalf("%d job watches left after a timeout", n)
	}
}

func watchCount() int {
	jobWatchMu.Lock()
	defer jobWatchMu.Unlock()
	return len(jobWatches)
}

// Wait is woken by the result instead of its slow safety poll, for every
// goroutine waiting for the job.
func TestWaitWokenByResult(t *testing.T) {
	testDB(t)
	enroll(t, "n1", "host", "boot", 1)
	f := &fakeFleet{online: map[string]bool{"n1": true}}
	installFake(t, f)
	old := waitPoll
	waitPoll = time.Hour
	t.Cleanup(func() { waitPoll = old })

	id, err := Dispatch("n1", "check_updates", "manual")
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan db.Job, 2)
	for range 2 {
		go func() { j, _ := Wait(context.Background(), id, time.Hour); results <- j }()
	}
	for watchCount() == 0 {
		time.Sleep(time.Millisecond)
	}
	time.Sleep(20 * time.Millisecond) // let both waiters block
	if !HandleResult("n1", Result{JobID: id, Action: "check_updates", Success: true, Pending: 0}) {
		t.Fatal("result not stored")
	}
	for range 2 {
		select {
		case j := <-results:
			if j.State != "ok" {
				t.Fatalf("job: %+v", j)
			}
		case <-time.After(5 * time.Second):
			t.Fatal("Wait was not woken by the result")
		}
	}
	if n := watchCount(); n != 0 {
		t.Fatalf("%d job watches left", n)
	}
}

func TestSchedulerRunNow(t *testing.T) {
	testDB(t)
	enroll(t, "n1", "host", "boot", 1) // offline: skipped
	f := &fakeFleet{online: map[string]bool{}}
	installFake(t, f)
	s := &Scheduler{wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	t.Cleanup(func() { cancel(); <-s.Done() })
	if _, err := s.RunNow(0, "all hosts"); err != nil {
		t.Fatal("RunNow refused")
	}
	deadline := time.Now().Add(5 * time.Second)
	for lastNote(f, "window_summary") == "" {
		if time.Now().After(deadline) {
			t.Fatal("manual window did not run")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if st := s.Status(); st.NextRun == "" {
		t.Fatalf("status without next run: %+v", st)
	}
}

// A scheduled window that opens and closes during a queued manual window is
// reported as missed.
func TestQueuedWindowReportsMissedWindows(t *testing.T) {
	testDB(t)
	enroll(t, "n1", "host", "boot", 1) // offline: skipped
	f := &fakeFleet{online: map[string]bool{}}
	installFake(t, f)
	base := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	var clock sync.Mutex
	offset := time.Duration(0)
	oldNow, oldNotify := now, notify
	t.Cleanup(func() { now, notify = oldNow, oldNotify })
	now = func() time.Time { clock.Lock(); defer clock.Unlock(); return base.Add(offset) }
	startedAt = base.Add(-time.Hour) // restored by installFake
	// The manual window takes 45 minutes.
	notify = func(p webhooks.WebhookPayload) {
		if p.Event == "window_summary" {
			clock.Lock()
			offset = 45 * time.Minute
			clock.Unlock()
		}
		oldNotify(p)
	}
	id, err := db.CreateSchedule(db.Schedule{Name: "Inside", WindowStart: "12:10", WindowEnd: "12:40", Timezone: "UTC", Enabled: true})
	if err != nil {
		t.Fatal(err)
	}
	if err := moveTo("n1", id); err != nil {
		t.Fatal(err)
	}
	s := &Scheduler{wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	t.Cleanup(func() { cancel(); <-s.Done() })
	if _, err := s.RunNow(0, "all hosts"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(lastNote(f, "window_missed"), `"Inside"`) {
		if time.Now().After(deadline) {
			t.Fatalf("missed window not reported; summary %q", lastNote(f, "window_summary"))
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A job times out while a window is stuck waiting for another host: expiry
// does not wait for the window.
func TestJobsExpireWhileWindowRuns(t *testing.T) {
	testDB(t)
	enroll(t, "w1", "window-host", "boot", 1)
	enroll(t, "x1", "other-host", "boot", 2)
	f := &fakeFleet{online: map[string]bool{"w1": true, "x1": true}} // agents never answer
	installFake(t, f)
	// Past the check time the scheduler's daily update check would give x1 a
	// job before the test does ("node already has a running job").
	if err := db.SaveDailyCheck(db.DailyCheck{Time: "12:00"}); err != nil {
		t.Fatal(err)
	}
	oldInterval := expireInterval
	expireInterval = 20 * time.Millisecond
	t.Cleanup(func() { expireInterval = oldInterval })
	s := &Scheduler{wake: make(chan struct{}, 1)}
	ctx, cancel := context.WithCancel(context.Background())
	s.Start(ctx)
	t.Cleanup(func() { cancel(); <-s.Done() })
	// w1 has the lower slot, so the window blocks on it before reaching x1.
	if _, err := s.RunNow(0, "all hosts"); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !slices.Contains(sentCopy(f), "w1:apply_updates") {
		if time.Now().After(deadline) {
			t.Fatalf("window did not start: %v", sentCopy(f))
		}
		time.Sleep(10 * time.Millisecond)
	}
	// The window now waits up to hours for w1. A job of x1 that is long overdue:
	id, err := Dispatch("x1", "check_updates", "manual")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.DB.Exec("UPDATE jobs SET created_at = created_at - INTERVAL '3 hours' WHERE id = $1", id); err != nil {
		t.Fatal(err)
	}
	for {
		if j, _ := db.GetJob(id); j.State == "failed" {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("job did not expire while the window ran")
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !s.Status().Running {
		t.Fatal("window ended early; the test proves nothing")
	}
}

func sentCopy(f *fakeFleet) []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.sent)
}

func TestRebootFailuresCountTowardsTheLimit(t *testing.T) {
	testDB(t)
	for i, id := range []string{"r1", "r2", "r3"} {
		enroll(t, id, "host-"+id, "boot", i)
	}
	f := &fakeFleet{online: map[string]bool{"r1": true, "r2": true, "r3": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		if cmd.Action == "apply_updates" {
			_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, RebootNeeded: true})
			return
		}
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Error: "shutdown refused", Pending: -1})
	}
	installFake(t, f)
	Default.run(context.Background(), true, 0, "")
	if got := strings.Join(f.sent, ","); got != "r1:apply_updates,r1:reboot,r2:apply_updates,r2:reboot" {
		t.Fatalf("window must stop after two failed reboots: %s", got)
	}
	if lastNote(f, "window_paused") == "" {
		t.Fatal("no window_paused notification")
	}
}

func TestBusyNodeRunsRequestedActionAfterOtherJob(t *testing.T) {
	testDB(t)
	enroll(t, "b1", "busy-host", "boot", 1)
	f := &fakeFleet{online: map[string]bool{"b1": true}}
	installFake(t, f)
	checkID, err := Dispatch("b1", "check_updates", "manual") // nobody answers yet
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true})
	}
	f.mu.Unlock()
	go func() { // the open check finishes a moment later
		time.Sleep(50 * time.Millisecond)
		_ = HandleResult("b1", Result{JobID: checkID, Action: "check_updates", Success: true, Pending: 2})
	}()
	n, _ := db.GetNode("b1")
	job, err := waitForJob(context.Background(), n, "apply_updates", time.Minute)
	if err != nil || job.Action != "apply_updates" || job.State != "ok" {
		t.Fatalf("a running check was taken for the patch: %+v %v", job, err)
	}
}

func TestRetryPreflightSkipAndControlHostLast(t *testing.T) {
	testDB(t)
	enroll(t, "ctl", "ctl", "boot", 1) // lowest slot, still last
	enroll(t, "a", "alpha", "boot", 2)
	enroll(t, "b", "bravo", "boot", 3)
	enroll(t, "c", "charlie", "boot", 4)
	old := ControlHost
	t.Cleanup(func() { ControlHost = old })
	ControlHost = "ctl"
	attempts := map[string]int{}
	var mu sync.Mutex
	f := &fakeFleet{online: map[string]bool{"ctl": true, "a": true, "b": true, "c": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		mu.Lock()
		attempts[node]++
		n := attempts[node]
		mu.Unlock()
		switch {
		case (node == "a" || node == "ctl") && n == 1:
			_ = HandleResult(node, Result{JobID: cmd.ID, Error: "exit status 100", Pending: -1})
		case node == "b":
			_ = HandleResult(node, Result{JobID: cmd.ID, Error: "pre-flight check failed: insufficient disk space", Pending: -1})
		default:
			_ = HandleResult(node, Result{JobID: cmd.ID, Success: true})
		}
	}
	installFake(t, f)
	if !Default.run(context.Background(), true, 0, "") {
		t.Fatal("window did not complete")
	}
	want := "a:apply_updates,b:apply_updates,c:apply_updates,a:apply_updates,ctl:apply_updates,ctl:apply_updates"
	if got := strings.Join(f.sent, ","); got != want {
		t.Fatalf("order: %s", got)
	}
	msg := lastNote(f, "window_summary")
	if !strings.Contains(msg, "3 ok, 0 rebooted, 0 failed, 1 skipped") || !strings.Contains(msg, "Recovered on retry: alpha, ctl.") || !strings.Contains(msg, "bravo (pre-flight") {
		t.Fatalf("summary: %q", msg)
	}
}

func TestPausedWindowWaits(t *testing.T) {
	testDB(t)
	enroll(t, "p1", "paused-host", "boot", 1)
	f := &fakeFleet{online: map[string]bool{"p1": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Success: true})
	}
	installFake(t, f)
	if err := db.SetPaused(true); err != nil {
		t.Fatal(err)
	}
	if st := Default.Status(); !st.Paused {
		t.Fatalf("status: %+v", st)
	}
	finished := make(chan bool, 1)
	go func() { finished <- Default.run(context.Background(), true, 0, "") }()
	time.Sleep(150 * time.Millisecond)
	f.mu.Lock()
	sent := len(f.sent)
	f.mu.Unlock()
	if sent != 0 {
		t.Fatal("paused window sent commands")
	}
	if err := db.SetPaused(false); err != nil {
		t.Fatal(err)
	}
	select {
	case ok := <-finished:
		if !ok || len(f.sent) != 1 {
			t.Fatalf("resumed window: %v %v", ok, f.sent)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("window did not resume")
	}
}

func TestPatchTimeoutFromHistoryAndPurge(t *testing.T) {
	testDB(t)
	enroll(t, "h1", "history", "boot", 1)
	if got := slowPatchAfter("h1"); got != patchTimeout {
		// without history the notice comes at the hard limit
		t.Fatalf("without history: %v", got)
	}
	addJob := func(age, took time.Duration) {
		id, err := db.CreateJob("h1", "apply_updates", "schedule", "boot")
		if err != nil {
			t.Fatal(err)
		}
		if _, err := db.DB.Exec(`UPDATE jobs SET state='ok', created_at = now() - $2::interval, finished_at = now() - $2::interval + $3::interval WHERE id = $1`,
			id, age.String(), took.String()); err != nil {
			t.Fatal(err)
		}
	}
	addJob(time.Hour, 5*time.Minute)
	if got := slowPatchAfter("h1"); got != minPatchWait {
		t.Fatalf("fast host: %v", got)
	}
	addJob(2*time.Hour, 20*time.Minute)
	if got := slowPatchAfter("h1"); got != 70*time.Minute {
		t.Fatalf("20-minute host: %v", got)
	}
	addJob(200*24*time.Hour, time.Minute)
	n, err := db.PurgeJobs(jobRetentionDays)
	if err != nil || n != 1 {
		t.Fatalf("purge: %d %v", n, err)
	}
}

func TestAgentRollout(t *testing.T) {
	testDB(t)
	enroll(t, "ctl", "ctl", "boot", 1)
	enroll(t, "r1", "one", "boot", 2)
	enroll(t, "r2", "two", "boot", 3)
	oldVersion, oldControl, oldWait := AgentVersion, ControlHost, agentWait
	t.Cleanup(func() { AgentVersion, ControlHost, agentWait = oldVersion, oldControl, oldWait })
	AgentVersion, ControlHost, agentWait = "v2", "ctl", time.Second
	f := &fakeFleet{online: map[string]bool{"ctl": true, "r1": true, "r2": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Success: true})
		if node != "r2" { // r2 never comes back with the new version
			_, _ = db.UpdateHeartbeat(node, node, "linux", "Debian", "6.1", "boot", "v2", false, nil, nil)
		}
	}
	installFake(t, f)
	if err := StartAgentUpdate(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := StartAgentUpdate(context.Background()); err != ErrRolloutBusy {
		t.Fatalf("second rollout: %v", err)
	}
	deadline := time.Now().Add(10 * time.Second)
	for Rollout().Running {
		if time.Now().After(deadline) {
			t.Fatal("rollout did not finish")
		}
		time.Sleep(20 * time.Millisecond)
	}
	st := Rollout()
	if strings.Join(st.Updated, ",") != "one" || !strings.HasPrefix(st.Failed, "two:") {
		t.Fatalf("rollout: %+v", st)
	}
	if got := strings.Join(f.sent, ","); got != "r1:update_agent,r2:update_agent" {
		t.Fatalf("commands: %s (the control host must wait until the others succeeded)", got)
	}
}

func TestFailedRetryDoesNotStopTheControlHost(t *testing.T) {
	testDB(t)
	enroll(t, "ok1", "fine", "boot", 1)
	enroll(t, "bad", "broken", "boot", 900) // last regular slot, always fails
	enroll(t, "ctl", "ctl", "boot", 999)
	old := ControlHost
	t.Cleanup(func() { ControlHost = old })
	ControlHost = "ctl"
	f := &fakeFleet{online: map[string]bool{"ok1": true, "bad": true, "ctl": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		if node == "bad" {
			_ = HandleResult(node, Result{JobID: cmd.ID, Error: "exit status 100", Pending: -1})
			return
		}
		_ = HandleResult(node, Result{JobID: cmd.ID, Success: true})
	}
	installFake(t, f)
	Default.run(context.Background(), true, 0, "")
	if got := strings.Join(f.sent, ","); got != "ok1:apply_updates,bad:apply_updates,bad:apply_updates,ctl:apply_updates" {
		t.Fatalf("order: %s", got)
	}
	if lastNote(f, "window_paused") != "" {
		t.Fatal("a failed retry stopped the window")
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, "2 ok, 0 rebooted, 1 failed, 0 skipped") {
		t.Fatalf("summary: %q", msg)
	}
}

func TestOfflineRetryKeepsTheFailure(t *testing.T) {
	testDB(t)
	enroll(t, "bad", "broken", "boot", 1)
	enroll(t, "ok1", "fine", "boot", 2)
	f := &fakeFleet{online: map[string]bool{"ok1": true, "bad": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		if node == "bad" {
			f.mu.Lock()
			f.online["bad"] = false // gone before its retry
			f.mu.Unlock()
			_ = HandleResult(node, Result{JobID: cmd.ID, Error: "exit status 100", Pending: -1})
			return
		}
		_ = HandleResult(node, Result{JobID: cmd.ID, Success: true})
	}
	installFake(t, f)
	if !Default.run(context.Background(), true, 0, "") {
		t.Fatal("window did not complete")
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, "1 ok, 0 rebooted, 1 failed, 0 skipped") || Default.lastFailed != 1 {
		t.Fatalf("summary: %q (%d failed)", msg, Default.lastFailed)
	}
}

func TestWindowWaitsForAgentRollout(t *testing.T) {
	testDB(t)
	f := &fakeFleet{online: map[string]bool{}}
	installFake(t, f)
	rolloutMu.Lock()
	rollout.Running = true
	rolloutMu.Unlock()
	finished := make(chan bool, 1)
	go func() { finished <- Default.run(context.Background(), true, 0, "") }()
	time.Sleep(100 * time.Millisecond)
	if Default.isRunning() {
		t.Fatal("window started during an agent rollout")
	}
	if err := StartAgentUpdate(context.Background()); err == nil {
		t.Fatal("second rollout started")
	}
	rolloutMu.Lock()
	rollout.Running = false
	rolloutMu.Unlock()
	select {
	case <-finished:
	case <-time.After(5 * time.Second):
		t.Fatal("window did not start after the rollout")
	}
}

func TestSchedulesRunInTurnAndReportMissedWindow(t *testing.T) {
	testDB(t)
	for _, id := range []string{"n1", "n2", "n3", "n4"} {
		enroll(t, id, "host-"+id, "boot", 10)
	}
	f := &fakeFleet{online: map[string]bool{"n1": true, "n2": true, "n3": true, "n4": true}}
	f.respond = func(node string, cmd models.CommandPayload) {
		_ = HandleResult(node, Result{JobID: cmd.ID, Action: cmd.Action, Success: true, Pending: 0})
	}
	installFake(t, f)

	base := time.Now().UTC().Truncate(24 * time.Hour).Add(12 * time.Hour)
	var clock sync.Mutex
	offset := time.Duration(0)
	oldNow, oldStarted, oldNotify := now, startedAt, notify
	t.Cleanup(func() { now, startedAt, notify = oldNow, oldStarted, oldNotify })
	now = func() time.Time { clock.Lock(); defer clock.Unlock(); return base.Add(offset) }
	startedAt = base.Add(-time.Hour)
	// The default window takes 45 minutes: "Short" closes meanwhile.
	notify = func(p webhooks.WebhookPayload) {
		if p.Event == "window_summary" && strings.Contains(p.Message, `"Default"`) {
			clock.Lock()
			offset = 45 * time.Minute
			clock.Unlock()
		}
		oldNotify(p)
	}

	if err := allDay(); err != nil {
		t.Fatal(err)
	}
	ids := map[string]int{}
	for _, sch := range []db.Schedule{
		{Name: "Late", WindowStart: "11:00", WindowEnd: "13:00", Timezone: "UTC", Enabled: true},
		{Name: "Short", WindowStart: "11:30", WindowEnd: "12:30", Timezone: "UTC", Enabled: true},
		// Opens and closes while the default window runs (12:00-12:45).
		{Name: "Inside", WindowStart: "12:10", WindowEnd: "12:40", Timezone: "UTC", Enabled: true},
	} {
		id, err := db.CreateSchedule(sch)
		if err != nil {
			t.Fatal(err)
		}
		ids[sch.Name] = id
	}
	if err := moveTo("n2", ids["Late"]); err != nil {
		t.Fatal(err)
	}
	if err := moveTo("n3", ids["Short"]); err != nil {
		t.Fatal(err)
	}
	if err := moveTo("n4", ids["Inside"]); err != nil {
		t.Fatal(err)
	}

	Default.runDue(context.Background())

	if got := strings.Join(f.sent, ","); got != "n1:apply_updates,n2:apply_updates" {
		t.Fatalf("commands sent: %s", got)
	}
	var missed []string
	f.mu.Lock()
	for _, n := range f.notes {
		if n.Event == "window_missed" {
			missed = append(missed, n.Message)
		}
	}
	f.mu.Unlock()
	if got := strings.Join(missed, " | "); strings.Count(got, `"Short"`) != 1 || strings.Count(got, `"Inside"`) != 1 || len(missed) != 2 {
		t.Fatalf("missed windows: %v", missed)
	}
	if msg := lastNote(f, "window_summary"); !strings.Contains(msg, `"Late" done: 1 ok`) {
		t.Fatalf("summary: %q", msg)
	}
	date := base.Format("2006-01-02")
	for name, wantDone := range map[string]bool{"Late": true, "Short": false} {
		s, _ := db.GetSchedule(ids[name])
		if done := s.LastRunDate != nil && *s.LastRunDate == date; done != wantDone {
			t.Errorf("%s done=%v, want %v", name, done, wantDone)
		}
	}
	if s, _ := db.GetSchedule(db.DefaultSchedule); s.LastRunDate == nil || *s.LastRunDate != date {
		t.Errorf("default schedule not marked done: %+v", s)
	}
}
