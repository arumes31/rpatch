package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/agent/internal/containers"
	"github.com/arumes31/rpatch/agent/internal/state"
	"github.com/arumes31/rpatch/agent/internal/updater"
)

// ResultPayload reports the outcome of one job to the controller.
type ResultPayload struct {
	JobID        string `json:"job_id"`
	Action       string `json:"action"`
	Success      bool   `json:"success"`
	Output       string `json:"output,omitempty"`
	Error        string `json:"error,omitempty"`
	RebootNeeded bool   `json:"reboot_needed"`
	// Pending is the number of upgradable packages after the job, -1 if unknown.
	Pending int `json:"pending"`
	// Container jobs: containers with a newer image after the job (-1 if
	// unknown) and containers updated.
	ContainersPending int `json:"containers_pending,omitempty"`
	ContainersUpdated int `json:"containers_updated,omitempty"`
	// Packages lists the pending upgrades after check_updates (empty after
	// apply_updates); null for other jobs and unknown package managers.
	Packages []updater.Package `json:"packages"`
}

const (
	// maxResultOutput keeps a result well under the controller's 64 KiB
	// WebSocket read limit.
	maxResultOutput = 16 << 10
	rebootDelay     = 10 * time.Second
)

var (
	// jobMu serializes jobs: two package-manager runs must never overlap.
	jobMu sync.Mutex
	// resultsReady wakes the connection writer when a result was queued.
	resultsReady = make(chan struct{}, 1)
	// resultsDirFunc is where results wait until the controller received
	// them, so a result survives a dropped connection or an agent restart.
	resultsDirFunc = func() string { return filepath.Join(getDataDir(), "results") }
	rebootFunc     = func() error { return exec.Command("reboot").Run() }
	validJobID     = regexp.MustCompile(`^[A-Za-z0-9-]{1,64}$`)
)

func actionTimeout(action string) time.Duration {
	switch action {
	case "apply_updates":
		return 90 * time.Minute
	case "check_updates", "cleanup": // longer than apt's 15-minute lock wait
		return 20 * time.Minute
	case "update_containers": // one stop timeout per container plus pulls; 322 containers took 81 min
		return 180 * time.Minute
	case "check_containers":
		return 30 * time.Minute
	default:
		return 10 * time.Minute
	}
}

func tail(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return "…" + s[len(s)-n:]
}

// queueResult persists r and wakes the writer.
// queueResult stores r until the controller confirmed it (see ackResult).
// The file is written to a temporary name and renamed, so the spool never
// holds a partial result.
func queueResult(r ResultPayload) error {
	r.Output = tail(r.Output, maxResultOutput)
	if !validJobID.MatchString(r.JobID) {
		return fmt.Errorf("invalid job ID %q", r.JobID)
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	dir := resultsDirFunc()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".result-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tmp.Name()) }()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmp.Name(), filepath.Join(dir, r.JobID+".json")); err != nil {
		return err
	}
	select {
	case resultsReady <- struct{}{}:
	default:
	}
	return nil
}

// ackResult removes a result the controller has stored.
func ackResult(jobID string) {
	if validJobID.MatchString(jobID) {
		_ = os.Remove(filepath.Join(resultsDirFunc(), jobID+".json"))
	}
}

// pendingResults returns stored results, oldest first.
func pendingResults() []json.RawMessage {
	dir := resultsDirFunc()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	sort.Slice(entries, func(i, j int) bool {
		a, _ := entries[i].Info()
		b, _ := entries[j].Info()
		return a != nil && b != nil && a.ModTime().Before(b.ModTime())
	})
	var out []json.RawMessage
	for _, e := range entries {
		if !strings.HasSuffix(e.Name(), ".json") || strings.HasPrefix(e.Name(), ".") {
			continue
		}
		data, err := os.ReadFile(filepath.Join(dir, e.Name())) // #nosec G304 -- file names come from our own results directory.
		if err != nil {
			continue
		}
		if !json.Valid(data) {
			_ = os.Remove(filepath.Join(dir, e.Name())) // cannot be delivered
			continue
		}
		out = append(out, data)
	}
	return out
}

func resultsEmpty() bool { return len(pendingResults()) == 0 }

// reportInterruptedJob turns a job that was running when the agent stopped
// into a failed result. The marker is kept until that result is stored.
func reportInterruptedJob(last *state.State) {
	if last == nil || last.Status != "running" {
		return
	}
	log.Printf("RECOVERY: job %q was interrupted; reporting it as failed", last.JobID)
	if err := queueResult(ResultPayload{JobID: last.JobID, Action: last.Action, Error: "interrupted: the agent restarted during the job", Pending: -1}); err != nil {
		log.Printf("Cannot store the recovery result for job %q: %v", last.JobID, err)
		return
	}
	_ = clearStateFunc()
}

func executeCommand(ctx context.Context, pm updater.PackageManager, cmd CommandPayload) {
	if !jobMu.TryLock() {
		if err := queueResult(ResultPayload{JobID: cmd.ID, Action: cmd.Action, Error: "busy: another job is running", Pending: -1}); err != nil {
			log.Printf("Cannot store result for job %q: %v", cmd.ID, err)
		}
		return
	}
	defer jobMu.Unlock()

	jobRunning.Store(true)
	defer jobRunning.Store(false)
	defer refreshAutoUpdates() // a package upgrade may change the apt config
	ctx, cancel := context.WithTimeout(ctx, actionTimeout(cmd.Action))
	defer cancel()
	if cmd.Action == "apply_updates" || cmd.Action == "check_updates" {
		progress.start(cmd.ID)
		defer progress.stop()
		ctx = updater.WithProgress(ctx, &progress)
	}

	if cmd.Action == "check_containers" || cmd.Action == "update_containers" {
		r := containerJob(ctx, cmd)
		log.Printf("Job %q (%s) finished. Success: %v. Error: %q", cmd.ID, cmd.Action, r.Success, r.Error)
		if err := queueResult(r); err != nil {
			log.Printf("Cannot store result for job %q: %v", cmd.ID, err)
		}
		return
	}
	res, err := runAction(ctx, pm, cmd)
	if cmd.Action == "chaos_restart" {
		return
	}
	r := ResultPayload{
		JobID:        cmd.ID,
		Action:       cmd.Action,
		Success:      err == nil && res.Success,
		Output:       res.Output,
		RebootNeeded: pm.RebootRequired(),
		Pending:      -1,
	}
	if err != nil {
		r.Error = err.Error()
	}
	if cmd.Action == "check_updates" && r.Success {
		r.Pending = updater.CountPending(pm, res.Output)
		r.Packages = updater.PendingPackages(pm, res.Output)
	}
	if cmd.Action == "apply_updates" && r.Success {
		r.Pending = 0
		r.Packages = []updater.Package{}
	}
	log.Printf("Job %q (%s) finished. Success: %v. Error: %q", cmd.ID, cmd.Action, r.Success, r.Error)
	if err := queueResult(r); err != nil {
		// Keep the running marker: the next start reports the job as interrupted.
		log.Printf("Cannot store result for job %q: %v", cmd.ID, err)
		if cmd.Action == "update_agent" && r.Success {
			afterDelivery("Restarting the updated agent", restartFunc) // the new binary is installed
		}
		return
	}
	if cmd.Action == "apply_updates" {
		_ = clearStateFunc()
	}

	// Synchronous: jobMu stays held until the reboot or restart starts, so
	// no new job can begin in between. executeCommand runs in its own
	// goroutine, so the session writer keeps delivering the result.
	if cmd.Action == "reboot" && r.Success {
		afterDelivery("Rebooting the host as requested by the controller", rebootFunc)
	}
	if cmd.Action == "update_agent" && r.Success {
		afterDelivery("Restarting the updated agent", restartFunc)
	}
}

// containerRunFunc is the container engine (a seam for tests).
var containerRunFunc = containers.Run

// containerJob checks or updates the host's Docker containers. Options come
// from the signed command (see containers.ParseOptions).
func containerJob(ctx context.Context, cmd CommandPayload) ResultPayload {
	r := ResultPayload{JobID: cmd.ID, Action: cmd.Action, Pending: -1, ContainersPending: -1}
	rep, err := containerRunFunc(ctx, containers.ParseOptions(cmd.Packages, cmd.Action == "check_containers"))
	if rep != nil {
		r.Output = rep.String()
		r.ContainersUpdated = rep.Updated
		if err == nil {
			r.ContainersPending = rep.Stale - rep.Updated
		}
	}
	switch {
	case err != nil:
		r.Error = err.Error()
	case rep.Failed > 0:
		r.Error = fmt.Sprintf("%d container step(s) failed", rep.Failed)
	default:
		r.Success = true
	}
	return r
}

var restartFunc = func() error {
	out, err := restartAgent(context.Background())
	if err != nil {
		return fmt.Errorf("%v: %s", err, out)
	}
	return nil
}

// afterDelivery gives the writer a moment to deliver the result, then runs fn.
func afterDelivery(msg string, fn func() error) {
	deadline := time.Now().Add(rebootDelay)
	for time.Now().Before(deadline) && !resultsEmpty() {
		time.Sleep(500 * time.Millisecond)
	}
	log.Println(msg)
	if err := fn(); err != nil {
		log.Printf("%s failed: %v", msg, err)
	}
}

func runAction(ctx context.Context, pm updater.PackageManager, cmd CommandPayload) (updater.UpdateResult, error) {
	switch cmd.Action {
	case "check_updates":
		return pm.CheckUpdates(ctx)
	case "apply_updates":
		return applyUpdates(ctx, pm, cmd)
	case "reboot":
		if err := agentEnabledFunc(ctx); err != nil {
			return updater.UpdateResult{}, fmt.Errorf("refusing to reboot: %w", err)
		}
		return updater.UpdateResult{Success: true, Output: "rebooting"}, nil
	case "cleanup":
		err := pm.Cleanup(ctx)
		return updater.UpdateResult{Success: err == nil}, err
	case "self_destruct":
		err := selfDestructFunc()
		return updater.UpdateResult{Success: err == nil}, err
	case "update_agent":
		log.Printf("Auto-updating agent...")
		res := performSecureAgentUpdateFunc(ctx)
		return res, res.Error
	case "chaos_restart":
		log.Printf("CHAOS MONKEY: Restarting agent...")
		os.Exit(1)
	}
	return updater.UpdateResult{}, fmt.Errorf("unknown action %q", cmd.Action)
}

// applyUpdates runs the package manager only. Scripts in the command
// (pre/post-patch, health check) are ignored: the agent never executes shell
// code received from the network.
func applyUpdates(ctx context.Context, pm updater.PackageManager, cmd CommandPayload) (updater.UpdateResult, error) {
	if cmd.PrePatchScript != "" || cmd.PostPatchScript != "" || cmd.HealthCheckCommand != "" {
		log.Printf("Job %q: ignoring scripts; the agent does not run remote shell code", cmd.ID)
	}
	if err := pm.PreFlightCheck(ctx); err != nil {
		return updater.UpdateResult{}, fmt.Errorf("pre-flight check failed: %w", err)
	}
	// executeCommand clears the marker once the result is stored.
	if err := saveStateFunc(state.State{JobID: cmd.ID, Action: cmd.Action, Status: "running"}); err != nil {
		log.Printf("Failed to save state: %v", err)
	}

	res, err := pm.ApplyUpdates(ctx, cmd.Packages)
	if err == nil && !res.Success {
		err = errors.New("package manager reported failure")
	}
	return res, err
}

// hostInfo reads OS release, kernel and boot ID. The boot ID changes on
// every boot, which is how the controller confirms that a reboot happened.
func hostInfo() (osVersion, kernel, bootID string) {
	read := func(p string) string {
		b, err := os.ReadFile(p) // #nosec G304 -- fixed system paths.
		if err != nil {
			return ""
		}
		return strings.TrimSpace(string(b))
	}
	for _, line := range strings.Split(read("/etc/os-release"), "\n") {
		if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
			osVersion = strings.Trim(v, `"`)
		}
	}
	return osVersion, read("/proc/sys/kernel/osrelease"), read("/proc/sys/kernel/random/boot_id")
}
