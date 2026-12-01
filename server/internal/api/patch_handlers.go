package api

import (
	"context"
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
)

// Test seams.
var (
	listNodes      = db.ListNodes
	openJob        = db.OpenJob
	getJob         = db.GetJob
	listJobs       = db.ListJobs
	isOnline       = fleet.Registry.IsOnline
	dispatch       = patching.Dispatch
	setNodePolicy  = db.SetNodePolicy
	getSettings    = db.GetSettings
	saveSettings   = db.SaveSettings
	setDisplayName = db.SetDisplayName
	setPaused      = db.SetPaused
	startRollout   = patching.StartAgentUpdate
)

// NodeView is a node with its live state for the UI.
type NodeView struct {
	db.Node
	Online bool   `json:"online"`
	Status string `json:"status"`
	JobID  string `json:"job_id,omitempty"`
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
	out := make([]NodeView, 0, len(nodes))
	for _, n := range nodes {
		v := NodeView{Node: n, Online: isOnline(n.ID)}
		if id, err := openJob(n.ID); err == nil && id != "" {
			v.JobID = id
			// A rebooting node is expected to be offline; other jobs of an
			// offline node only finish when it returns.
			if j, err := getJob(id); err == nil && (v.Online || j.Action == "reboot") {
				v.Status = map[string]string{"apply_updates": "patching", "check_updates": "checking", "reboot": "rebooting",
					"check_containers": "checking containers", "update_containers": "updating containers"}[j.Action]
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
	nodes, err := nodeViews()
	if err != nil {
		log.Printf("Listing nodes failed: %v", err)
		http.Error(w, "Failed to list nodes", http.StatusInternalServerError)
		return
	}
	var st struct {
		Total          int    `json:"total"`
		Online         int    `json:"online"`
		WithUpdates    int    `json:"with_updates"`
		PendingUpdates int    `json:"pending_updates"`
		RebootRequired int    `json:"reboot_required"`
		AgentVersion   string `json:"agent_version"` // what this server rolls out
		Outdated       int    `json:"outdated_agents"`
	}
	st.Total = len(nodes)
	st.AgentVersion = patching.AgentVersion
	for _, n := range nodes {
		if n.Online {
			st.Online++
		}
		if n.PendingUpdates > 0 {
			st.WithUpdates++
			st.PendingUpdates += n.PendingUpdates
		}
		if n.RebootRequired {
			st.RebootRequired++
		}
		if n.AgentVersion != patching.AgentVersion {
			st.Outdated++
		}
	}
	writeJSON(w, http.StatusOK, st)
}

// HandleNodeAction starts check_updates, apply_updates or reboot on a node.
func HandleNodeAction(w http.ResponseWriter, r *http.Request) {
	var req struct {
		Action string `json:"action"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&req); err != nil || !patching.Actions[req.Action] {
		http.Error(w, "action must be check_updates, apply_updates, reboot, update_agent, check_containers or update_containers", http.StatusBadRequest)
		return
	}
	id, err := dispatch(r.PathValue("id"), req.Action, "manual")
	switch {
	case errors.Is(err, patching.ErrOffline):
		http.Error(w, "Node is offline", http.StatusConflict)
	case errors.Is(err, patching.ErrNoDocker):
		http.Error(w, err.Error(), http.StatusConflict)
	case errors.Is(err, patching.ErrBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "node already has a running job", "job_id": id})
	case err != nil:
		log.Printf("Dispatch failed: %v", err)
		http.Error(w, "Failed to start job", http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusAccepted, map[string]string{"job_id": id})
	}
}

// HandleNodePolicy sets auto_reboot, excluded and slot of a node, and its
// display_name if given. A body with only display_name renames the node and
// leaves the policy as it is.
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
	// A body with only display_name and/or schedule_id keeps the policy.
	extrasOnly := req.AutoReboot == nil && req.Excluded == nil && req.Slot == nil && (req.DisplayName != nil || req.ScheduleID != nil || req.ContainerMode != nil)
	if err != nil || (req.Slot != nil && (*req.Slot < 0 || *req.Slot > 10000)) ||
		(req.DisplayName != nil && !validDisplayName(*req.DisplayName)) || (req.ScheduleID != nil && *req.ScheduleID < 1) ||
		(req.ContainerMode == nil && req.ContainerScheduleID != nil) ||
		(req.ContainerMode != nil && (!db.ContainerModes[*req.ContainerMode] || (*req.ContainerMode == "schedule") != (req.ContainerScheduleID != nil))) {
		http.Error(w, "Invalid policy", http.StatusBadRequest)
		return
	}
	// Check the container schedule before any write, so an invalid one
	// leaves the host schedule and policy untouched.
	if req.ContainerScheduleID != nil {
		cs, cerr := getSchedule(*req.ContainerScheduleID)
		switch {
		case errors.Is(cerr, sql.ErrNoRows) || (cerr == nil && cs.Kind != db.KindContainers):
			http.Error(w, "Unknown host or container schedule", http.StatusBadRequest)
			return
		case cerr != nil:
			log.Printf("Reading container schedule failed: %v", cerr)
			http.Error(w, "Failed to save policy", http.StatusInternalServerError)
			return
		}
	}
	// The schedule move goes first: it checks the schedule inside the same
	// UPDATE, so an unknown or just deleted schedule changes nothing.
	if req.ScheduleID != nil {
		switch serr := setNodeSchedule(r.PathValue("id"), *req.ScheduleID); {
		case errors.Is(serr, sql.ErrNoRows):
			if _, gerr := getSchedule(*req.ScheduleID); errors.Is(gerr, sql.ErrNoRows) {
				http.Error(w, "Unknown schedule", http.StatusBadRequest)
			} else {
				http.NotFound(w, r)
			}
			return
		case serr != nil:
			log.Printf("Saving schedule failed: %v", serr)
			http.Error(w, "Failed to save policy", http.StatusInternalServerError)
			return
		}
	}
	if req.ContainerMode != nil {
		switch cerr := setContainerPolicy(r.PathValue("id"), *req.ContainerMode, req.ContainerScheduleID); {
		case errors.Is(cerr, sql.ErrNoRows):
			http.Error(w, "Unknown host or container schedule", http.StatusBadRequest)
			return
		case cerr != nil:
			log.Printf("Saving container policy failed: %v", cerr)
			http.Error(w, "Failed to save policy", http.StatusInternalServerError)
			return
		}
	}
	if !extrasOnly {
		slot := 0
		if req.Slot != nil {
			slot = *req.Slot
		}
		err = setNodePolicy(r.PathValue("id"), req.AutoReboot != nil && *req.AutoReboot, req.Excluded != nil && *req.Excluded, slot)
	}
	if err == nil && req.DisplayName != nil {
		err = setDisplayName(r.PathValue("id"), strings.TrimSpace(*req.DisplayName))
	}
	switch {
	case errors.Is(err, sql.ErrNoRows):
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

// HandleJob returns one job including its output.
func HandleJob(w http.ResponseWriter, r *http.Request) {
	j, err := getJob(r.PathValue("id"))
	if err != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, j)
}

// HandleSettings reads (GET) or replaces (PUT) the patch window settings.
func HandleSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		s, err := getSettings()
		if err != nil {
			http.Error(w, "Failed to read settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, s)
		return
	}
	var s db.Settings
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&s); err != nil {
		http.Error(w, "Invalid settings", http.StatusBadRequest)
		return
	}
	if msg := validateSchedule(&s.Schedule, false); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	if err := saveSettings(s); err != nil {
		scheduleSaveError(w, r, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleWindowStatus reports whether a window is running and when the next starts.
func HandleWindowStatus(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, patching.Default.Status())
}

// HandleWindowRun starts a patch window now: for the hosts of one schedule
// (?schedule=<id>) or for all hosts.
func HandleWindowRun(w http.ResponseWriter, r *http.Request) {
	id := 0
	if q := r.URL.Query().Get("schedule"); q != "" {
		var err error
		if id, err = strconv.Atoi(q); err != nil || id < 1 {
			http.Error(w, "schedule must be a schedule id", http.StatusBadRequest)
			return
		}
		if _, err := getSchedule(id); err != nil {
			http.Error(w, "Unknown schedule", http.StatusNotFound)
			return
		}
	}
	if !patching.Default.RunNow(id) {
		http.Error(w, "A window is already queued", http.StatusConflict)
		return
	}
	w.WriteHeader(http.StatusAccepted)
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
	if err := setPaused(*req.Paused); err != nil {
		http.Error(w, "Failed to save", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleAgentUpdate starts (POST) or reports (GET) the rollout of this
// server's agent version to all online agents.
func HandleAgentUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		// The rollout outlives the request.
		if err := startRollout(context.WithoutCancel(r.Context())); err != nil {
			http.Error(w, err.Error(), http.StatusConflict)
			return
		}
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, patching.Rollout())
}
