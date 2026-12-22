package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"log"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/patching"
)

// Test seams.
var (
	listSchedules         = db.ListSchedules
	getSchedule           = db.GetSchedule
	createSchedule        = db.CreateSchedule
	saveSchedule          = db.SaveSchedule
	deleteSchedule        = db.DeleteSchedule
	setScheduleOrder      = db.SetScheduleOrder
	getContainerSettings  = db.GetContainerSettings
	saveContainerSettings = db.SaveContainerSettings
	getDailyCheck         = db.GetDailyCheck
	saveDailyCheck        = db.SaveDailyCheck
)

// ringMu serializes the writers of ring links: check and save are one step.
var ringMu sync.Mutex

// ScheduleView is a schedule with its next start and host count.
type ScheduleView struct {
	db.Schedule
	NextRun string `json:"next_run"`
	Hosts   int    `json:"hosts"`
}

// validateSchedule checks a window and normalizes its blackout dates. It
// returns a message for the client, or "".
func validateSchedule(s *db.Schedule, needName bool) string {
	start, err1 := time.Parse("15:04", s.WindowStart)
	end, err2 := time.Parse("15:04", s.WindowEnd)
	_, err3 := time.LoadLocation(s.Timezone)
	// An end before the start means the window runs past midnight.
	if err1 != nil || err2 != nil || err3 != nil || s.Timezone == "" || strings.EqualFold(s.Timezone, "Local") || end.Equal(start) {
		return "window_start and window_end must be different HH:MM times, timezone an IANA name"
	}
	dur := (end.Hour()*60 + end.Minute()) - (start.Hour()*60 + start.Minute())
	if dur <= 0 {
		dur += 24 * 60
	}
	if dur < 15 {
		return "window must be at least 15 minutes"
	}
	s.Name = strings.TrimSpace(s.Name)
	if (needName && s.Name == "") || utf8.RuneCountInString(s.Name) > 64 || !validDisplayName(s.Name) {
		return "name must be 1 to 64 printable characters"
	}
	if len(s.BlackoutDates) > 366 {
		return "at most 366 blackout dates"
	}
	for _, d := range s.BlackoutDates {
		if _, err := time.Parse("2006-01-02", d); err != nil {
			return "blackout_dates must be YYYY-MM-DD"
		}
	}
	if s.BlackoutDates == nil {
		s.BlackoutDates = []string{}
	}
	return ""
}

// checkRing validates the predecessor of schedule id (0: a new one): only
// host schedules, an existing host schedule, and no cycle. It returns a
// client message or an unexpected DB error.
func checkRing(id int, s db.Schedule) (string, error) {
	if s.AfterScheduleID == nil {
		return "", nil
	}
	if s.Kind != db.KindHosts {
		return "only host schedules can run after another schedule", nil
	}
	all, err := listSchedules()
	if err != nil {
		return "", err
	}
	byID := map[int]db.Schedule{}
	for _, x := range all {
		byID[x.ID] = x
	}
	if p, ok := byID[*s.AfterScheduleID]; !ok || p.Kind != db.KindHosts {
		return "after_schedule_id must be a host schedule", nil
	}
	// Follow the chain of predecessors; it must not lead back to id.
	for next, steps := s.AfterScheduleID, 0; next != nil && steps <= len(all); steps++ {
		if *next == id {
			return "the schedules would wait for each other (cycle)", nil
		}
		next = byID[*next].AfterScheduleID
	}
	return "", nil
}

func scheduleID(w http.ResponseWriter, r *http.Request) (int, bool) {
	id, err := strconv.Atoi(r.PathValue("id"))
	if err != nil || id < 1 {
		http.NotFound(w, r)
		return 0, false
	}
	return id, true
}

func scheduleSaveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, db.ErrDuplicateName):
		http.Error(w, "A schedule with this name exists", http.StatusConflict)
	case errors.Is(err, sql.ErrNoRows):
		http.Error(w, "404 page not found", http.StatusNotFound)
	default:
		log.Printf("Saving schedule failed: %v", err)
		http.Error(w, "Failed to save schedule", http.StatusInternalServerError)
	}
}

// HandleSchedules lists (GET) or creates (POST) schedules.
func HandleSchedules(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost {
		var s db.Schedule
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&s); err != nil {
			http.Error(w, "Invalid schedule", http.StatusBadRequest)
			return
		}
		if msg := validateSchedule(&s, true); msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		if s.Kind == "" {
			s.Kind = db.KindHosts
		}
		if s.Kind != db.KindHosts && s.Kind != db.KindContainers {
			http.Error(w, "kind must be hosts or containers", http.StatusBadRequest)
			return
		}
		ringMu.Lock()
		defer ringMu.Unlock()
		msg, err := checkRing(0, s)
		if err != nil {
			log.Printf("Reading schedules failed: %v", err)
			http.Error(w, "Failed to save schedule", http.StatusInternalServerError)
			return
		}
		if msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
		id, err := createSchedule(s)
		if err != nil {
			scheduleSaveError(w, err)
			return
		}
		writeJSON(w, http.StatusCreated, map[string]int{"id": id})
		return
	}
	nodes, err := listNodes()
	if err != nil {
		log.Printf("Listing nodes for schedules failed: %v", err)
		http.Error(w, "Failed to list schedules", http.StatusInternalServerError)
		return
	}
	schedules, err := listSchedules()
	if err != nil {
		log.Printf("Listing schedules failed: %v", err)
		http.Error(w, "Failed to list schedules", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, scheduleViewsOf(schedules, nodes))
}

// scheduleViewsOf attaches next start and host counts to schedules.
func scheduleViewsOf(schedules []db.Schedule, nodes []db.Node) []ScheduleView {
	hosts := map[int]int{}
	for _, n := range nodes {
		hosts[n.ScheduleID]++
		if n.ContainerMode == "schedule" && n.ContainerScheduleID != nil {
			hosts[*n.ContainerScheduleID]++
		}
	}
	out := make([]ScheduleView, 0, len(schedules))
	for _, s := range schedules {
		out = append(out, ScheduleView{Schedule: s, NextRun: patching.NextRun(s), Hosts: hosts[s.ID]})
	}
	return out
}

// HandleSchedule updates (PUT) or deletes (DELETE) one schedule. Hosts of a
// deleted schedule move to the default schedule, which cannot be deleted.
func HandleSchedule(w http.ResponseWriter, r *http.Request) {
	id, ok := scheduleID(w, r)
	if !ok {
		return
	}
	if r.Method == http.MethodDelete {
		if id == db.DefaultSchedule {
			http.Error(w, "The default schedule cannot be deleted", http.StatusBadRequest)
			return
		}
		ringMu.Lock()
		defer ringMu.Unlock()
		if err := deleteSchedule(id); err != nil {
			scheduleSaveError(w, err)
			return
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	var s db.Schedule
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 16<<10)).Decode(&s); err != nil {
		http.Error(w, "Invalid schedule", http.StatusBadRequest)
		return
	}
	if msg := validateSchedule(&s, false); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	s.ID = id
	// Two requests validating the same old graph could save a cycle.
	ringMu.Lock()
	defer ringMu.Unlock()
	if s.AfterScheduleID != nil {
		cur, err := getSchedule(id)
		if err != nil {
			scheduleSaveError(w, err)
			return
		}
		s.Kind = cur.Kind
		msg, err := checkRing(id, s)
		if err != nil {
			log.Printf("Reading schedules failed: %v", err)
			http.Error(w, "Failed to save schedule", http.StatusInternalServerError)
			return
		}
		if msg != "" {
			http.Error(w, msg, http.StatusBadRequest)
			return
		}
	}
	if err := saveSchedule(s); err != nil {
		scheduleSaveError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleScheduleOrder sets the patch order of a schedule:
// {"nodes":["<id>", ...]}, first patched first. Listed hosts move to the
// schedule.
func HandleScheduleOrder(w http.ResponseWriter, r *http.Request) {
	id, ok := scheduleID(w, r)
	if !ok {
		return
	}
	var req struct {
		Nodes []string `json:"nodes"`
	}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 64<<10)).Decode(&req)
	if err != nil || len(req.Nodes) == 0 || len(req.Nodes) > 1000 {
		http.Error(w, "body must be {\"nodes\": [\"<id>\", ...]}", http.StatusBadRequest)
		return
	}
	seen := map[string]bool{}
	for _, n := range req.Nodes {
		if !validNodeID.MatchString(n) || seen[n] {
			http.Error(w, "invalid or duplicate node id", http.StatusBadRequest)
			return
		}
		seen[n] = true
	}
	if err := setScheduleOrder(id, req.Nodes); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			http.Error(w, "Unknown schedule or host", http.StatusNotFound)
			return
		}
		log.Printf("Saving patch order failed: %v", err)
		http.Error(w, "Failed to save the order", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleContainerSettings reads (GET) or stores (PUT) the container update
// options: keep_images (0-5; the legacy cleanup is still accepted),
// include_stopped, revive_stopped, label_enable and stop_timeout (seconds,
// 1-3600).
func HandleContainerSettings(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		c, err := getContainerSettings()
		if err != nil {
			log.Printf("Reading container settings failed: %v", err)
			http.Error(w, "Failed to read settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, c)
		return
	}
	c := db.ContainerSettings{KeepImages: 1}
	err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<10)).Decode(&c)
	c.Normalize()
	if err != nil || c.StopTimeout < 1 || c.StopTimeout > 3600 || c.KeepImages < 0 || c.KeepImages > 5 {
		http.Error(w, "stop_timeout must be 1 to 3600 seconds and keep_images 0 to 5", http.StatusBadRequest)
		return
	}
	if err := saveContainerSettings(c); err != nil {
		log.Printf("Saving container settings failed: %v", err)
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleDailyCheck reads (GET) or stores (PUT) the daily update check:
// {"enabled":true,"time":"12:00"} (in each schedule's timezone).
func HandleDailyCheck(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		d, err := getDailyCheck()
		if err != nil {
			log.Printf("Reading daily check settings failed: %v", err)
			http.Error(w, "Failed to read settings", http.StatusInternalServerError)
			return
		}
		writeJSON(w, http.StatusOK, d)
		return
	}
	var d db.DailyCheck
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&d); err != nil || !validHHMM(d.Time) {
		http.Error(w, "time must be HH:MM", http.StatusBadRequest)
		return
	}
	if err := saveDailyCheck(d); err != nil {
		log.Printf("Saving the daily check failed: %v", err)
		http.Error(w, "Failed to save settings", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func validHHMM(s string) bool {
	_, err := time.Parse("15:04", s)
	return err == nil
}
