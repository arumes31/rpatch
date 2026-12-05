package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/arumes31/rpatch/server/internal/db"
)

// HandleContainerExclusion excludes a container of a node from updates or
// includes it again: PUT {"excluded":true|false}. Exclusions are sent to the
// agent with every container job and win over the container's labels.
func HandleContainerExclusion(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	var req struct {
		Excluded *bool `json:"excluded"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 256)).Decode(&req); err != nil || req.Excluded == nil || !db.ValidContainerName.MatchString(name) {
		http.Error(w, `body must be {"excluded": true|false} and the name a container name`, http.StatusBadRequest)
		return
	}
	setAuditDetail(r, map[bool]string{true: "excluded ", false: "included "}[*req.Excluded]+name) // name matches ValidContainerName
	err := setContainerExcluded(r.PathValue("id"), name, *req.Excluded)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		log.Printf("Saving container exclusion failed: %v", err)
		http.Error(w, "Failed to save", http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}

// HandleContainerUpdate starts update_containers on a node for one container
// ("Update now"); the node's busy lock applies as for every job.
func HandleContainerUpdate(w http.ResponseWriter, r *http.Request) {
	name := r.PathValue("name")
	if !db.ValidContainerName.MatchString(name) {
		http.Error(w, "Invalid container name", http.StatusBadRequest)
		return
	}
	setAuditDetail(r, "update "+name) // name matches ValidContainerName
	id, err := dispatchContainer(r.PathValue("id"), name, "manual")
	writeDispatch(w, id, err)
}

// HandleDeleteNode removes a host from rpatch: its enrollment is revoked,
// the agent disconnected, and its conditions, container exclusions and row
// deleted. Its jobs stay (with the hostname). 409 while a job is open. The
// agent stays installed; uninstall it first with the self_destruct action.
func HandleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validNodeID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	if _, err := getNode(id); errors.Is(err, sql.ErrNoRows) {
		http.NotFound(w, r)
		return
	} else if err != nil {
		log.Printf("Reading node failed: %v", err)
		http.Error(w, "Failed to delete the host", http.StatusInternalServerError)
		return
	}
	// Checked before the enrollment is revoked, so a busy host keeps working.
	if open, err := openJob(id); err != nil || open != "" {
		if err != nil {
			log.Printf("Reading open jobs failed: %v", err)
			http.Error(w, "Failed to delete the host", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the host has a running job", "job_id": open})
		return
	}
	if err := revokeEnrollment(id); err != nil {
		log.Printf("Revoking the enrollment failed: %v", err)
		http.Error(w, "Failed to delete the host", http.StatusInternalServerError)
		return
	}
	if disconnectNode(id) {
		_ = markNodeOffline(id)
	}
	switch err := deleteNode(id); {
	case errors.Is(err, db.ErrNodeBusy):
		writeJSON(w, http.StatusConflict, map[string]string{"error": "the host has a running job"})
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		log.Printf("Deleting node failed: %v", err)
		http.Error(w, "Failed to delete the host", http.StatusInternalServerError)
	default:
		w.WriteHeader(http.StatusNoContent)
	}
}
