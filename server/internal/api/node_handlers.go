package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/patching"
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
	// Verify the node exists for both exclude and include; excluding also
	// requires the agent to list the container (older agents ignore exclude=).
	switch n, err := getNode(r.PathValue("id")); {
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
		return
	case err != nil:
		log.Printf("Reading node failed: %v", err)
		http.Error(w, "Failed to save", http.StatusInternalServerError)
		return
	case *req.Excluded && !n.HasContainer(name):
		http.Error(w, patching.ErrUnknownContainer.Error(), http.StatusConflict)
		return
	}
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
// its container exclusions and row deleted, and the agent disconnected; the
// next condition check resolves its conditions. Its jobs stay (with the
// hostname). 409 while a job is open. The
// agent stays installed; uninstall it first with the self_destruct action.
func HandleDeleteNode(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !validNodeID.MatchString(id) {
		http.NotFound(w, r)
		return
	}
	// deleteNode checks for an open job and revokes the enrollment
	// atomically, so a busy host keeps working; only a host that is gone is
	// disconnected.
	switch err := deleteNode(id); {
	case errors.Is(err, db.ErrNodeBusy):
		http.Error(w, "The host has a running job", http.StatusConflict)
	case errors.Is(err, sql.ErrNoRows):
		http.NotFound(w, r)
	case err != nil:
		log.Printf("Deleting node failed: %v", err)
		http.Error(w, "Failed to delete the host", http.StatusInternalServerError)
	default:
		disconnectNode(id)
		w.WriteHeader(http.StatusNoContent)
	}
}
