package patching

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/arumes31/rpatch/server/internal/webhooks"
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
		if only != "" {
			if !node.HasContainer(only) {
				return "", ErrUnknownContainer
			}
		} else if !node.HasDocker() {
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
		if errors.Is(err, db.ErrNodeBusy) {
			return "", ErrBusy
		}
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
	if err := db.FailJob(id, reason); err != nil {
		log.Printf("Marking job %s failed (%s): %v", id, reason, err)
	}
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
		if left <= 0 {
			stop()
			if !failOnTimeout {
				return j, nil
			}
			reason := "timeout: no result within " + timeout.String()
			failJob(id, reason)
			if fresh, gerr := db.GetJob(id); gerr == nil {
				return fresh, nil
			}
			j.State, j.Error = "failed", reason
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
	if err := db.RecordResult(nodeID, r.JobID, job.Action, r.Success, r.Error, finalOutput(job, r), r.RebootNeeded, r.Pending, containersPending(job.Action, r), updated, packageList(job.Action, r)); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			jobDone(r.JobID)
			return true // already completed
		}
		log.Printf("Recording result of job %s failed: %v", r.JobID, err)
		return false
	}
	jobDone(r.JobID)
	if !r.Success {
		notify(webhooks.WebhookPayload{Event: "job_failed", Message: fmt.Sprintf("%s on %s failed: %s", job.Action, job.Hostname, r.Error)})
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
func packageList(action string, r Result) []byte {
	var list []struct {
		Name     string `json:"name"`
		From     string `json:"from,omitempty"`
		To       string `json:"to,omitempty"`
		Security bool   `json:"security,omitempty"`
	}
	if action != "check_updates" || len(r.Packages) == 0 || string(r.Packages) == "null" {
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

func containersPending(action string, r Result) int {
	if r.Success && db.IsContainerAction(action) {
		return r.ContainersPending
	}
	return -1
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
	confirmed, err := db.UpdateHeartbeat(nodeID, db.Clip(p.Hostname, 255), db.Clip(p.OS, 100), db.Clip(p.OSVersion, 100),
		db.Clip(p.Kernel, 100), db.Clip(p.BootID, 64), db.Clip(p.AgentVersion, 50), p.RebootNeeded, metrics, skew)
	if err != nil {
		log.Printf("Failed to update node status for %q: %v", nodeID, err) // #nosec G706 -- %q escapes control characters.
	}
	jobDone(confirmed...)
}
