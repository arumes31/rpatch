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
}

// GetNotifications returns the stored settings; saved is false while none
// were ever stored (notifications are off then).
func GetNotifications() (n Notifications, saved bool, err error) {
	if DB == nil {
		return n, false, errNoDB
	}
	var raw sql.NullString
	if err := DB.QueryRow(`SELECT notifications::text FROM settings WHERE id = 1`).Scan(&raw); err != nil || !raw.Valid {
		return n, false, err
	}
	return n, true, json.Unmarshal([]byte(raw.String), &n)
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
