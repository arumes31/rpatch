package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/patching"
	"github.com/jackc/pgx/v5/pgconn"
)

// Test seams.
var (
	listNodes       = db.ListNodes
	listOpenJobs    = db.ListOpenJobs
	getJob          = db.GetJob
	listJobs        = db.ListJobs
	isOnline        = fleet.Registry.IsOnline
	dispatch        = patching.Dispatch
	patchNode       = db.PatchNode
	setPaused       = db.SetPaused
	startRollout    = patching.StartAgentUpdate
	windowStatus    = patching.Default.Status
	windowStatusFor = patching.Default.StatusFor
	wakeScheduler   = patching.Default.Wake
	schedContext    = patching.Default.Context
	runNow          = patching.Default.RunNow
	cancelQueued    = patching.Default.CancelQueued
	isPaused        = db.IsPaused
	// Containers and node deletion.
	containerExclusions  = db.ContainerExclusions
	setContainerExcluded = db.SetContainerExcluded
	dispatchContainer    = patching.DispatchContainer
	getNode              = db.GetNode
	disconnectNode       = fleet.Registry.Disconnect
	deleteNode           = db.DeleteNode
)

var jobActionStatus = map[string]string{
	"apply_updates":     "patching",
	"check_updates":     "checking",
	"reboot":            "rebooting",
	"check_containers":  "checking containers",
	"update_containers": "updating containers",
}

// NodeView is a node with its live state for the UI.
type NodeView struct {
	db.Node
	Online bool   `json:"online"`
	Status string `json:"status"`
	JobID  string `json:"job_id,omitempty"`
	// ContainerExclusions names the containers excluded in rpatch.
	ContainerExclusions []string `json:"container_exclusions"`
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("Response write failed: %v", err)
	}
}

func nodeViews() ([]NodeView, error) {
	nodes, err := listNodes()
	if err != nil {
		return nil, err
	}
	return nodeViewsOf(nodes)
}

// nodeViewsOf adds the live state to nodes, with one query for all open jobs.
func nodeViewsOf(nodes []db.Node) ([]NodeView, error) {
	open, err := listOpenJobs()
	if err != nil {
		return nil, err
	}
	excl, err := containerExclusions("")
	if err != nil {
		return nil, err
	}
	out := make([]NodeView, 0, len(nodes))
	for _, n := range nodes {
		v := NodeView{Node: n, Online: isOnline(n.ID), ContainerExclusions: excl[n.ID]}
		if v.ContainerExclusions == nil {
			v.ContainerExclusions = []string{}
		}
		if j, ok := open[n.ID]; ok {
			v.JobID = j.ID
			// A rebooting node is expected to be offline; other jobs of an
			// offline node only finish when it returns.
			if v.Online || j.Action == "reboot" {
				v.Status = jobActionStatus[j.Action]
			}
		}
		if v.Status == "" {
			switch {
			case !v.Online:
				v.Status = "offline"
			case n.RebootRequired:
				v.Status = "reboot required"
			case n.PendingUpdates > 0:
				v.Status = "updates"
			case n.PendingUpdates == 0:
				v.Status = "up to date"
			default:
				v.Status = "unknown"
			}
		}
		out = append(out, v)
	}
	return out, nil
}

// HandleNodes lists all enrolled nodes with their live status.
func HandleNodes(w http.ResponseWriter, r *http.Request) {
	nodes, err := nodeViews()
	if err != nil {
		log.Printf("Listing nodes failed: %v", err)
		http.Error(w, "Failed to list nodes", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, nodes)
}

// HandleStats summarizes the fleet.
func HandleStats(w http.ResponseWriter, r *http.Request) {
	nodes, err := listNodes()
	if err != nil {
		log.Printf("Listing nodes failed: %v", err)
		http.Error(w, "Failed to list nodes", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, fleetStats(nodes))
}

// FleetStats is the body of GET /api/v1/stats.
type FleetStats struct {
	Total          int    `json:"total"`
	Online         int    `json:"online"`
	WithUpdates    int    `json:"with_updates"`
	PendingUpdates int    `json:"pending_updates"`
	RebootRequired int    `json:"reboot_required"`
	AgentVersion   string `json:"agent_version"` // what this server rolls out
	Outdated       int    `json:"outdated_agents"`
}

func fleetStats(nodes []db.Node) FleetStats {
	var st FleetStats
	st.Total = len(nodes)
	st.AgentVersion = patching.AgentVersion
	release := patching.AgentVersion != "" && patching.AgentVersion != "dev"
	for _, n := range nodes {
		if isOnline(n.ID) {
			st.Online++
		}
		if n.PendingUpdates > 0 {
			st.WithUpdates++
			st.PendingUpdates += n.PendingUpdates
		}
		if n.RebootRequired {
			st.RebootRequired++
		}
		if release && n.AgentVersion != "" && n.AgentVersion != patching.AgentVersion {
			st.Outdated++
		}
	}
	return st
}

// HandleOverview returns everything the dashboard refreshes periodically in
// one response: /nodes, /stats, /window, /schedules and /agents/update.
func HandleOverview(w http.ResponseWriter, r *http.Request) {
	nodes, err := listNodes()
	if err != nil {
		log.Printf("Listing nodes failed: %v", err)
		http.Error(w, "Failed to list nodes", http.StatusInternalServerError)
		return
	}
	views, err := nodeViewsOf(nodes)
	if err != nil {
		log.Printf("Listing nodes failed: %v", err)
		http.Error(w, "Failed to list nodes", http.StatusInternalServerError)
		return
	}
	rawSchedules, err := listSchedules()
	if err != nil {
		log.Printf("Listing schedules failed: %v", err)
		http.Error(w, "Failed to list schedules", http.StatusInternalServerError)
		return
	}
	schedules := scheduleViewsOf(rawSchedules, nodes)
	writeJSON(w, http.StatusOK, map[string]any{"nodes": views, "stats": fleetStats(nodes),
		"window": windowStatusFor(rawSchedules, nodes), "schedules": schedules, "rollout": patching.Rollout()})
}

// HandleNodeAction starts check_updates, apply_updates or reboot on a node.
func HandleNodeAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || !patching.Actions[req.Action] {
		http.Error(w, "action must be check_updates, apply_updates, reboot, update_agent, check_containers, update_containers or self_destruct", http.StatusBadRequest)
		return
	}
	setAuditDetail(r, req.Action) // one of patching.Actions
	id, err := dispatch(r.PathValue("id"), req.Action, "manual")
	writeDispatch(w, id, err)
}

// writeDispatch answers a request that started a job.
func writeDispatch(w http.ResponseWriter, id string, err error) {
	switch {
	case errors.Is(err, patching.ErrOffline):
		http.Error(w, "Node is offline", http.StatusConflict)
	case errors.Is(err, patching.ErrNoDocker), errors.Is(err, patching.ErrUnknownContainer):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, patching.ErrBusy):
		http.Error(w, "Node already has a running job", http.StatusConflict)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "Unknown node", http.StatusNotFound)
	case err != nil:
		log.Printf("Dispatch failed: %v", err)
		http.Error(w, "Failed to start job", http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"job_id": id})
	}
}

// HandleNodePolicy changes a node's policy. Every field is optional and
// only the given ones change: auto_reboot, excluded, slot, display_name
// ("" shows the hostname again), schedule_id, and container_mode with
// container_schedule_id for mode "schedule". A request changes everything
// it names or nothing.
func HandleNodePolicy(w http.ResponseWriter, r *http.Request) {
	var req struct {
		AutoReboot  *bool   `json:"auto_reboot"`
		Excluded    *bool   `json:"excluded"`
		Slot        *int    `json:"slot"`
		DisplayName *string `json:"display_name"`
		ScheduleID  *int    `json:"schedule_id"`
		// Container updates: after_host, schedule (with container_schedule_id), check or off.
		ContainerMode       *string `json:"container_mode"`
		ContainerScheduleID *int    `json:"container_schedule_id"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req)
	if err == nil && req.DisplayName != nil {
		*req.DisplayName = strings.TrimSpace(*req.DisplayName)
	}
	if err != nil || (req.Slot != nil && (*req.Slot < 0 || *req.Slot > 10000)) ||
		(req.DisplayName != nil && !validDisplayName(*req.DisplayName)) || (req.ScheduleID != nil && *req.ScheduleID < 1) ||
		(req.ContainerMode == nil && req.ContainerScheduleID != nil) ||
		(req.ContainerMode != nil && (!db.ContainerModes[*req.ContainerMode] || (*req.ContainerMode == "schedule") != (req.ContainerScheduleID != nil))) {
		http.Error(w, "Invalid policy", http.StatusBadRequest)
		return
	}
	err = patchNode(r.PathValue("id"), db.NodePatch{AutoReboot: req.AutoReboot, Excluded: req.Excluded, Slot: req.Slot,
		DisplayName: req.DisplayName, ScheduleID: req.ScheduleID, ContainerMode: req.ContainerMode, ContainerScheduleID: req.ContainerScheduleID})
	switch {
	case errors.Is(err, sql.ErrNoRows):
		// Nothing was changed: say whether a schedule or the host is unknown.
		for _, want := range []struct {
			id   *int
			kind string
		}{{req.ScheduleID, db.KindHosts}, {req.ContainerScheduleID, db.KindContainers}} {
			if want.id == nil {
				continue
			}
			sch, serr := getSchedule(*want.id)
			if serr != nil && !errors.Is(serr, sql.ErrNoRows) {
				log.Printf("Checking schedule %d failed: %v", *want.id, serr)
				http.Error(w, "Failed to save policy", http.StatusInternalServerError)
				return
			}
			if errors.Is(serr, sql.ErrNoRows) || sch.Kind != want.kind {
				http.Error(w, "Unknown schedule", http.StatusBadRequest)
				return
			}
		}
		http.NotFound(w, r)
	case err != nil:
		log.Printf("Saving policy failed: %v", err)
		http.Error(w, "Failed to save policy", http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// HandleJobs lists recent jobs (?node=<id>&limit=<n>).
func HandleJobs(w http.ResponseWriter, r *http.Request) {
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit < 1 || limit > 500 {
		limit = 100
	}
	jobs, err := listJobs(r.URL.Query().Get("node"), limit)
	if err != nil {
		log.Printf("Listing jobs failed: %v", err)
		http.Error(w, "Failed to list jobs", http.StatusInternalServerError)
		return
	}
	if jobs == nil {
		jobs = []db.Job{}
	}
	writeJSON(w, http.StatusOK, jobs)
}

// HandleJob returns one job including its output. While the job runs,
// ?offset=<output_offset of the last answer> returns only the output added
// since then; output_from says where the returned output starts (0: all).
func HandleJob(w http.ResponseWriter, r *http.Request) {
	j, err := getJob(r.PathValue("id"))
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.Is(err, sql.ErrNoRows) || (errors.As(err, &pgErr) && pgErr.Code == "22P02") {
			http.NotFound(w, r)
			return
		}
		log.Printf("Reading job failed: %v", err)
		http.Error(w, "Failed to read job", http.StatusInternalServerError)
		return
	}
	out := struct {
		db.Job
		OutputFrom   int `json:"output_from"`
		OutputOffset int `json:"output_offset"`
	}{Job: j, OutputOffset: len(j.Output)}
	// Offsets are bytes of the stored output; a finished job is sent whole,
	// because its result may have replaced what was streamed.
	if off, err := strconv.Atoi(r.URL.Query().Get("offset")); err == nil && off > 0 && off <= len(j.Output) && j.State == "sent" && (off == len(j.Output) || utf8.RuneStart(j.Output[off])) {
		out.Output, out.OutputFrom = j.Output[off:], off
	}
	writeJSON(w, http.StatusOK, out)
}

// HandleWindowStatus reports whether a window is running and when the next starts.
func HandleWindowStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, windowStatus())
}

// HandleWindowRun starts a patch window now: for the hosts of one schedule
// (?schedule=<id>) or for all hosts. While a window runs it is queued (at
// most 5, each schedule once): {"queued":true}.
func HandleWindowRun(w http.ResponseWriter, r *http.Request) {
	id, name := 0, "all hosts"
	if q := r.URL.Query().Get("schedule"); q != "" {
		var err error
		if id, err = strconv.Atoi(q); err != nil || id < 1 {
			http.Error(w, "schedule must be a schedule id", http.StatusBadRequest)
			return
		}
		sch, err := getSchedule(id)
		if err != nil {
			if errors.Is(err, sql.ErrNoRows) {
				http.Error(w, "Unknown schedule", http.StatusNotFound)
				return
			}
			log.Printf("Reading schedule %d failed: %v", id, err)
			http.Error(w, "Failed to read schedule", http.StatusInternalServerError)
			return
		}
		name = sch.Name
	}
	queued, err := runNow(id, name)
	if err != nil {
		http.Error(w, err.Error(), http.StatusConflict)
		return
	}
	// An unreadable pause state holds the window too (see nextQueued).
	if paused, err := isPaused(); err != nil || paused {
		queued = true // it waits for the resume
	}
	writeJSON(w, http.StatusAccepted, map[string]bool{"queued": queued})
}

// HandleWindowCancel removes a queued window: {n} is its schedule ID (0 for
// all hosts), which is unique in the queue, unlike a position that moves.
func HandleWindowCancel(w http.ResponseWriter, r *http.Request) {
	id, err := strconv.Atoi(r.PathValue("n"))
	if err != nil || id < 0 || !cancelQueued(id) {
		http.Error(w, "Not queued", http.StatusNotFound)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// validDisplayName allows up to 100 printable characters ("" resets it).
func validDisplayName(name string) bool {
	if utf8.RuneCountInString(name) > 100 {
		return false
	}
	for _, r := range name {
		if !unicode.IsPrint(r) {
			return false
		}
	}
	return true
}

// HandleWindowPause pauses ({"paused":true}) or resumes the patch window.
// A paused window finishes the current host and waits; the state survives
// restarts.
func HandleWindowPause(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Paused *bool `json:"paused"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256)).Decode(&req); err != nil || req.Paused == nil {
		http.Error(w, "body must be {\"paused\": true|false}", http.StatusBadRequest)
		return
	}
	setAuditDetail(r, map[bool]string{true: "paused", false: "resumed"}[*req.Paused])
	if err := setPaused(*req.Paused); err != nil {
		log.Printf("Saving window pause failed: %v", err)
		http.Error(w, "Failed to save", http.StatusInternalServerError)
		return
	}
	if !*req.Paused {
		wakeScheduler()
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleAgentUpdate starts (POST) or reports (GET) the rollout of this
// server's agent version to all online agents.
func HandleAgentUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		// Derive from the server lifecycle context so graceful shutdown stops it.
		if err := startRollout(schedContext()); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, patching.Rollout())
}
