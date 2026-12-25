package patching

import (
	"context"
	"errors"
	"log"
	"os"
	"strconv"
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

// AgentVersion is the version of the agent binaries this server hands out
// (set from the build; the agents are built from the same commit).
var AgentVersion = "dev"

// agentWait is how long a node may take to come back with the new version;
// longer than the agent's 5-minute download timeout.
var agentWait = 6 * time.Minute

// RolloutStatus describes the running or last agent update.
type RolloutStatus struct {
	Running bool     `json:"running"`
	Target  string   `json:"target"`
	Current string   `json:"current"`
	Updated []string `json:"updated"`
	Failed  string   `json:"failed,omitempty"`
	// failedAt is when the update failed; the automatic update pauses from it.
	failedAt time.Time
}

var (
	rolloutMu sync.Mutex
	rollout   = RolloutStatus{Updated: []string{}}
)

// ErrRolloutBusy is returned while an agent update or a window runs.
var ErrRolloutBusy = errors.New("an agent update or patch window is running")

// Rollout returns the state of the agent update.
func Rollout() RolloutStatus {
	rolloutMu.Lock()
	defer rolloutMu.Unlock()
	st := rollout
	st.Updated = append([]string{}, rollout.Updated...)
	return st
}

// AutoAgentUpdate (RPATCH_AGENT_AUTO_UPDATE) lets the scheduler start the
// agent update on its own when an online agent runs another version.
var AutoAgentUpdate, _ = strconv.ParseBool(os.Getenv("RPATCH_AGENT_AUTO_UPDATE"))

// autoUpdateRetry is the pause after a failed agent update before the
// scheduler tries again; each try at a stuck host sends a job_failed notice.
const autoUpdateRetry = 6 * time.Hour

// autoUpdateDue reports whether the scheduler may start an agent update at
// t: none runs, and the last one (manual or automatic) succeeded or failed
// long enough ago.
// shortcut: the pause is kept in memory, so a server restart retries a failed update at once; store it if restarts are frequent.
func autoUpdateDue(st RolloutStatus, t time.Time) bool {
	return !st.Running && (st.Failed == "" || t.Sub(st.failedAt) >= autoUpdateRetry)
}

// autoAgentUpdate starts the agent update when it is switched on and an
// online agent runs another version. It waits for a running daily check,
// whose jobs would make the update fail at a busy host.
// shortcut: the update stops at the first failing host, so hosts behind it stay outdated until it is fixed (agent_outdated reports them); skip failing hosts if that blocks too long.
func (s *Scheduler) autoAgentUpdate(ctx context.Context) {
	if !AutoAgentUpdate || AgentVersion == "" || AgentVersion == "dev" || s.checking.Load() || !autoUpdateDue(Rollout(), now()) {
		return
	}
	nodes, err := db.ListNodes()
	if err != nil {
		return
	}
	for _, n := range nodes {
		if n.AgentVersion != AgentVersion && isOnline(n.ID) {
			// A window that runs refuses the start; the next tick tries again.
			if startAgentUpdate(ctx, "schedule") == nil {
				log.Printf("Automatic agent update to %s started", AgentVersion)
			}
			return
		}
	}
}

// StartAgentUpdate updates every online agent that runs another version, one
// at a time in patch order with the control host last, and stops at the
// first host that does not come back with the new version.
func StartAgentUpdate(ctx context.Context) error { return startAgentUpdate(ctx, "manual") }

// startAgentUpdate is StartAgentUpdate with the trigger of its jobs.
func startAgentUpdate(ctx context.Context, trigger string) error {
	if AgentVersion == "" || AgentVersion == "dev" {
		return errors.New("this server has no release version to roll out")
	}
	rolloutMu.Lock()
	if rollout.Running || Default.isRunning() || Default.checking.Load() {
		rolloutMu.Unlock()
		return ErrRolloutBusy
	}
	rollout = RolloutStatus{Running: true, Target: AgentVersion, Updated: []string{}}
	Default.bgwg.Add(1)
	rolloutMu.Unlock()
	go func() {
		defer Default.bgwg.Done()
		failed := runRollout(ctx, trigger)
		rolloutMu.Lock()
		rollout.Running, rollout.Current, rollout.Failed, rollout.failedAt = false, "", failed, now()
		rolloutMu.Unlock()
	}()
	return nil
}

func runRollout(ctx context.Context, trigger string) (failed string) {
	nodes, err := db.ListNodes()
	if err != nil {
		return "cannot list nodes: " + err.Error()
	}
	var control []db.Node
	var order []db.Node
	for _, n := range nodes {
		if ControlHost != "" && n.Hostname == ControlHost {
			control = append(control, n)
		} else {
			order = append(order, n)
		}
	}
	for _, n := range append(order, control...) {
		if n.AgentVersion == AgentVersion || !isOnline(n.ID) {
			continue
		}
		rolloutMu.Lock()
		rollout.Current = n.Hostname
		rolloutMu.Unlock()
		if msg := updateOne(ctx, n, trigger); msg != "" {
			log.Printf("Agent update stopped at %s: %q", n.Hostname, msg)
			return n.Hostname + ": " + msg
		}
		rolloutMu.Lock()
		rollout.Updated = append(rollout.Updated, n.Hostname)
		rolloutMu.Unlock()
	}
	return ""
}

// updateOne updates one agent and waits for its heartbeat with the new
// version; it returns "" on success.
func updateOne(ctx context.Context, n db.Node, trigger string) string {
	id, err := Dispatch(n.ID, "update_agent", trigger)
	if err != nil {
		return err.Error()
	}
	j, err := Wait(ctx, id, agentWait)
	if err != nil {
		return err.Error()
	}
	if j.State != "ok" {
		if j.Error != "" {
			return j.Error
		}
		return "agent update ended in state " + strconv.Quote(j.State)
	}
	deadline := now().Add(agentWait)
	for now().Before(deadline) {
		if fresh, err := db.GetNode(n.ID); err == nil && fresh.AgentVersion == AgentVersion && isOnline(n.ID) {
			return ""
		}
		select {
		case <-ctx.Done():
			return ctx.Err().Error()
		case <-time.After(pollInterval):
		}
	}
	return "did not come back with version " + AgentVersion
}
