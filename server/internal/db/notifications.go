package db

import (
	"database/sql"
	"encoding/json"
)

// Notifications is where rpatch reports window summaries and failures.
// Nothing is sent unless Enabled is set.
type Notifications struct {
	Enabled    bool   `json:"enabled"`
	SlackURL   string `json:"slack_url"`
	DiscordURL string `json:"discord_url"`
	TeamsURL   string `json:"teams_url"`
	SMTPHost   string `json:"smtp_host"`
	SMTPPort   string `json:"smtp_port"`
	SMTPUser   string `json:"smtp_user"`
	SMTPPass   string `json:"smtp_pass"`
	MailFrom   string `json:"mail_from"`
	MailTo     string `json:"mail_to"`
	// Events switches the host condition events on or off and sets their
	// thresholds (see ConditionEvents); missing entries take the defaults.
	Events map[string]EventRule `json:"events"`
}

// EventRule is the switch and threshold of one condition event.
type EventRule struct {
	On        *bool `json:"on"`
	Threshold int   `json:"threshold"`
}

// ConditionEvents are the host condition events in display order, with
// their default threshold and its unit.
var ConditionEvents = []struct {
	Name, Unit string
	Default    int
}{
	{"host_offline", "hours", 24},
	{"disk_full", "percent", 90},
	{"reboot_pending", "days", 7},
	{"security_pending", "days", 7},
	{"enrollment_expiring", "days", 7},
	{"agent_outdated", "days", 7},
	{"clock_skew", "minutes", 5},
}

// WithDefaults returns n with an entry for every condition event: a missing
// switch is on, a missing (or non-positive) threshold is the default.
// Unknown events are dropped.
func (n Notifications) WithDefaults() Notifications {
	events := make(map[string]EventRule, len(ConditionEvents))
	for _, e := range ConditionEvents {
		r := n.Events[e.Name]
		if r.On == nil {
			on := true
			r.On = &on
		}
		if r.Threshold <= 0 {
			r.Threshold = e.Default
		}
		events[e.Name] = r
	}
	n.Events = events
	return n
}

// GetNotifications returns the stored settings; saved is false while none
// were ever stored (notifications are off then).
func GetNotifications() (n Notifications, saved bool, err error) {
	if DB == nil {
		return n, false, errNoDB
	}
	var raw sql.NullString
	if err := DB.QueryRow(`SELECT notifications::text FROM settings WHERE id = 1`).Scan(&raw); err != nil || !raw.Valid {
		return n.WithDefaults(), false, err
	}
	err = json.Unmarshal([]byte(raw.String), &n)
	return n.WithDefaults(), true, err
}

// SaveNotifications stores the settings.
func SaveNotifications(n Notifications) error {
	if DB == nil {
		return errNoDB
	}
	data, err := json.Marshal(n) // #nosec G117 -- the SMTP password is configuration the server must keep.
	if err != nil {
		return err
	}
	_, err = DB.Exec(`UPDATE settings SET notifications = $1::jsonb WHERE id = 1`, string(data))
	return err
}
