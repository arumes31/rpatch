package db

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Schedule kinds.
const (
	KindHosts      = "hosts"
	KindContainers = "containers"
)

// Container modes of a node.
var ContainerModes = map[string]bool{"after_host": true, "schedule": true, "check": true, "off": true}

// SetContainerPolicy sets a node's container mode; scheduleID must name a
// container schedule for mode "schedule" and is cleared otherwise
// (sql.ErrNoRows for an unknown node or schedule).
func SetContainerPolicy(nodeID, mode string, scheduleID *int) error {
	if DB == nil {
		return errNoDB
	}
	if mode != "schedule" {
		scheduleID = nil
	} else if scheduleID == nil {
		return sql.ErrNoRows
	}
	res, err := DB.Exec(`UPDATE nodes SET container_mode = $2, container_schedule_id = $3 WHERE mac_address = $1
		AND ($3::int IS NULL OR EXISTS (SELECT 1 FROM patch_schedules WHERE id = $3 AND kind = 'containers'))`, nodeID, mode, scheduleID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ContainerSettings are the Watchtower-style options of container updates.
type ContainerSettings struct {
	Cleanup        bool `json:"cleanup"`
	IncludeStopped bool `json:"include_stopped"`
	ReviveStopped  bool `json:"revive_stopped"`
	LabelEnable    bool `json:"label_enable"`
	StopTimeout    int  `json:"stop_timeout"` // seconds
}

// GetContainerSettings returns the container update options.
func GetContainerSettings() (ContainerSettings, error) {
	var c ContainerSettings
	if DB == nil {
		return c, errNoDB
	}
	err := DB.QueryRow(`SELECT container_cleanup, container_include_stopped, container_revive_stopped, container_label_enable,
		container_stop_timeout FROM settings WHERE id = 1`).Scan(&c.Cleanup, &c.IncludeStopped, &c.ReviveStopped, &c.LabelEnable, &c.StopTimeout)
	return c, err
}

// SaveContainerSettings stores the container update options.
func SaveContainerSettings(c ContainerSettings) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE settings SET container_cleanup = $1, container_include_stopped = $2, container_revive_stopped = $3,
		container_label_enable = $4, container_stop_timeout = $5 WHERE id = 1`, c.Cleanup, c.IncludeStopped, c.ReviveStopped, c.LabelEnable, c.StopTimeout)
	return err
}

// ErrDuplicateName is returned when a schedule name is already taken.
var ErrDuplicateName = errors.New("schedule name already exists")

const scheduleColumns = `id, name, kind, to_char(window_start,'HH24:MI'), to_char(window_end,'HH24:MI'), timezone, enabled,
	to_char(last_run_date,'YYYY-MM-DD'), blackout_dates`

func scanSchedule(row interface{ Scan(...any) error }) (Schedule, error) {
	var s Schedule
	var blackout string
	err := row.Scan(&s.ID, &s.Name, &s.Kind, &s.WindowStart, &s.WindowEnd, &s.Timezone, &s.Enabled, &s.LastRunDate, &blackout)
	s.BlackoutDates = []string{}
	if blackout != "" {
		s.BlackoutDates = strings.Split(blackout, ",")
	}
	return s, err
}

// ListSchedules returns all patch_schedules, the default first.
func ListSchedules() ([]Schedule, error) {
	if DB == nil {
		return nil, errNoDB
	}
	rows, err := DB.Query(`SELECT ` + scheduleColumns + ` FROM patch_schedules ORDER BY id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []Schedule{}
	for rows.Next() {
		s, err := scanSchedule(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, s)
	}
	return out, rows.Err()
}

// GetSchedule returns one schedule (sql.ErrNoRows if it does not exist).
func GetSchedule(id int) (Schedule, error) {
	if DB == nil {
		return Schedule{}, errNoDB
	}
	return scanSchedule(DB.QueryRow(`SELECT `+scheduleColumns+` FROM patch_schedules WHERE id = $1`, id))
}

func nameErr(err error) error {
	var pg *pgconn.PgError
	if errors.As(err, &pg) && pg.Code == "23505" {
		return ErrDuplicateName
	}
	return err
}

// CreateSchedule stores a new schedule and returns its id.
func CreateSchedule(s Schedule) (int, error) {
	if DB == nil {
		return 0, errNoDB
	}
	var id int
	if s.Kind == "" {
		s.Kind = KindHosts
	}
	err := DB.QueryRow(`INSERT INTO patch_schedules (name, window_start, window_end, timezone, enabled, blackout_dates, kind)
		VALUES ($1, $2::time, $3::time, $4, $5, $6, $7) RETURNING id`,
		s.Name, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ","), s.Kind).Scan(&id)
	return id, nameErr(err)
}

// SaveSchedule updates a schedule (not last_run_date). An empty name keeps
// the current one.
func SaveSchedule(s Schedule) error {
	if DB == nil {
		return errNoDB
	}
	res, err := DB.Exec(`UPDATE patch_schedules SET name = COALESCE(NULLIF($2, ''), name), window_start = $3::time, window_end = $4::time,
		timezone = $5, enabled = $6, blackout_dates = $7 WHERE id = $1`,
		s.ID, s.Name, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ","))
	if err != nil {
		return nameErr(err)
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// DeleteSchedule removes a schedule; its nodes move to the default schedule.
// The default schedule cannot be deleted.
func DeleteSchedule(id int) error {
	if DB == nil {
		return errNoDB
	}
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	// Hosts on a deleted container schedule go back to "after the host patch".
	if _, err := tx.Exec(`UPDATE nodes SET container_mode = 'after_host', container_schedule_id = NULL
		WHERE container_schedule_id = $1`, id); err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM patch_schedules WHERE id = $1 AND id <> $2`, id, DefaultSchedule)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return tx.Commit()
}

// MarkScheduleDone records that the schedule's window of the given local
// date completed.
func MarkScheduleDone(id int, date string) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE patch_schedules SET last_run_date = $2::date WHERE id = $1`, id, date)
	return err
}

// SetNodeSchedule moves a node to a schedule (sql.ErrNoRows if either is
// unknown).
func SetNodeSchedule(nodeID string, scheduleID int) error {
	if DB == nil {
		return errNoDB
	}
	res, err := DB.Exec(`UPDATE nodes SET schedule_id = $2 WHERE mac_address = $1
		AND EXISTS (SELECT 1 FROM patch_schedules WHERE id = $2 AND kind = 'hosts')`, nodeID, scheduleID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// SetScheduleOrder puts nodeIDs on the schedule in the given patch order
// (slots 10, 20, ...). Nodes of the schedule that are not listed keep their
// slot. Unknown node or schedule IDs return sql.ErrNoRows and change nothing.
func SetScheduleOrder(scheduleID int, nodeIDs []string) error {
	if DB == nil {
		return errNoDB
	}
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	for i, id := range nodeIDs {
		res, err := tx.Exec(`UPDATE nodes SET schedule_id = $2, slot = $3 WHERE mac_address = $1
			AND EXISTS (SELECT 1 FROM patch_schedules WHERE id = $2 AND kind = 'hosts')`, id, scheduleID, (i+1)*10)
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n == 0 {
			return sql.ErrNoRows
		}
	}
	return tx.Commit()
}

// GetSettings returns the default schedule and the pause switch.
func GetSettings() (Settings, error) {
	if DB == nil {
		return Settings{}, errNoDB
	}
	s, err := GetSchedule(DefaultSchedule)
	if err != nil {
		return Settings{Schedule: s}, err
	}
	set := Settings{Schedule: s}
	err = DB.QueryRow(`SELECT paused FROM settings WHERE id = 1`).Scan(&set.Paused)
	return set, err
}

// IsPaused reports whether the patch window is paused (all patch_schedules).
func IsPaused() (bool, error) {
	if DB == nil {
		return false, errNoDB
	}
	var p bool
	err := DB.QueryRow(`SELECT paused FROM settings WHERE id = 1`).Scan(&p)
	return p, err
}

// SaveSettings stores the default schedule (not last_run_date or paused).
func SaveSettings(s Settings) error {
	s.ID = DefaultSchedule
	return SaveSchedule(s.Schedule)
}
