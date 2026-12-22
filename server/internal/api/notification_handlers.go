package api

import (
	"encoding/json"
	"log"
	"net/http"
	"strconv"
	"strings"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// Test seams.
var (
	getNotifications  = db.GetNotifications
	saveNotifications = db.SaveNotifications
	sendTest          = webhooks.SendTest
)

// notificationView is db.Notifications without the SMTP password.
type notificationView struct {
	db.Notifications
	SMTPPassSet bool `json:"smtp_pass_set"`
}

// validateNotifications trims n and returns a message for the client, or "".
func validateNotifications(n *db.Notifications) string {
	for _, f := range []*string{&n.SlackURL, &n.DiscordURL, &n.TeamsURL, &n.SMTPHost, &n.SMTPPort, &n.SMTPUser, &n.MailFrom, &n.MailTo} {
		*f = strings.TrimSpace(*f)
		if len(*f) > 2000 {
			return "value too long"
		}
	}
	for name, u := range map[string]string{"Slack": n.SlackURL, "Discord": n.DiscordURL, "Teams": n.TeamsURL} {
		if u != "" && webhooks.ValidateURL(u) != nil {
			return name + ": the webhook URL must be an https URL of a public host"
		}
	}
	if n.SMTPPort != "" {
		if p, err := strconv.Atoi(n.SMTPPort); err != nil || p < 1 || p > 65535 {
			return "SMTP port must be 1 to 65535"
		}
	}
	if err := webhooks.ValidateMailSettings(n.SMTPHost, n.MailFrom, n.MailTo); err != nil {
		return err.Error()
	}
	if n.SMTPHost != "" && (n.MailFrom == "" || n.MailTo == "") {
		return "Mail needs a sender and at least one recipient"
	}
	for name, r := range n.Events {
		if r.Threshold < 0 || r.Threshold > 10000 || (name == "disk_full" && r.Threshold > 100) {
			return name + ": threshold out of range"
		}
	}
	*n = n.WithDefaults()
	return ""
}

// HandleNotifications reads (GET) or stores (PUT) the notification
// settings. The SMTP password is never returned; an empty smtp_pass in a
// PUT keeps the stored one.
func HandleNotifications(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		stored, _, err := getNotifications()
		if err != nil {
			log.Printf("Reading notification settings failed: %v", err)
			http.Error(w, "Failed to read the notification settings", http.StatusInternalServerError)
			return
		}
		v := notificationView{Notifications: stored, SMTPPassSet: stored.SMTPPass != ""}
		v.SMTPPass = ""
		w.Header().Set("Cache-Control", "no-store")
		writeJSON(w, http.StatusOK, v) // #nosec G117 -- the password field is blanked above.
		return
	}
	var n db.Notifications
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 32<<10)).Decode(&n); err != nil {
		http.Error(w, "Invalid notification settings", http.StatusBadRequest)
		return
	}
	if msg := validateNotifications(&n); msg != "" {
		http.Error(w, msg, http.StatusBadRequest)
		return
	}
	stored, _, err := getNotifications()
	if err != nil {
		log.Printf("Reading notification settings failed: %v", err)
		http.Error(w, "Failed to read the notification settings", http.StatusInternalServerError)
		return
	}
	// Only keep the stored SMTP password when host and user are unchanged so
	// switching hosts or users cannot leak the hidden secret.
	if n.SMTPPass == "" && n.SMTPUser != "" && n.SMTPHost == stored.SMTPHost && n.SMTPUser == stored.SMTPUser {
		n.SMTPPass = stored.SMTPPass
	}
	if err := saveNotifications(n); err != nil {
		log.Printf("Saving notification settings failed: %v", err)
		http.Error(w, "Failed to save the notification settings", http.StatusInternalServerError)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

// HandleNotificationTest sends a test notification to every target of the
// saved settings, also while notifications are off, and returns the result
// per target: [{"target":"Slack","ok":false,"error":"..."}].
func HandleNotificationTest(w http.ResponseWriter, r *http.Request) {
	stored, _, err := getNotifications()
	if err != nil {
		log.Printf("Reading notification settings failed: %v", err)
		http.Error(w, "Failed to read the notification settings", http.StatusInternalServerError)
		return
	}
	writeJSON(w, http.StatusOK, sendTest(r.Context(), stored))
}
