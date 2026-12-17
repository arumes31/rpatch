// Package patching sends jobs to agents, records their results and runs the
// nightly patch window: one host at a time, patch, then reboot if required.
package patching

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/models"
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

// slowPatchAfter is when a patch counts as unusually slow for this node:
// three times its longest recent run plus 10 minutes, between 30 and 95
// minutes. It only triggers a notice; the window keeps waiting up to
// patchTimeout, so it never moves on while the agent may still be patching.
func slowPatchAfter(nodeID string) time.Duration {
	longest, err := db.LongestPatch(nodeID)
	if err != nil || longest <= 0 {
		return patchTimeout
	}
	return min(max(3*longest+10*time.Minute, minPatchWait), patchTimeout)
}

// Dispatch records a job and sends it to the node.
func Dispatch(nodeID, action, trigger string) (string, error) {
	return dispatch(nodeID, action, trigger, "")
}

// DispatchContainer starts update_containers on a node for one container
// ("Update now"); name must match db.ValidContainerName.
func DispatchContainer(nodeID, name, trigger string) (string, error) {
	if !db.ValidContainerName.MatchString(name) {
		return "", fmt.Errorf("invalid container name %q", name)
	}
	if n, err := db.GetNode(nodeID); err != nil {
		return "", err
	} else if !n.HasContainer(name) {
		return "", ErrUnknownContainer
	}
	return dispatch(nodeID, "update_containers", trigger, name)
}

func dispatch(nodeID, action, trigger, only string) (string, error) {
	if !Actions[action] {
		return "", fmt.Errorf("unknown action %q", action)
	}
	if !isOnline(nodeID) {
		return "", ErrOffline
	}
	if open, err := db.OpenJob(nodeID); err != nil {
		return "", err
	} else if open != "" {
		return open, ErrBusy
	}
	node, err := db.GetNode(nodeID)
	if err != nil {
		return "", err
	}
	cmd := models.CommandPayload{Action: action}
	if db.IsContainerAction(action) {
		if !node.HasDocker() {
			return "", ErrNoDocker
		}
		if cmd.Packages, err = containerOptions(nodeID, only); err != nil {
			return "", err
		}
	}
	id, err := db.CreateJob(nodeID, action, trigger, node.BootID)
	if errors.Is(err, db.ErrNodeBusy) { // lost a race against another dispatch
		open, oerr := db.OpenJob(nodeID)
		if oerr != nil {
			return "", oerr
		}
		if open != "" {
			return open, ErrBusy
		}
		// That job finished meanwhile: the node is free again.
		id, err = db.CreateJob(nodeID, action, trigger, node.BootID)
	}
	if err != nil {
		return "", err
	}
	cmd.ID = id
	if err := sendCommand(nodeID, cmd); err != nil {
		failJob(id, "could not send to agent: "+err.Error())
		return id, err
	}
	log.Printf("Job %s: %s sent to %s (%s)", id, action, node.Hostname, trigger)
	return id, nil
}

// waitPoll is how often Wait re-reads a job without being woken: results
// recorded by another code path (another server process, a manual database
// change) are noticed this late.
var waitPoll = 30 * time.Second

// jobWatch wakes the waiters of one job: ch is closed when the job finished.
type jobWatch struct {
	ch      chan struct{}
	waiters int
}

var (
	jobWatchMu sync.Mutex
	jobWatches = map[string]*jobWatch{}
)

// watchJob returns a channel that is closed when jobDone(id) runs, and a
// function that must be called once the caller stops waiting.
func watchJob(id string) (<-chan struct{}, func()) {
	jobWatchMu.Lock()
	defer jobWatchMu.Unlock()
	w := jobWatches[id]
	if w == nil {
		w = &jobWatch{ch: make(chan struct{})}
		jobWatches[id] = w
	}
	w.waiters++
	return w.ch, func() {
		jobWatchMu.Lock()
		defer jobWatchMu.Unlock()
		if w.waiters--; w.waiters == 0 && jobWatches[id] == w {
			delete(jobWatches, id)
		}
	}
}

// jobDone wakes everyone waiting for the given jobs.
func jobDone(ids ...string) {
	jobWatchMu.Lock()
	defer jobWatchMu.Unlock()
	for _, id := range ids {
		if w := jobWatches[id]; w != nil {
			close(w.ch)
			delete(jobWatches, id)
		}
	}
}

// failJob marks an open job as failed and wakes its waiters.
func failJob(id, reason string) {
	_ = db.FailJob(id, reason)
	jobDone(id)
}

// Wait returns when the job finished or timeout passed; a timed-out job is
// marked failed. It is woken when a result is recorded and re-reads the job
// every waitPoll as a safety net.
func Wait(ctx context.Context, id string, timeout time.Duration) (db.Job, error) {
	return waitJob(ctx, id, timeout, true)
}

// waitJob is Wait; failOnTimeout false leaves a job still open at the
// timeout as it is (another window's job, which ExpireJobs ends).
func waitJob(ctx context.Context, id string, timeout time.Duration, failOnTimeout bool) (db.Job, error) {
	deadline := now().Add(timeout)
	logged := false
	for {
		// Watch before reading, so a result recorded in between still wakes us.
		woken, stop := watchJob(id)
		j, err := db.GetJob(id)
		if err == nil && (j.State == "ok" || j.State == "failed") {
			stop()
			return j, nil
		}
		if err != nil && !logged {
			log.Printf("Waiting for job %s: cannot read it: %v", id, err)
			logged = true
		}
		left := deadline.Sub(now())
		if left < 0 {
			stop()
			if !failOnTimeout {
				return j, nil
			}
			failJob(id, "timeout: no result within "+timeout.String())
			j, _ = db.GetJob(id)
			return j, nil
		}
		timer := time.NewTimer(min(waitPoll, left))
		select {
		case <-ctx.Done():
		case <-woken:
		case <-timer.C:
		}
		timer.Stop()
		stop()
		if ctx.Err() != nil {
			return j, ctx.Err()
		}
	}
}

// Result is an agent's job report (see the agent's ResultPayload).
type Result struct {
	JobID        string `json:"job_id"`
	Action       string `json:"action"`
	Success      bool   `json:"success"`
	Output       string `json:"output"`
	Error        string `json:"error"`
	RebootNeeded bool   `json:"reboot_needed"`
	Pending      int    `json:"pending"`
	// Container jobs (absent from older agents).
	ContainersPending int `json:"containers_pending"`
	ContainersUpdated int `json:"containers_updated"`
	// Packages lists pending upgrades after a check (absent from older agents).
	Packages json.RawMessage `json:"packages"`
}

// HandleResult stores a result reported by nodeID and reports whether the
// agent may drop its queued copy: true once stored, or when the result can
// never be stored (unknown job, another node's job); false on a database
// error, so the agent sends it again.
func HandleResult(nodeID string, r Result) bool {
	job, err := db.GetJob(r.JobID)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && job.NodeID != nodeID) {
		log.Printf("Ignoring result for unknown job %q from %q", r.JobID, nodeID) // #nosec G706 -- %q escapes control characters.
		return true
	}
	if err != nil {
		log.Printf("Loading job %q failed: %v", r.JobID, err) // #nosec G706 -- %q escapes control characters.
		return false
	}
	updated := 0
	if db.IsContainerAction(job.Action) {
		updated = max(r.ContainersUpdated, 0)
	}
	if err := db.RecordResult(nodeID, r.JobID, job.Action, r.Success, r.Error, finalOutput(job, r), r.RebootNeeded, r.Pending, containersPending(r), updated, packageList(r)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jobDone(r.JobID)
			return true // already completed
		}
		if db.IsUniqueViolation(err) {
			// A late reboot result for a job that timed out, while a newer job is open.
			log.Printf("Dropping late result of job %s: the node has a newer open job", r.JobID)
			return true
		}
		log.Printf("Recording result of job %s failed: %v", r.JobID, err)
		return false
	}
	jobDone(r.JobID)
	if !r.Success {
		notify(webhooks.WebhookPayload{Event: "job_failed", Message: fmt.Sprintf("%s on %s failed: %s", job.Action, job.Hostname, r.Error), JobID: r.JobID, NodeMac: nodeID})
	}
	return true
}

// finalOutput is the output stored for a finished job. The agent's result
// carries only the end of a long output; when the output streamed while the
// patch ran is complete (it ends the same way), that full log is kept.
func finalOutput(job db.Job, r Result) string {
	end := strings.TrimPrefix(r.Output, "…")
	if len(end) > 512 {
		end = end[len(end)-512:]
	}
	if job.Action == "apply_updates" && len(job.Output) > len(r.Output) && strings.HasSuffix(job.Output, end) {
		return job.Output
	}
	// The stream stopped at the size limit: keep its start, add the reported end.
	if job.Action == "apply_updates" && len(job.Output) >= db.MaxJobOutput-(16<<10) && len(job.Output) > len(r.Output) {
		const marker = "\n… (output shortened) …\n"
		tail := strings.TrimPrefix(r.Output, "…")
		if len(tail) > 64<<10 {
			tail = strings.ToValidUTF8(tail[len(tail)-64<<10:], "")
		}
		head := job.Output
		if room := db.MaxJobOutput - len(marker) - len(tail); len(head) > room {
			head = strings.ToValidUTF8(head[:room], "")
		}
		return head + marker + tail
	}
	return r.Output
}

// packageList keeps a check's package list if it is a well-formed JSON
// array of at most 500 entries. A report that is present but rejected marks
// the list unknown ("null"); an absent one (older agents) keeps it.
func packageList(r Result) []byte {
	var list []struct {
		Name     string `json:"name"`
		From     string `json:"from,omitempty"`
		To       string `json:"to,omitempty"`
		Security bool   `json:"security,omitempty"`
	}
	if r.Action != "check_updates" || len(r.Packages) == 0 || string(r.Packages) == "null" {
		return nil
	}
	if json.Unmarshal(r.Packages, &list) != nil || list == nil || len(list) > 500 {
		return []byte("null")
	}
	out, err := json.Marshal(list) // re-encoded: only the known fields are stored
	if err != nil {
		return nil
	}
	return out
}

func containersPending(r Result) int {
	if r.Success && db.IsContainerAction(r.Action) {
		return r.ContainersPending
	}
	return -1
}

// containerOptions encodes the container settings, the node's excluded
// containers and the container to update alone (only, may be "") as
// "key=value" entries for the signed Packages field of a container command
// (see the agent's containers.ParseOptions). Older agents ignore keep=,
// exclude= and only= and use cleanup=. Names are validated when stored, and
// again by the agent.
func containerOptions(nodeID, only string) ([]string, error) {
	c, err := db.GetContainerSettings()
	if err != nil {
		return nil, err
	}
	excl, err := db.ContainerExclusions(nodeID)
	if err != nil {
		return nil, err
	}
	opts := []string{
		"cleanup=" + strconv.FormatBool(c.KeepImages <= 1),
		"keep=" + strconv.Itoa(c.KeepImages),
		"include_stopped=" + strconv.FormatBool(c.IncludeStopped),
		"revive_stopped=" + strconv.FormatBool(c.ReviveStopped),
		"label_enable=" + strconv.FormatBool(c.LabelEnable),
		"stop_timeout=" + strconv.Itoa(c.StopTimeout),
	}
	for _, name := range excl[nodeID] {
		opts = append(opts, "exclude="+name)
	}
	if only != "" {
		opts = append(opts, "only="+only)
	}
	return opts, nil
}

const (
	containerTimeout = 185 * time.Minute // the agent's 180 plus margin
	containerCheck   = 35 * time.Minute
	// After a container step changed something (it may have restarted the
	// reverse proxy agents connect through), an offline host gets this long
	// to come back before the window skips it.
	containerReconnect = 3 * time.Minute
)

// dockerStartWait is how long to wait before retrying a container job that
// found no Docker daemon yet (right after a reboot).
var dockerStartWait = time.Minute

// containerStep runs a container job on n and waits for it. It returns the
// number of updated containers and an error text for the summary; err is
// set only when ctx ended. Container failures never count toward the
// window's failure stop or retry.
func containerStep(ctx context.Context, n db.Node, action string) (int, string, error) {
	timeout := containerTimeout
	if action == "check_containers" {
		timeout = containerCheck
	}
	job, err := waitForJob(ctx, n, action, timeout)
	if err != nil {
		return 0, "", err
	}
	// Right after a reboot the Docker daemon (or the agent's first Docker
	// probe) may not be ready yet: retry once.
	if job.State != "ok" && (strings.Contains(job.Error+job.Output, "listing containers") || strings.Contains(job.Error, ErrNoDocker.Error())) {
		log.Printf("Window: Docker on %s not ready; retrying %s once", n.Hostname, action)
		select {
		case <-ctx.Done():
			return 0, "", ctx.Err()
		case <-time.After(dockerStartWait):
		}
		if job, err = waitForJob(ctx, n, action, timeout); err != nil {
			return 0, "", err
		}
	}
	updated := job.ContainersUpdated
	if job.State != "ok" {
		return updated, job.Error, nil
	}
	return updated, "", nil
}

// effectiveContainerMode is the node's container mode; "schedule" without a
// schedule (its schedule was deleted concurrently) counts as "after_host".
func effectiveContainerMode(n db.Node) string {
	if n.ContainerMode == "schedule" && n.ContainerScheduleID == nil {
		return "after_host"
	}
	return n.ContainerMode
}

// awaitReconnect waits up to containerReconnect for n to come back online.
func awaitReconnect(ctx context.Context, n db.Node) {
	deadline := now().Add(containerReconnect)
	for !isOnline(n.ID) && now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// clip returns s cut to at most n characters (VARCHAR(n) counts characters).
func clip(s string, n int) string {
	if r := []rune(s); len(r) > n {
		return string(r[:n])
	}
	return s
}

// HandleHeartbeat stores an agent's heartbeat and completes pending reboots
// of a node that came back with a new boot ID.
func HandleHeartbeat(nodeID string, p models.HeartbeatPayload) {
	metrics := []byte(p.Metrics)
	if len(metrics) == 0 {
		metrics = nil // older agents send none: keep the stored metrics
	} else if !json.Valid(metrics) {
		log.Printf("Ignoring invalid metrics of %q", nodeID) // #nosec G706 -- %q escapes control characters.
		metrics = nil
	}
	var skew *int
	if p.Time > 0 {
		d := int(max(min(p.Time-now().Unix(), 1<<30), -1<<30))
		skew = &d
	}
	// Clipped to the column sizes: an overlong value would make the whole upsert fail.
	confirmed, err := db.UpdateHeartbeat(nodeID, clip(p.Hostname, 255), clip(p.OS, 100), clip(p.OSVersion, 100),
		clip(p.Kernel, 100), clip(p.BootID, 64), clip(p.AgentVersion, 50), p.RebootNeeded, metrics, skew)
	if err != nil {
		log.Printf("Failed to update node status for %q: %v", nodeID, err) // #nosec G706 -- %q escapes control characters.
	}
	jobDone(confirmed...)
}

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
	// shortcut: the queue is lost on a server restart; store it in the database if that matters.
	queue []QueuedWindow
	wake  chan struct{} // a window was queued
	done  chan struct{}
	// lastFailed is the number of failed hosts of the last run (read by
	// runDue, on the scheduler's goroutine).
	lastFailed int
	checking   atomic.Bool // a daily update check runs
}

// Default is the process-wide scheduler.
var Default = &Scheduler{wake: make(chan struct{}, 1)}

// NextRun returns the next start of an enabled schedule, or "".
func NextRun(sch db.Schedule) string {
	if !sch.Enabled {
		return ""
	}
	next, err := nextStart(sch, now())
	if err != nil {
		return ""
	}
	return next.Format(time.RFC3339)
}

// Status reports whether a window is running and the next scheduled start
// of any schedule that has hosts.
func (s *Scheduler) Status() Status {
	s.mu.Lock()
	st := Status{Running: s.running, Current: s.current, Schedule: s.schedule, Queue: append([]QueuedWindow{}, s.queue...)}
	s.mu.Unlock()
	st.Paused, _ = db.IsPaused()
	schedules, err := db.ListSchedules()
	if err != nil {
		return st
	}
	nodes, _ := db.ListNodes()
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

// Start runs the scheduler until ctx ends; Done closes when it stopped.
func (s *Scheduler) Start(ctx context.Context) {
	s.done = make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() { wg.Wait(); close(s.done) }()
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
				notify(webhooks.WebhookPayload{Event: "job_failed", Message: fmt.Sprintf("%s on %s failed: no result from the agent (timeout)", j.Action, j.Hostname), JobID: j.ID, NodeMac: j.NodeID})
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
		var lastPurge, lastConditions, lastAgentUpdate time.Time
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
			lastAgentUpdate = autoAgentUpdate(ctx, lastAgentUpdate)
			// Queued manual windows run when no window runs any more.
			if q, ok := s.nextQueued(); ok && ctx.Err() == nil {
				started := now()
				s.run(ctx, true, q.ScheduleID, "")
				s.reportOpenedAndClosed(started, now())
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
		s.reportOpenedAndClosed(started, now())
	}
}

// ringDepths returns the number of predecessors (rings) of each schedule.
func ringDepths(schedules []db.Schedule) map[int]int {
	byID := map[int]db.Schedule{}
	for _, sch := range schedules {
		byID[sch.ID] = sch
	}
	out := map[int]int{}
	for _, sch := range schedules {
		d := 0
		// Bounded: a cycle must not loop forever.
		for p := sch.AfterScheduleID; p != nil && d < len(schedules); p = byID[*p].AfterScheduleID {
			d++
		}
		out[sch.ID] = d
	}
	return out
}

// ringBlocked says why a window of sch on date must not start because of
// its predecessor (rings), or "".
// shortcut: compares the predecessor's local date with sch's; schedules in timezones a date apart may block a day; store the window end time if that matters.
func ringBlocked(sch db.Schedule, date string) string {
	if sch.AfterScheduleID == nil {
		return ""
	}
	pred, err := db.GetSchedule(*sch.AfterScheduleID)
	if err != nil {
		return "its predecessor schedule cannot be read"
	}
	return ringReason(pred, date)
}

func ringReason(pred db.Schedule, date string) string {
	switch {
	case pred.LastRunDate == nil || *pred.LastRunDate != date:
		return fmt.Sprintf("%q has not completed a window on %s", pred.Name, date)
	case pred.LastRunFailed > 0:
		return fmt.Sprintf("%d host(s) failed in the window of %q", pred.LastRunFailed, pred.Name)
	}
	return ""
}

// schedulesInUse returns the IDs of the schedules that have hosts.
func schedulesInUse(nodes []db.Node) map[int]bool {
	used := map[int]bool{}
	for _, n := range nodes {
		used[n.ScheduleID] = true
		if n.ContainerMode == "schedule" && n.ContainerScheduleID != nil {
			used[*n.ContainerScheduleID] = true
		}
	}
	return used
}

// reportOpenedAndClosed sends window_missed for windows that opened and
// closed while another window ran from 'from' to 'to'. Windows still open
// are picked up by the next tick.
func (s *Scheduler) reportOpenedAndClosed(from, to time.Time) {
	schedules, err := db.ListSchedules()
	if err != nil {
		return
	}
	nodes, err := db.ListNodes()
	if err != nil {
		return
	}
	used := schedulesInUse(nodes)
	for _, sch := range schedules {
		if !sch.Enabled || !used[sch.ID] {
			continue
		}
		// The window of the day it would have opened on.
		start, end, err := window(sch, from)
		if err == nil && start.Before(from) {
			start, end, err = window(sch, from.AddDate(0, 0, 1))
		}
		date := start.Format("2006-01-02")
		if err != nil || start.Before(from) || !start.Before(to) || end.After(to) ||
			(sch.LastRunDate != nil && *sch.LastRunDate == date) || slices.Contains(sch.BlackoutDates, date) {
			continue
		}
		log.Printf("Window %q (%s): opened and closed while another window ran", sch.Name, date)
		notify(webhooks.WebhookPayload{Event: "window_missed", Message: fmt.Sprintf("Patch window %q of %s was not started: it opened and closed while another window ran.", sch.Name, date)})
	}
}

// Done is closed when the goroutine started by Start has exited.
func (s *Scheduler) Done() <-chan struct{} { return s.done }

// window returns the window that starts on t's date in the schedule's
// timezone. An end before the start is on the next day (23:00 to 02:00).
func window(set db.Schedule, t time.Time) (start, end time.Time, err error) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return start, end, err
	}
	t = t.In(loc)
	at := func(hhmm string, day int) (time.Time, error) {
		p, err := time.ParseInLocation("15:04", hhmm, loc)
		if err != nil {
			return time.Time{}, err
		}
		return time.Date(t.Year(), t.Month(), t.Day()+day, p.Hour(), p.Minute(), 0, 0, loc), nil
	}
	if start, err = at(set.WindowStart, 0); err != nil {
		return start, end, err
	}
	if end, err = at(set.WindowEnd, 0); err != nil {
		return start, end, err
	}
	// Past midnight is decided by the configured times (HH:MM compares as
	// text), not by the instants: a DST change can move a start past its end.
	if set.WindowEnd < set.WindowStart {
		end, _ = at(set.WindowEnd, 1)
	}
	if !end.After(start) {
		return start, end, errors.New("window is empty (equal times, or lost in a clock change)")
	}
	return start, end, nil
}

// openWindow returns the window that is open at t: the one that started
// today, or yesterday's when it runs past midnight.
func openWindow(set db.Schedule, t time.Time) (start, end time.Time, ok bool) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return start, end, false
	}
	for _, day := range []int{0, -1} {
		// Calendar days in the window's timezone, not 24h steps (DST).
		start, end, err = window(set, t.In(loc).AddDate(0, 0, day))
		if err == nil && !t.Before(start) && t.Before(end) {
			return start, end, true
		}
	}
	return start, end, false
}

// due reports whether a window of the schedule should run now, and the date
// it started on.
func due(set db.Schedule, t time.Time) (string, bool) {
	start, _, ok := openWindow(set, t)
	if !ok || !set.Enabled {
		return "", false
	}
	date := start.Format("2006-01-02")
	if (set.LastRunDate != nil && *set.LastRunDate == date) || slices.Contains(set.BlackoutDates, date) {
		return date, false
	}
	return date, true
}

// nextStart returns the start of the window that is due now, or else of
// the next one, skipping blackout dates.
func nextStart(set db.Schedule, t time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return time.Time{}, err
	}
	if _, ok := due(set, t); ok {
		start, _, _ := openWindow(set, t)
		return start, nil
	}
	local := t.In(loc)
	for day := 0; day < 400; day++ {
		// Calendar days in the window's timezone: 24h steps skip or repeat
		// a date around DST changes.
		start, _, err := window(set, local.AddDate(0, 0, day))
		if err != nil {
			if set.WindowStart == set.WindowEnd {
				return start, err
			}
			continue // this date's window is lost in a clock change
		}
		if slices.Contains(set.BlackoutDates, start.Format("2006-01-02")) {
			continue
		}
		if day > 0 || t.Before(start) {
			return start, nil
		}
	}
	return time.Time{}, errors.New("no window in the next 400 days")
}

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

// waitForJob dispatches action, or adopts a job that is already open (for
// example after a control-plane restart), and waits for it.
func waitForJob(ctx context.Context, n db.Node, action string, timeout time.Duration) (db.Job, error) {
	id, err := Dispatch(n.ID, action, "schedule")
	if errors.Is(err, ErrBusy) {
		if open, gerr := db.GetJob(id); gerr == nil && open.Action == action {
			log.Printf("Window: %s already runs %s as job %s; waiting for it", n.Hostname, action, id)
			return Wait(ctx, id, timeout)
		}
		log.Printf("Window: %s is busy with job %s; waiting before %s", n.Hostname, id, action)
		// The foreign job may be a container update: wait as long as
		// ExpireJobs gives one, and never fail it here.
		if _, err := waitJob(ctx, id, containerTimeout+5*time.Minute, false); err != nil {
			return db.Job{}, err
		}
		id, err = Dispatch(n.ID, action, "schedule")
	}
	if err != nil {
		return db.Job{ID: id, State: "failed", Error: err.Error()}, nil
	}
	return Wait(ctx, id, timeout)
}

// patchNode patches one node and reboots it when required. kind is ok,
// rebooted, skipped or failed; err is set only when ctx ended.
func patchNode(ctx context.Context, n db.Node, start time.Time) (kind, msg string, err error) {
	if fresh, gerr := db.GetNode(n.ID); gerr == nil {
		n = fresh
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
			notify(webhooks.WebhookPayload{Event: "job_slow", Message: "Patching " + n.Name() + " takes longer than usual", NodeMac: n.ID})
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
	// The window must still be the one collected (not the next day's).
	if date, ok := due(set, now()); !manual && (!ok || date != wantDate) {
		log.Printf("Window %q: no longer due after waiting; not started", set.Name)
		notify(webhooks.WebhookPayload{Event: "window_missed", Message: fmt.Sprintf("Patch window %q was not started: it ended or was disabled while another window or agent update ran.", set.Name)})
		return false
	}
	start, end, open := openWindow(set, now())
	if !manual && !open { // it closed in this very moment
		log.Printf("Window %q: closed before it could start", set.Name)
		return false
	}
	if manual {
		start, end = now(), now().Add(3*time.Hour)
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
	cutoff := end.Add(-10 * time.Minute)
	pastCutoff := func() bool { return now().After(cutoff) }
	// Container steps run in the background, so one host with many
	// containers cannot hold up the patching of the others.
	containerUpdates := map[string]int{}
	var containerFailed []string
	var lastContainerChange time.Time
	inFlight := 0 // a running step may be restarting the proxy right now
	var cmu sync.Mutex
	var cwg sync.WaitGroup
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
			kind, msg, err := patchNode(ctx, n, start)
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
	log.Print(msg)
	notify(webhooks.WebhookPayload{Event: "window_summary", Message: msg})
	return true
}

// containerSummary is the container part of a window summary.
func containerSummary(updates map[string]int, failed []string) string {
	out := ""
	if len(updates) > 0 {
		total := 0
		var hosts []string
		for h, n := range updates {
			total += n
			hosts = append(hosts, fmt.Sprintf("%s (%d)", h, n))
		}
		slices.Sort(hosts)
		out += fmt.Sprintf(" Containers: %d updated on %s.", total, strings.Join(hosts, ", "))
	}
	if len(failed) > 0 {
		out += " Container failures: " + strings.Join(failed, "; ") + "."
	}
	return out
}

// runContainerWindow updates the containers of the hosts on a container
// schedule, one host at a time. Container failures never stop the window.
func (s *Scheduler) runContainerWindow(ctx context.Context, set db.Schedule, nodes []db.Node, end time.Time) bool {
	updates := map[string]int{}
	var failed, skipped []string
	stop := ""
	var lastChange time.Time
	for _, n := range nodes {
		if stop == "" && (!s.waitWhilePaused(ctx, end) || now().After(end.Add(-10*time.Minute))) {
			if ctx.Err() != nil {
				return false
			}
			stop = "window ended"
		}
		if stop != "" {
			skipped = append(skipped, n.Name()+" ("+stop+")")
			continue
		}
		if !isOnline(n.ID) && now().Sub(lastChange) < containerReconnect {
			awaitReconnect(ctx, n)
		}
		// The policy may have changed since the window started.
		if fresh, err := db.GetNode(n.ID); err == nil {
			n = fresh
		}
		switch {
		case effectiveContainerMode(n) != "schedule" || *n.ContainerScheduleID != set.ID:
			skipped = append(skipped, n.Name()+" (moved off this schedule)")
			continue
		case n.Excluded:
			skipped = append(skipped, n.Name()+" (excluded)")
			continue
		case !isOnline(n.ID):
			skipped = append(skipped, n.Name()+" (offline)")
			continue
		case !n.HasDocker():
			skipped = append(skipped, n.Name()+" (no Docker)")
			continue
		}
		s.setCurrent(true, n.Hostname+" (containers)")
		updated, msg, err := containerStep(ctx, n, "update_containers")
		if err != nil {
			return false
		}
		if updated > 0 {
			updates[n.Name()] += updated
			lastChange = now()
		}
		if msg != "" {
			failed = append(failed, n.Name()+": "+msg)
		}
	}
	msg := fmt.Sprintf("Container window %q done: %d host(s).", set.Name, len(nodes)-len(skipped))
	if len(updates) == 0 && len(failed) == 0 {
		msg += " No container updates."
	}
	msg += containerSummary(updates, failed)
	if len(skipped) > 0 {
		msg += " Skipped: " + strings.Join(skipped, ", ") + "."
	}
	s.lastFailed = len(failed)
	log.Print(msg)
	notify(webhooks.WebhookPayload{Event: "window_summary", Message: msg})
	return true
}
