// Package patching sends jobs to agents, records their results and runs the
// nightly patch window: one host at a time, patch, then reboot if required.
package patching

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// Actions an operator or the scheduler may start.
var Actions = map[string]bool{"check_updates": true, "apply_updates": true, "reboot": true, "update_agent": true,
	"check_containers": true, "update_containers": true, "self_destruct": true}

var (
	ErrOffline = errors.New("node is offline")
	ErrBusy    = errors.New("node already has a running job")
	// ErrNoDocker: container jobs go only to agents that report Docker
	// (older agents would fail the unknown action).
	ErrNoDocker = errors.New("node has no Docker (or its agent is too old)")
	// ErrUnknownContainer: the agent did not list the container; an agent
	// too old to list containers would ignore only= and update them all.
	ErrUnknownContainer = errors.New("the host's agent does not report this container (or is too old to update one container)")
)

// ControlHost is the hostname of the node that runs rpatch itself
// (RPATCH_CONTROL_HOST). It is patched last, after every other host and the
// retries, because its reboot restarts the control plane.
var ControlHost = os.Getenv("RPATCH_CONTROL_HOST")

// preflightPrefix starts the error of a job the agent refused before
// changing anything (disk space): the host is skipped, not failed.
const preflightPrefix = "pre-flight check failed"

// jobRetentionDays is how long finished jobs are kept.
const jobRetentionDays = 180

// auditRetentionDays is how long audit log entries are kept.
const auditRetentionDays = 30

// Test seams.
var (
	sendCommand  = fleet.Registry.SendCommand
	isOnline     = fleet.Registry.IsOnline
	notify       = webhooks.NotifyWebhooks
	pollInterval = 3 * time.Second
	now          = time.Now
	startedAt    = time.Now()
	// controlDecided runs once the control host decision was made.
	controlDecided = func() {}
)

const (
	patchTimeout  = 95 * time.Minute
	rebootTimeout = 15 * time.Minute
	// reconnectGrace lets agents reconnect after a control-plane restart
	// before the window treats them as offline.
	reconnectGrace = 3 * time.Minute
	minPatchWait   = 30 * time.Minute
)

// Status describes the patch window for the UI.
type Status struct {
	Running bool   `json:"running"`
	Paused  bool   `json:"paused"`
	Current string `json:"current"`
	// Schedule names the running window ("" when idle).
	Schedule string `json:"schedule"`
	NextRun  string `json:"next_run"`
	// NextSchedule names the schedule that starts at NextRun.
	NextSchedule string `json:"next_schedule"`
	// Queue lists the manual windows waiting to run, first first.
	Queue []QueuedWindow `json:"queue"`
}

// QueuedWindow is a manual window waiting for the running one to end.
type QueuedWindow struct {
	ScheduleID int    `json:"schedule_id"` // 0: all hosts
	Name       string `json:"name"`
}

// maxQueue is how many manual windows may wait.
const maxQueue = 5

var (
	ErrQueueFull = errors.New("the window queue is full (5 windows)")
	ErrQueued    = errors.New("this window is already queued")
)

// Scheduler runs the daily windows of all schedules, one window and one
// host at a time.
type Scheduler struct {
	mu       sync.Mutex
	running  bool
	current  string
	schedule string
	ctx      context.Context
	// shortcut: the queue is lost on a server restart; store it in the database if that matters.
	queue []QueuedWindow
	wake  chan struct{} // a window was queued or resumed
	done  chan struct{}
	bgwg  sync.WaitGroup // tracks background daily checks and agent rollouts
	// lastFailed is the number of failed hosts of the last run (read by
	// runDue, on the scheduler's goroutine).
	lastFailed int
	checking   atomic.Bool // a daily update check runs
}

// Default is the process-wide scheduler.
var Default = &Scheduler{wake: make(chan struct{}, 1)}

// Context returns the scheduler's lifecycle context, or context.Background()
// if Start has not been called.
func (s *Scheduler) Context() context.Context {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.ctx != nil {
		return s.ctx
	}
	return context.Background()
}

// Wake nudges the scheduler loop to check queued windows immediately.
func (s *Scheduler) Wake() {
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

// Status reports whether a window is running and the next scheduled start
// of any schedule that has hosts.
func (s *Scheduler) Status() Status {
	schedules, err := db.ListSchedules()
	if err != nil {
		return s.StatusFor(nil, nil)
	}
	nodes, _ := db.ListNodes()
	return s.StatusFor(schedules, nodes)
}

// StatusFor builds Status reusing already-loaded schedules and nodes.
func (s *Scheduler) StatusFor(schedules []db.Schedule, nodes []db.Node) Status {
	s.mu.Lock()
	st := Status{Running: s.running, Current: s.current, Schedule: s.schedule, Queue: append([]QueuedWindow{}, s.queue...)}
	s.mu.Unlock()
	st.Paused, _ = db.IsPaused()
	used := schedulesInUse(nodes)
	var first time.Time
	for _, sch := range schedules {
		if !sch.Enabled || !used[sch.ID] {
			continue
		}
		next, err := nextStart(sch, now())
		if err != nil {
			continue
		}
		if first.IsZero() || next.Before(first) {
			first = next
			st.NextRun, st.NextSchedule = next.Format(time.RFC3339), sch.Name
		}
	}
	return st
}

// RunNow queues a manual window (outside the schedule) for the hosts of one
// schedule, or for all hosts when scheduleID is 0. It starts as soon as no
// window runs and the windows are not paused; queued reports whether it has
// to wait.
func (s *Scheduler) RunNow(scheduleID int, name string) (queued bool, err error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, q := range s.queue {
		if q.ScheduleID == scheduleID {
			return true, ErrQueued
		}
	}
	if len(s.queue) >= maxQueue {
		return true, ErrQueueFull
	}
	queued = s.running || len(s.queue) > 0
	s.queue = append(s.queue, QueuedWindow{scheduleID, name})
	select {
	case s.wake <- struct{}{}:
	default:
	}
	return queued, nil
}

// CancelQueued removes the queued window of a schedule (0: all hosts) and
// reports whether it was queued.
func (s *Scheduler) CancelQueued(scheduleID int) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, q := range s.queue {
		if q.ScheduleID == scheduleID {
			s.queue = slices.Delete(s.queue, i, i+1)
			return true
		}
	}
	return false
}

// nextQueued takes the first queued window, unless the windows are paused.
func (s *Scheduler) nextQueued() (QueuedWindow, bool) {
	if paused, err := db.IsPaused(); err != nil || paused {
		return QueuedWindow{}, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.queue) == 0 {
		return QueuedWindow{}, false
	}
	q := s.queue[0]
	s.queue = s.queue[1:]
	return q, true
}

// expireInterval is how often timed-out jobs are failed (a var for tests).
var expireInterval = time.Minute

// Start runs the scheduler until ctx ends; Done closes when it and its
// background checks and rollouts have stopped.
func (s *Scheduler) Start(ctx context.Context) {
	s.mu.Lock()
	s.ctx = ctx
	s.done = make(chan struct{})
	s.mu.Unlock()
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		wg.Wait()
		s.bgwg.Wait()
		close(s.done)
	}()
	// Expiry runs on its own: a window waiting for a foreign job must not stop
	// that job from expiring.
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(expireInterval)
		defer ticker.Stop()
		for {
			expired, err := db.ExpireJobs()
			if err != nil {
				log.Printf("Expiring jobs failed: %v", err)
			}
			for _, j := range expired {
				jobDone(j.ID)
				notify(webhooks.WebhookPayload{Event: "job_failed", Message: fmt.Sprintf("%s on %s failed: no result from the agent (timeout)", j.Action, j.Hostname)})
			}
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	go func() {
		defer wg.Done()
		ticker := time.NewTicker(time.Minute)
		defer ticker.Stop()
		var lastPurge, lastConditions time.Time
		for {
			if now().Sub(lastPurge) > time.Hour {
				lastPurge = now()
				if n, err := db.PurgeJobs(jobRetentionDays); err != nil {
					log.Printf("Purging old jobs failed: %v", err)
				} else if n > 0 {
					log.Printf("Purged %d jobs older than %d days", n, jobRetentionDays)
				}
				if err := db.PurgeAudit(auditRetentionDays); err != nil {
					log.Printf("Purging the audit log failed: %v", err)
				}
			}
			if conditionsDue(lastConditions) {
				lastConditions = now()
				checkConditions()
			}
			s.dailyCheck(ctx)
			s.autoAgentUpdate(ctx)
			// Queued manual windows run when no window runs any more.
			if q, ok := s.nextQueued(); ok && ctx.Err() == nil {
				started := now()
				s.run(ctx, true, q.ScheduleID, "")
				s.reportOpenedAndClosed(started, now(), nil)
				continue
			}
			select {
			case <-ctx.Done():
				return
			case <-s.wake:
			case <-ticker.C:
				s.runDue(ctx)
			}
		}
	}()
}

// runDue runs the windows that are due now, one after the other. A window
// that closes while another one runs is missed (and reported by run).
func (s *Scheduler) runDue(ctx context.Context) {
	schedules, err := db.ListSchedules()
	if err != nil {
		log.Printf("Reading schedules failed: %v", err)
		return
	}
	// Collect first: a window that closes while an earlier one runs must be
	// reported as missed by run, not silently skipped.
	type dueWindow struct {
		sch  db.Schedule
		date string
	}
	var list []dueWindow
	for _, sch := range schedules {
		if date, ok := due(sch, now()); ok {
			list = append(list, dueWindow{sch, date})
		}
	}
	// Rings: a predecessor due at the same time runs before its followers.
	depth := ringDepths(schedules)
	slices.SortStableFunc(list, func(a, b dueWindow) int { return depth[a.sch.ID] - depth[b.sch.ID] })
	inList := make(map[int]bool, len(list))
	for _, w := range list {
		inList[w.sch.ID] = true
	}
	for _, w := range list {
		sch, date := w.sch, w.date
		started := now()
		// An aborted window (no schedule or node list) is retried on the
		// next tick instead of being recorded as done.
		if s.run(ctx, false, sch.ID, date) {
			if err := db.MarkScheduleDone(sch.ID, date, s.lastFailed); err != nil {
				log.Printf("Recording window %s of %q failed: %v", date, sch.Name, err)
			}
		}
		if ctx.Err() != nil {
			return
		}
		s.reportOpenedAndClosed(started, now(), inList)
	}
}

// Done is closed when the goroutine started by Start has exited.
func (s *Scheduler) Done() <-chan struct{} { return s.done }

// skipReason says why a node is not patched in this window, or "".
func skipReason(n db.Node, online bool, windowStart time.Time) string {
	switch {
	case n.Excluded:
		return "excluded"
	case !online:
		return "offline"
	case n.LastPatchAt != nil && !n.LastPatchAt.Before(windowStart) && (!n.RebootRequired || !n.AutoReboot):
		return "already patched"
	}
	return ""
}

// patchNode patches one node and reboots it when required. kind is ok,
// rebooted, skipped or failed; err is set only when ctx ended.
func patchNode(ctx context.Context, n db.Node, scheduleID int, start time.Time) (kind, msg string, err error) {
	fresh, gerr := db.GetNode(n.ID)
	if errors.Is(gerr, sql.ErrNoRows) {
		return "skipped", "deleted", nil
	}
	if gerr == nil {
		n = fresh
	}
	if scheduleID != 0 && n.ScheduleID != scheduleID {
		return "skipped", "moved off this schedule", nil
	}
	switch reason := skipReason(n, isOnline(n.ID), start); reason {
	case "":
	case "already patched":
		// e.g. the window resumed after the control plane rebooted itself
		return "ok", "", nil
	default:
		return "skipped", reason, nil
	}

	job := db.Job{}
	if n.LastPatchAt == nil || n.LastPatchAt.Before(start) {
		slow := time.AfterFunc(slowPatchAfter(n.ID), func() {
			notify(webhooks.WebhookPayload{Event: "job_slow", Message: "Patching " + n.Name() + " takes longer than usual"})
		})
		job, err = waitForJob(ctx, n, "apply_updates", patchTimeout)
		slow.Stop()
		if err != nil {
			return "", "", err
		}
		if job.State != "ok" {
			if strings.HasPrefix(job.Error, preflightPrefix) {
				return "skipped", job.Error, nil
			}
			return "failed", job.Error, nil
		}
	}

	needsReboot := (job.RebootNeeded != nil && *job.RebootNeeded) || (job.ID == "" && n.RebootRequired)
	if !needsReboot || !n.AutoReboot {
		return "ok", "", nil
	}
	rj, err := waitForJob(ctx, n, "reboot", rebootTimeout)
	if err != nil {
		return "", "", err
	}
	if rj.State != "ok" {
		return "failed", "reboot " + rj.Error, nil
	}
	return "rebooted", "", nil
}

// waitWhilePaused blocks while the window is paused. It returns false when
// ctx ended or the window closed during the pause.
func (s *Scheduler) waitWhilePaused(ctx context.Context, end time.Time) bool {
	logged := false
	for {
		paused, err := db.IsPaused()
		if err == nil && !paused {
			return true
		}
		// A failed read keeps waiting: the window may be paused.
		if err != nil {
			log.Printf("Window: cannot read the pause state: %v", err)
		} else if !logged {
			log.Print("Window: paused")
			logged = true
		}
		if now().After(end.Add(-10 * time.Minute)) {
			return false
		}
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pollInterval):
		}
	}
}

// reserve marks the window as running once no agent rollout runs. Both
// sides check and reserve under rolloutMu, so a window and a rollout never
// overlap; the window waits for a running rollout.
func (s *Scheduler) reserve(ctx context.Context) bool {
	for {
		rolloutMu.Lock()
		if !rollout.Running {
			s.setCurrent(true, "")
			rolloutMu.Unlock()
			return true
		}
		rolloutMu.Unlock()
		select {
		case <-ctx.Done():
			return false
		case <-time.After(pollInterval):
		}
	}
}

func (s *Scheduler) isRunning() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.running
}

func (s *Scheduler) setCurrent(running bool, host string) {
	s.mu.Lock()
	s.running, s.current = running, host
	if !running {
		s.schedule = ""
	}
	s.mu.Unlock()
}

// run patches the nodes of a schedule (all nodes for a manual window with
// scheduleID 0) in slot order, one at a time. It reports whether the window
// reached its end (all hosts handled, the window closed or the failure limit
// stopped it).
func (s *Scheduler) run(ctx context.Context, manual bool, scheduleID int, wantDate string) bool {
	s.lastFailed = 0
	if !s.reserve(ctx) {
		return false
	}
	defer s.setCurrent(false, "")

	set := db.Schedule{Name: "all hosts"}
	if scheduleID != 0 {
		var err error
		if set, err = db.GetSchedule(scheduleID); err != nil {
			log.Printf("Window: cannot read schedule %d: %v", scheduleID, err)
			return false
		}
	}
	// Checked on the schedule as it is now: its predecessor may have changed
	// while earlier windows ran. Manual windows ignore rings.
	if !manual {
		if reason := ringBlocked(set, wantDate); reason != "" {
			// Retried on every tick while the window is open (the predecessor
			// may still finish); the notice goes out once per day.
			if first, err := db.ClaimBlocked(set.ID, wantDate); err == nil && first {
				log.Printf("Window %q (%s) blocked: %s", set.Name, wantDate, reason)
				notify(webhooks.WebhookPayload{Event: "window_blocked", Message: fmt.Sprintf("Patch window %q of %s is not started: %s.", set.Name, wantDate, reason)})
			}
			return false
		}
	}
	s.mu.Lock()
	s.schedule = set.Name
	s.mu.Unlock()
	all, err := db.ListNodes()
	if err != nil {
		log.Printf("Window: cannot list nodes: %v", err)
		return false
	}
	var nodes []db.Node
	for _, n := range all {
		switch {
		case set.Kind == db.KindContainers:
			if n.ContainerMode == "schedule" && n.ContainerScheduleID != nil && *n.ContainerScheduleID == scheduleID {
				nodes = append(nodes, n)
			}
		case scheduleID == 0 || n.ScheduleID == scheduleID:
			nodes = append(nodes, n)
		}
	}
	if len(nodes) == 0 {
		log.Printf("Window %q: no hosts on this schedule", set.Name)
		return true
	}
	// A scheduled window may have waited for an agent rollout or another
	// schedule's window: it only runs if the schedule still allows it
	// (inside the window, enabled, no blackout date).
	// Sample once so due() and openWindow() see the same instant.
	t := now()
	if date, ok := due(set, t); !manual && (!ok || date != wantDate) {
		log.Printf("Window %q: no longer due after waiting; not started", set.Name)
		notify(webhooks.WebhookPayload{Event: "window_missed", Message: fmt.Sprintf("Patch window %q was not started: it ended or was disabled while another window or agent update ran.", set.Name)})
		return false
	}
	start, end, open := openWindow(set, t)
	if !manual && !open { // it closed in this very moment
		log.Printf("Window %q: closed before it could start", set.Name)
		return false
	}
	if manual {
		start, end = t, t.Add(3*time.Hour)
	}
	if wait := reconnectGrace - now().Sub(startedAt); wait > 0 {
		log.Printf("Window: waiting %v for agents to reconnect", wait.Round(time.Second))
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
		}
	}
	log.Printf("Window %q started (manual=%v) for %d nodes", set.Name, manual, len(nodes))
	if set.Kind == db.KindContainers {
		return s.runContainerWindow(ctx, set, nodes, end)
	}

	// The control host goes last; failed hosts get one retry before it.
	var first []db.Node
	var control []db.Node
	for _, n := range nodes {
		if ControlHost != "" && n.Hostname == ControlHost {
			control = append(control, n)
			continue
		}
		first = append(first, n)
	}

	var ok, rebooted, failed, skipped, recovered []string
	done := map[string]bool{}
	firstErr := map[string]string{}
	var retry []db.Node
	consecutiveFailures, stopReason := 0, ""
	// No new host starts in the last 10 minutes; started work always
	// finishes, including the container step after a host patch.
	// Clamp for legacy schedules shorter than 10 minutes so host 0 can start.
	cutoff := end.Add(-10 * time.Minute)
	if cutoff.Before(start) {
		cutoff = start
	}
	pastCutoff := func() bool { return now().After(cutoff) }
	// Container steps run in the background, so one host with many
	// containers cannot hold up the patching of the others.
	containerUpdates := map[string]int{}
	var containerFailed []string
	var lastContainerChange time.Time
	inFlight := 0 // a running step may be restarting the proxy right now
	var cmu sync.Mutex
	var cwg sync.WaitGroup
	defer cwg.Wait()
	recentContainerChange := func() bool {
		cmu.Lock()
		defer cmu.Unlock()
		return inFlight > 0 || now().Sub(lastContainerChange) < containerReconnect
	}
	record := func(n db.Node, kind, msg string, canRetry bool) {
		name := n.Name()
		if firstErr[n.ID] != "" && (kind == "ok" || kind == "rebooted") {
			recovered = append(recovered, name)
		}
		switch kind {
		case "failed":
			// Two failures in a row stop the window. A failed retry does
			// not count: the host already counted once, and a single broken
			// host must not stop the hosts after it (the control host).
			if firstErr[n.ID] != "" {
				failed = append(failed, name+": "+msg)
				break
			}
			if consecutiveFailures++; consecutiveFailures >= 2 && stopReason == "" {
				stopReason = "stopped after failures"
				notify(webhooks.WebhookPayload{Event: "window_paused", Message: "Patch window stopped after two consecutive failures, last: " + name + ": " + msg})
			}
			if canRetry {
				firstErr[n.ID] = msg
				retry = append(retry, n)
				return
			}
			failed = append(failed, name+": "+msg)
		case "skipped":
			if firstErr[n.ID] != "" { // only a successful retry clears a failure
				failed = append(failed, name+": "+firstErr[n.ID]+" (retry skipped: "+msg+")")
				break
			}
			skipped = append(skipped, name+" ("+msg+")")
		case "rebooted":
			consecutiveFailures = 0
			rebooted = append(rebooted, name)
		default:
			consecutiveFailures = 0
			ok = append(ok, name)
		}
		done[n.ID] = true
	}
	// pass handles list in order; false means ctx ended.
	pass := func(list []db.Node, canRetry bool) bool {
		for _, n := range list {
			if stopReason != "" {
				return true
			}
			if !s.waitWhilePaused(ctx, end) {
				if ctx.Err() != nil {
					return false
				}
				stopReason = "window ended"
				return true
			}
			if pastCutoff() {
				stopReason = "window ended"
				return true
			}
			if !isOnline(n.ID) && recentContainerChange() {
				awaitReconnect(ctx, n)
			}
			s.setCurrent(true, n.Hostname)
			kind, msg, err := patchNode(ctx, n, scheduleID, start)
			if err != nil {
				return false
			}
			record(n, kind, msg, canRetry)
			if kind != "ok" && kind != "rebooted" {
				continue
			}
			// Containers follow the host patch (and its reboot) by default.
			fresh, gerr := db.GetNode(n.ID)
			mode := effectiveContainerMode(fresh)
			if gerr != nil || (mode != "after_host" && mode != "check") || (!fresh.HasDocker() && !n.HasDocker()) {
				continue
			}
			action := "update_containers"
			if mode == "check" {
				action = "check_containers"
			}
			cwg.Add(1)
			cmu.Lock()
			inFlight++
			cmu.Unlock()
			go func(node db.Node, action string) {
				defer cwg.Done()
				updated, cmsg, err := containerStep(ctx, node, action)
				cmu.Lock()
				defer cmu.Unlock()
				inFlight--
				if err != nil {
					return // ctx ended
				}
				if updated > 0 {
					containerUpdates[node.Name()] += updated // display names are not unique
					lastContainerChange = now()
				}
				if cmsg != "" {
					containerFailed = append(containerFailed, node.Name()+": "+cmsg)
				}
			}(fresh, action)
		}
		return true
	}

	if !pass(first, true) {
		return false
	}
	if len(retry) > 0 && stopReason == "" {
		list := retry
		retry = nil
		log.Printf("Window: retrying %d failed host(s)", len(list))
		if !pass(list, false) {
			return false
		}
	}
	// Container steps finish before the control host reboots the server.
	// A control host reached in time is patched even when they run long.
	if !pastCutoff() {
		pastCutoff = func() bool { return false }
	}
	controlDecided()
	cwg.Wait()
	if ctx.Err() != nil {
		return false
	}
	// The control host goes last and gets its own retry after the others.
	if !pass(control, true) {
		return false
	}
	if len(retry) > 0 && stopReason == "" {
		list := retry
		retry = nil
		if !pass(list, false) {
			return false
		}
	}
	for _, n := range nodes {
		switch {
		case done[n.ID]:
		case firstErr[n.ID] != "":
			failed = append(failed, n.Name()+": "+firstErr[n.ID])
		default:
			skipped = append(skipped, n.Name()+" ("+stopReason+")")
		}
	}

	msg := fmt.Sprintf("Patch window %q done: %d ok, %d rebooted, %d failed, %d skipped.", set.Name, len(ok), len(rebooted), len(failed), len(skipped))
	if len(failed) > 0 {
		msg += " Failed: " + strings.Join(failed, "; ") + "."
	}
	if len(skipped) > 0 {
		msg += " Skipped: " + strings.Join(skipped, ", ") + "."
	}
	if len(recovered) > 0 {
		msg += " Recovered on retry: " + strings.Join(recovered, ", ") + "."
	}
	cwg.Wait()
	if ctx.Err() != nil {
		return false
	}
	msg += containerSummary(containerUpdates, containerFailed)
	s.lastFailed = len(failed)
	log.Printf("%q", msg)
	notify(webhooks.WebhookPayload{Event: "window_summary", Message: msg})
	// Do not certify a paused/cutoff-expired window that patched zero hosts as
	// a clean ring predecessor pass.
	if stopReason == "window ended" && len(ok)+len(rebooted) == 0 && len(failed) == 0 {
		return false
	}
	return true
}
