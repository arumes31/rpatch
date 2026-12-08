package patching

import (
	"context"
	"errors"
	"log"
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

// StartAgentUpdate updates every online agent that runs another version, one
// at a time in patch order with the control host last, and stops at the
// first host that does not come back with the new version.
func StartAgentUpdate(ctx context.Context) error {
	if AgentVersion == "" || AgentVersion == "dev" {
		return errors.New("this server has no release version to roll out")
	}
	rolloutMu.Lock()
	if rollout.Running || Default.isRunning() {
		rolloutMu.Unlock()
		return ErrRolloutBusy
	}
	rollout = RolloutStatus{Running: true, Target: AgentVersion, Updated: []string{}}
	rolloutMu.Unlock()
	go func() {
		failed := runRollout(ctx)
		rolloutMu.Lock()
		rollout.Running, rollout.Current, rollout.Failed = false, "", failed
		rolloutMu.Unlock()
	}()
	return nil
}

func runRollout(ctx context.Context) (failed string) {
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
		if msg := updateOne(ctx, n); msg != "" {
			log.Printf("Agent update stopped at %s: %s", n.Hostname, msg)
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
func updateOne(ctx context.Context, n db.Node) string {
	id, err := Dispatch(n.ID, "update_agent", "manual")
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
