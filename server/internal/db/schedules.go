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

// ContainerSettings are the Watchtower-style options of container updates.
type ContainerSettings struct {
	// KeepImages is how many images an update replaced are kept per image (0-5).
	KeepImages     int  `json:"keep_images"`
	IncludeStopped bool `json:"include_stopped"`
	ReviveStopped  bool `json:"revive_stopped"`
	LabelEnable    bool `json:"label_enable"`
	StopTimeout    int  `json:"stop_timeout"` // seconds
	// Cleanup is the option of older versions (and version 1 exports): it is
	// only read, and replaces KeepImages (true: 1, false: 5). See Normalize.
	Cleanup *bool `json:"cleanup,omitempty"`
}

// Normalize turns the legacy cleanup option into KeepImages.
func (c *ContainerSettings) Normalize() {
	if c.Cleanup != nil {
		c.KeepImages = map[bool]int{true: 1, false: 5}[*c.Cleanup]
		c.Cleanup = nil
	}
}

// GetContainerSettings returns the container update options.
func GetContainerSettings() (ContainerSettings, error) {
	var c ContainerSettings
	if DB == nil {
		return c, errNoDB
	}
	err := DB.QueryRow(`SELECT container_keep_images, container_include_stopped, container_revive_stopped, container_label_enable,
		container_stop_timeout FROM settings WHERE id = 1`).Scan(&c.KeepImages, &c.IncludeStopped, &c.ReviveStopped, &c.LabelEnable, &c.StopTimeout)
	return c, err
}

// SaveContainerSettings stores the container update options.
func SaveContainerSettings(c ContainerSettings) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE settings SET container_keep_images = $1, container_include_stopped = $2, container_revive_stopped = $3,
		container_label_enable = $4, container_stop_timeout = $5 WHERE id = 1`, c.KeepImages, c.IncludeStopped, c.ReviveStopped, c.LabelEnable, c.StopTimeout)
	return err
}

// ErrDuplicateName is returned when a schedule name is already taken.
var ErrDuplicateName = errors.New("schedule name already exists")

const scheduleColumns = `id, name, kind, to_char(window_start,'HH24:MI'), to_char(window_end,'HH24:MI'), timezone, enabled,
	to_char(last_run_date,'YYYY-MM-DD'), blackout_dates, after_schedule_id, last_run_failed, to_char(check_date,'YYYY-MM-DD')`

func scanSchedule(row interface{ Scan(...any) error }) (Schedule, error) {
	var s Schedule
	var blackout string
	err := row.Scan(&s.ID, &s.Name, &s.Kind, &s.WindowStart, &s.WindowEnd, &s.Timezone, &s.Enabled, &s.LastRunDate, &blackout, &s.AfterScheduleID, &s.LastRunFailed, &s.CheckDate)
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
	return listSchedulesQ(DB)
}

func listSchedulesQ(q querier) ([]Schedule, error) {
	rows, err := q.Query(`SELECT ` + scheduleColumns + ` FROM patch_schedules ORDER BY id`)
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

// IsUniqueViolation reports whether err is a unique-constraint violation.
func IsUniqueViolation(err error) bool {
	var pg *pgconn.PgError
	return errors.As(err, &pg) && pg.Code == "23505"
}

func nameErr(err error) error {
	if IsUniqueViolation(err) {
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
	err := DB.QueryRow(`INSERT INTO patch_schedules (name, window_start, window_end, timezone, enabled, blackout_dates, kind, after_schedule_id)
		VALUES ($1, $2::time, $3::time, $4, $5, $6, $7, $8) RETURNING id`,
		s.Name, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ","), s.Kind, s.AfterScheduleID).Scan(&id)
	return id, nameErr(err)
}

// SaveSchedule updates a schedule (not last_run_date). An empty name keeps
// the current one.
func SaveSchedule(s Schedule) error {
	if DB == nil {
		return errNoDB
	}
	res, err := DB.Exec(`UPDATE patch_schedules SET name = COALESCE(NULLIF($2, ''), name), window_start = $3::time, window_end = $4::time,
		timezone = $5, enabled = $6, blackout_dates = $7, after_schedule_id = $8 WHERE id = $1`,
		s.ID, s.Name, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ","), s.AfterScheduleID)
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
// date completed, and how many hosts failed in it.
func MarkScheduleDone(id int, date string, failed int) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE patch_schedules SET last_run_date = $2::date, last_run_failed = $3 WHERE id = $1`, id, date, failed)
	return err
}

// claimDate sets a date column of a schedule unless it already holds date,
// and reports whether it changed: the caller may act once per day.
func claimDate(column string, id int, date string) (bool, error) {
	if DB == nil {
		return false, errNoDB
	}
	res, err := DB.Exec(`UPDATE patch_schedules SET `+column+` = $2::date WHERE id = $1 AND `+column+` IS DISTINCT FROM $2::date`, id, date) // #nosec G202 -- column is a constant of the callers below.
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ClaimBlocked reports whether the blocked-window notice of this date is
// still to be sent, and records it as sent.
func ClaimBlocked(id int, date string) (bool, error) { return claimDate("blocked_date", id, date) }

// ClaimDailyCheck reports whether the daily update check of this date is
// still to be run, and records it as started.
func ClaimDailyCheck(id int, date string) (bool, error) { return claimDate("check_date", id, date) }

// DailyCheck is the daily update check setting.
type DailyCheck struct {
	Enabled bool   `json:"enabled"`
	Time    string `json:"time"` // HH:MM in each schedule's timezone
}

// GetDailyCheck returns the daily update check setting.
func GetDailyCheck() (DailyCheck, error) {
	var d DailyCheck
	if DB == nil {
		return d, errNoDB
	}
	err := DB.QueryRow(`SELECT daily_check, to_char(daily_check_time,'HH24:MI') FROM settings WHERE id = 1`).Scan(&d.Enabled, &d.Time)
	return d, err
}

// SaveDailyCheck stores the daily update check setting.
func SaveDailyCheck(d DailyCheck) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE settings SET daily_check = $1, daily_check_time = $2::time WHERE id = 1`, d.Enabled, d.Time)
	return err
}

// SetScheduleOrder puts nodeIDs on the schedule in the given patch order
// (slots 10, 20, ...). Nodes of the schedule that are not listed keep their
// slot. Unknown node or schedule IDs return sql.ErrNoRows and change nothing.
func SetScheduleOrder(scheduleID int, nodeIDs []string) error {
	if DB == nil {
		return errNoDB
	}
	if len(nodeIDs) == 0 {
		return sql.ErrNoRows
	}
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	res, err := tx.Exec(`UPDATE nodes SET schedule_id = $1, slot = ord.pos * 10
		FROM unnest($2::varchar[]) WITH ORDINALITY AS ord(mac, pos)
		WHERE nodes.mac_address = ord.mac
			AND EXISTS (SELECT 1 FROM patch_schedules WHERE id = $1 AND kind = 'hosts')`, scheduleID, nodeIDs)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n != int64(len(nodeIDs)) {
		return sql.ErrNoRows
	}
	return tx.Commit()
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
