package db

import (
	"database/sql"
	"errors"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// ErrDuplicateName is returned when a schedule name is already taken.
var ErrDuplicateName = errors.New("schedule name already exists")

const scheduleColumns = `id, name, to_char(window_start,'HH24:MI'), to_char(window_end,'HH24:MI'), timezone, enabled,
	to_char(last_run_date,'YYYY-MM-DD'), blackout_dates`

func scanSchedule(row interface{ Scan(...any) error }) (Schedule, error) {
	var s Schedule
	var blackout string
	err := row.Scan(&s.ID, &s.Name, &s.WindowStart, &s.WindowEnd, &s.Timezone, &s.Enabled, &s.LastRunDate, &blackout)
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
	err := DB.QueryRow(`INSERT INTO patch_schedules (name, window_start, window_end, timezone, enabled, blackout_dates)
		VALUES ($1, $2::time, $3::time, $4, $5, $6) RETURNING id`,
		s.Name, s.WindowStart, s.WindowEnd, s.Timezone, s.Enabled, strings.Join(s.BlackoutDates, ",")).Scan(&id)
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
	res, err := DB.Exec(`DELETE FROM patch_schedules WHERE id = $1 AND id <> $2`, id, DefaultSchedule)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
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
		AND EXISTS (SELECT 1 FROM patch_schedules WHERE id = $2)`, nodeID, scheduleID)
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
			AND EXISTS (SELECT 1 FROM patch_schedules WHERE id = $2)`, id, scheduleID, (i+1)*10)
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
