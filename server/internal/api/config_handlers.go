package api

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"strings"

	"github.com/arumes31/rpatch/server/internal/db"
)

// Test seams.
var (
	exportConfig = db.ExportConfig
	importConfig = db.ImportConfig
)

// maxImport caps the size of an imported configuration, well above what
// exports of large configurations (many schedules with blackout dates) reach.
const maxImport = 8 << 20

// HandleConfigExport returns the configuration as one JSON file, without
// secrets.
func HandleConfigExport(w http.ResponseWriter, r *http.Request) {
	c, err := exportConfig()
	if err != nil {
		log.Printf("Exporting the configuration failed: %v", err)
		http.Error(w, "Failed to export the configuration", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Disposition", `attachment; filename="rpatch-config.json"`)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, c)
}

// validateConfig checks an imported configuration completely, with the
// rules of the individual APIs, and returns a message for the client or "".
func validateConfig(c *db.Config) string {
	if c.Version != db.ConfigVersion {
		return fmt.Sprintf("unknown version %d (this server reads version %d)", c.Version, db.ConfigVersion)
	}
	if len(c.Schedules) > 1000 || len(c.Hosts) > 10000 {
		return "too many schedules or hosts"
	}
	kinds := map[string]string{}
	for i := range c.Schedules {
		s := &c.Schedules[i]
		sch := db.Schedule{Name: s.Name, WindowStart: s.WindowStart, WindowEnd: s.WindowEnd, Timezone: s.Timezone, BlackoutDates: s.BlackoutDates}
		if msg := validateSchedule(&sch, true); msg != "" {
			return fmt.Sprintf("schedule %q: %s", s.Name, msg)
		}
		s.Name, s.BlackoutDates = sch.Name, sch.BlackoutDates
		if s.Kind != db.KindHosts && s.Kind != db.KindContainers {
			return fmt.Sprintf("schedule %q: kind must be hosts or containers", s.Name)
		}
		if _, dup := kinds[s.Name]; dup {
			return fmt.Sprintf("schedule %q is listed twice", s.Name)
		}
		kinds[s.Name] = s.Kind
	}
	after := map[string]string{}
	for _, s := range c.Schedules {
		if s.After == "" {
			continue
		}
		if s.Kind != db.KindHosts || kinds[s.After] != db.KindHosts {
			return fmt.Sprintf("schedule %q: after must name a host schedule of the file", s.Name)
		}
		after[s.Name] = s.After
	}
	for start := range after {
		for next, steps := after[start], 0; next != ""; next, steps = after[next], steps+1 {
			if next == start || steps > len(after) {
				return fmt.Sprintf("schedule %q: the schedules would wait for each other (cycle)", start)
			}
		}
	}
	seen := map[string]bool{}
	for i := range c.Hosts {
		h := &c.Hosts[i]
		h.DisplayName = strings.TrimSpace(h.DisplayName)
		if !validNodeID.MatchString(h.ID) || seen[h.ID] {
			return fmt.Sprintf("host %q: invalid or duplicate id", h.ID)
		}
		seen[h.ID] = true
		switch {
		case h.Slot < 0 || h.Slot > 10000 || !validDisplayName(h.DisplayName):
			return fmt.Sprintf("host %q: invalid slot or display name", h.ID)
		case kinds[h.Schedule] != db.KindHosts:
			return fmt.Sprintf("host %q: schedule must name a host schedule of the file", h.ID)
		case !db.ContainerModes[h.ContainerMode]:
			return fmt.Sprintf("host %q: unknown container mode", h.ID)
		case (h.ContainerMode == "schedule") != (h.ContainerSchedule != ""):
			return fmt.Sprintf("host %q: container_schedule belongs to container mode schedule", h.ID)
		case h.ContainerSchedule != "" && kinds[h.ContainerSchedule] != db.KindContainers:
			return fmt.Sprintf("host %q: container_schedule must name a container schedule of the file", h.ID)
		}
	}
	c.Containers.Normalize() // version 1 files of older servers have cleanup
	if c.Containers.StopTimeout < 1 || c.Containers.StopTimeout > 3600 {
		return "containers: stop_timeout must be 1 to 3600 seconds"
	}
	if c.Containers.KeepImages < 0 || c.Containers.KeepImages > 5 {
		return "containers: keep_images must be 0 to 5"
	}
	if !validHHMM(c.DailyCheck.Time) {
		return "daily_check: time must be HH:MM"
	}
	return ""
}

// HandleConfigImport merges an exported configuration (see
// db.ImportConfig). The file is validated completely before anything is
// written; stored webhook URLs and the SMTP password are kept.
func HandleConfigImport(w http.ResponseWriter, r *http.Request) {
	c := db.Config{Containers: db.ContainerSettings{KeepImages: 1}}
	dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxImport))
	// One JSON value only: trailing content (but whitespace) is rejected.
	if err := dec.Decode(&c); err != nil || !errors.Is(dec.Decode(&struct{}{}), io.EOF) {
		http.Error(w, "Invalid configuration file", http.StatusBadRequest)
		return
	}
	if msg := validateConfig(&c); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	stored, _, err := getNotifications()
	if err != nil {
		log.Printf("Reading notification settings failed: %v", err)
		http.Error(w, "Failed to read the notification settings", http.StatusInternalServerError)
		return
	}
	n := c.Notifications
	n.SlackURL, n.DiscordURL, n.TeamsURL = stored.SlackURL, stored.DiscordURL, stored.TeamsURL
	// Only preserve the stored SMTP password when host and user match.
	if n.SMTPUser != "" && n.SMTPHost == stored.SMTPHost && n.SMTPUser == stored.SMTPUser {
		n.SMTPPass = stored.SMTPPass
	} else {
		n.SMTPPass = ""
	}
	if msg := validateNotifications(&n); msg != "" {
		http.Error(w, "notifications: "+msg, http.StatusBadRequest)
		return
	}
	c.Notifications = n
	ringMu.Lock() // the import writes ring links too
	hosts, err := importConfig(c)
	ringMu.Unlock()
	switch {
	case errors.Is(err, db.ErrDuplicateName):
		http.Error(w, "A schedule name of the file is used by a schedule of the other kind", http.StatusConflict)
	case err != nil:
		log.Printf("Importing the configuration failed: %v", err)
		http.Error(w, "Failed to import the configuration", http.StatusInternalServerError)
	default:
		writeJSON(w, http.StatusOK, map[string]int{"schedules": len(c.Schedules), "hosts": hosts})
	}
}
