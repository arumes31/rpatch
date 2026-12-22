package db

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"strings"
)

type querier interface {
	Query(query string, args ...any) (*sql.Rows, error)
	QueryRow(query string, args ...any) *sql.Row
}

// ConfigVersion is the version of the export format.
const ConfigVersion = 1

// Config is the exported configuration. Schedules are referenced by name,
// hosts by ID. Notifications carry no secrets (webhook URLs, SMTP password).
type Config struct {
	Version       int               `json:"version"`
	Schedules     []ConfigSchedule  `json:"schedules"`
	Hosts         []ConfigHost      `json:"hosts"`
	Containers    ContainerSettings `json:"containers"`
	DailyCheck    DailyCheck        `json:"daily_check"`
	Notifications Notifications     `json:"notifications"`
}

// ConfigSchedule is a schedule of the export; After names its predecessor.
type ConfigSchedule struct {
	Name          string   `json:"name"`
	Kind          string   `json:"kind"`
	WindowStart   string   `json:"window_start"`
	WindowEnd     string   `json:"window_end"`
	Timezone      string   `json:"timezone"`
	Enabled       bool     `json:"enabled"`
	BlackoutDates []string `json:"blackout_dates"`
	After         string   `json:"after,omitempty"`
}

// ConfigHost is the policy of one host.
type ConfigHost struct {
	ID                string `json:"id"`
	DisplayName       string `json:"display_name"`
	Schedule          string `json:"schedule"`
	Slot              int    `json:"slot"`
	AutoReboot        bool   `json:"auto_reboot"`
	Excluded          bool   `json:"excluded"`
	ContainerMode     string `json:"container_mode"`
	ContainerSchedule string `json:"container_schedule,omitempty"`
}

// ExportConfig reads the configuration in one repeatable-read snapshot
// without secrets.
func ExportConfig() (Config, error) {
	c := Config{Version: ConfigVersion, Schedules: []ConfigSchedule{}, Hosts: []ConfigHost{}}
	if DB == nil {
		return c, errNoDB
	}
	tx, err := DB.BeginTx(context.Background(), &sql.TxOptions{Isolation: sql.LevelRepeatableRead, ReadOnly: true})
	if err != nil {
		return c, err
	}
	defer func() { _ = tx.Rollback() }()
	schedules, err := listSchedulesQ(tx)
	if err != nil {
		return c, err
	}
	names := map[int]string{}
	for _, s := range schedules {
		names[s.ID] = s.Name
	}
	for _, s := range schedules {
		cs := ConfigSchedule{Name: s.Name, Kind: s.Kind, WindowStart: s.WindowStart, WindowEnd: s.WindowEnd, Timezone: s.Timezone,
			Enabled: s.Enabled, BlackoutDates: s.BlackoutDates}
		if s.AfterScheduleID != nil {
			cs.After = names[*s.AfterScheduleID]
		}
		c.Schedules = append(c.Schedules, cs)
	}
	nodes, err := listNodesQ(tx)
	if err != nil {
		return c, err
	}
	for _, n := range nodes {
		h := ConfigHost{ID: n.ID, DisplayName: n.DisplayName, Schedule: names[n.ScheduleID], Slot: n.Slot, AutoReboot: n.AutoReboot,
			Excluded: n.Excluded, ContainerMode: n.ContainerMode}
		if n.ContainerScheduleID != nil {
			h.ContainerSchedule = names[*n.ContainerScheduleID]
		}
		c.Hosts = append(c.Hosts, h)
	}
	var rawNotif sql.NullString
	if err := tx.QueryRow(`SELECT container_keep_images, container_include_stopped, container_revive_stopped, container_label_enable,
		container_stop_timeout, daily_check, to_char(daily_check_time,'HH24:MI'), notifications::text FROM settings WHERE id = 1`).
		Scan(&c.Containers.KeepImages, &c.Containers.IncludeStopped, &c.Containers.ReviveStopped, &c.Containers.LabelEnable,
			&c.Containers.StopTimeout, &c.DailyCheck.Enabled, &c.DailyCheck.Time, &rawNotif); err != nil {
		return c, err
	}
	var n Notifications
	if rawNotif.Valid {
		if err := json.Unmarshal([]byte(rawNotif.String), &n); err != nil {
			return c, err
		}
	}
	n = n.WithDefaults()
	n.SlackURL, n.DiscordURL, n.TeamsURL, n.SMTPPass = "", "", "", ""
	c.Notifications = n
	return c, tx.Commit()
}

// ImportConfig merges a validated configuration in one transaction:
// schedules are matched by name and kind (created or updated, none
// deleted), host policies go to hosts that exist, settings are replaced.
// c.Notifications is stored as given (the caller keeps the secrets). It
// returns how many hosts were updated.
func ImportConfig(c Config) (int, error) {
	if DB == nil {
		return 0, errNoDB
	}
	tx, err := DB.Begin()
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()
	ids := map[string]int{}
	for _, s := range c.Schedules {
		var id int
		err := tx.QueryRow(`SELECT id FROM patch_schedules WHERE name = $1 AND kind = $2`, s.Name, s.Kind).Scan(&id)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			err = tx.QueryRow(`INSERT INTO patch_schedules (name, kind, window_start, window_end, timezone, enabled, blackout_dates)
				VALUES ($1, $2, $3::time, $4::time, $5, $6, $7) RETURNING id`,
				s.Name, s.Kind, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ",")).Scan(&id)
		case err == nil:
			_, err = tx.Exec(`UPDATE patch_schedules SET window_start = $2::time, window_end = $3::time, timezone = $4, enabled = $5,
				blackout_dates = $6 WHERE id = $1`, id, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ","))
		}
		if err != nil {
			return 0, nameErr(err)
		}
		ids[s.Name] = id
	}
	for _, s := range c.Schedules {
		var after any
		if s.After != "" {
			after = ids[s.After]
		}
		if _, err := tx.Exec(`UPDATE patch_schedules SET after_schedule_id = $2 WHERE id = $1`, ids[s.Name], after); err != nil {
			return 0, err
		}
	}
	hosts := 0
	for _, h := range c.Hosts {
		var cs any
		if h.ContainerSchedule != "" {
			cs = ids[h.ContainerSchedule]
		}
		res, err := tx.Exec(`UPDATE nodes SET display_name = NULLIF($2::varchar, ''), schedule_id = $3, slot = $4, auto_reboot = $5,
			excluded = $6, container_mode = $7, container_schedule_id = $8 WHERE mac_address = $1`,
			h.ID, h.DisplayName, ids[h.Schedule], h.Slot, h.AutoReboot, h.Excluded, h.ContainerMode, cs)
		if err != nil {
			return 0, err
		}
		n, _ := res.RowsAffected()
		hosts += int(n)
	}
	cs := c.Containers // normalized by the caller's validation
	if _, err := tx.Exec(`UPDATE settings SET container_keep_images = $1, container_include_stopped = $2, container_revive_stopped = $3,
		container_label_enable = $4, container_stop_timeout = $5, daily_check = $6, daily_check_time = $7::time WHERE id = 1`,
		cs.KeepImages, cs.IncludeStopped, cs.ReviveStopped, cs.LabelEnable, cs.StopTimeout, c.DailyCheck.Enabled, c.DailyCheck.Time); err != nil {
		return 0, err
	}
	data, err := json.Marshal(c.Notifications) // #nosec G117 -- the SMTP password is configuration the server must keep.
	if err != nil {
		return 0, err
	}
	if _, err := tx.Exec(`UPDATE settings SET notifications = $1::jsonb WHERE id = 1`, string(data)); err != nil {
		return 0, err
	}
	return hosts, tx.Commit()
}
