package patching

import (
	"errors"
	"fmt"
	"log"
	"slices"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// NextRun returns the next start of an enabled schedule, or "".
func NextRun(sch db.Schedule) string {
	if !sch.Enabled {
		return ""
	}
	next, err := nextStart(sch, now())
	if err != nil {
		return ""
	}
	return next.Format(time.RFC3339)
}

// ringDepths returns the number of predecessors (rings) of each schedule.
func ringDepths(schedules []db.Schedule) map[int]int {
	byID := map[int]db.Schedule{}
	for _, sch := range schedules {
		byID[sch.ID] = sch
	}
	out := map[int]int{}
	for _, sch := range schedules {
		d := 0
		// Bounded: a cycle must not loop forever.
		for p := sch.AfterScheduleID; p != nil && d < len(schedules); p = byID[*p].AfterScheduleID {
			d++
		}
		out[sch.ID] = d
	}
	return out
}

// ringBlocked says why a window of sch on date must not start because of
// its predecessor (rings), or "".
// shortcut: compares the predecessor's local date with sch's; schedules in timezones a date apart may block a day; store the window end time if that matters.
func ringBlocked(sch db.Schedule, date string) string {
	if sch.AfterScheduleID == nil {
		return ""
	}
	pred, err := db.GetSchedule(*sch.AfterScheduleID)
	if err != nil {
		return "its predecessor schedule cannot be read"
	}
	return ringReason(pred, date)
}

func ringReason(pred db.Schedule, date string) string {
	switch {
	case pred.LastRunDate == nil || *pred.LastRunDate != date:
		return fmt.Sprintf("%q has not completed a window on %s", pred.Name, date)
	case pred.LastRunFailed > 0:
		return fmt.Sprintf("%d host(s) failed in the window of %q", pred.LastRunFailed, pred.Name)
	}
	return ""
}

// schedulesInUse returns the IDs of the schedules that have hosts.
func schedulesInUse(nodes []db.Node) map[int]bool {
	used := map[int]bool{}
	for _, n := range nodes {
		used[n.ScheduleID] = true
		if n.ContainerMode == "schedule" && n.ContainerScheduleID != nil {
			used[*n.ContainerScheduleID] = true
		}
	}
	return used
}

// reportOpenedAndClosed sends window_missed for windows that closed while
// another window ran from 'from' to 'to' (either opened and closed inside
// [from, to], or already open at 'from' and closed before a queued manual
// window ended). Windows still open are picked up by the next tick.
func (s *Scheduler) reportOpenedAndClosed(from, to time.Time, skip map[int]bool) {
	schedules, err := db.ListSchedules()
	if err != nil {
		return
	}
	nodes, err := db.ListNodes()
	if err != nil {
		return
	}
	used := schedulesInUse(nodes)
	for _, sch := range schedules {
		if !sch.Enabled || !used[sch.ID] || skip[sch.ID] {
			continue
		}
		loc, lerr := time.LoadLocation(sch.Timezone)
		if lerr != nil {
			continue
		}
		localFrom := from.In(loc)
		// Advance by calendar day in the schedule's timezone (DST fall-back safe).
		start, end, err := window(sch, localFrom)
		if err != nil || !end.After(from) {
			start, end, err = window(sch, localFrom.AddDate(0, 0, 1))
		}
		date := start.Format("2006-01-02")
		if err != nil || !end.After(from) || !start.Before(to) || end.After(to) ||
			(sch.LastRunDate != nil && *sch.LastRunDate == date) || slices.Contains(sch.BlackoutDates, date) {
			continue
		}
		log.Printf("Window %q (%s): opened and closed while another window ran", sch.Name, date)
		notify(webhooks.WebhookPayload{Event: "window_missed", Message: fmt.Sprintf("Patch window %q of %s was not started: it opened and closed while another window ran.", sch.Name, date)})
	}
}

// window returns the window that starts on t's date in the schedule's
// timezone. An end before the start is on the next day (23:00 to 02:00).
func window(set db.Schedule, t time.Time) (start, end time.Time, err error) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return start, end, err
	}
	t = t.In(loc)
	at := func(hhmm string, day int) (time.Time, error) {
		p, err := time.ParseInLocation("15:04", hhmm, loc)
		if err != nil {
			return time.Time{}, err
		}
		return time.Date(t.Year(), t.Month(), t.Day()+day, p.Hour(), p.Minute(), 0, 0, loc), nil
	}
	if start, err = at(set.WindowStart, 0); err != nil {
		return start, end, err
	}
	if end, err = at(set.WindowEnd, 0); err != nil {
		return start, end, err
	}
	// Past midnight is decided by the configured times (HH:MM compares as
	// text), not by the instants: a DST change can move a start past its end.
	if set.WindowEnd < set.WindowStart {
		end, _ = at(set.WindowEnd, 1)
	}
	if !end.After(start) {
		return start, end, errors.New("window is empty (equal times, or lost in a clock change)")
	}
	return start, end, nil
}

// openWindow returns the window that is open at t: the one that started
// today, or yesterday's when it runs past midnight.
func openWindow(set db.Schedule, t time.Time) (start, end time.Time, ok bool) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return start, end, false
	}
	for _, day := range []int{0, -1} {
		// Calendar days in the window's timezone, not 24h steps (DST).
		start, end, err = window(set, t.In(loc).AddDate(0, 0, day))
		if err == nil && !t.Before(start) && t.Before(end) {
			return start, end, true
		}
	}
	return start, end, false
}

// due reports whether a window of the schedule should run now, and the date
// it started on.
func due(set db.Schedule, t time.Time) (string, bool) {
	start, _, ok := openWindow(set, t)
	if !ok || !set.Enabled {
		return "", false
	}
	date := start.Format("2006-01-02")
	if (set.LastRunDate != nil && *set.LastRunDate == date) || slices.Contains(set.BlackoutDates, date) {
		return date, false
	}
	return date, true
}

// nextStart returns the start of the window that is due now, or else of
// the next one, skipping blackout dates and dates already run.
func nextStart(set db.Schedule, t time.Time) (time.Time, error) {
	loc, err := time.LoadLocation(set.Timezone)
	if err != nil {
		return time.Time{}, err
	}
	if _, ok := due(set, t); ok {
		start, _, _ := openWindow(set, t)
		return start, nil
	}
	local := t.In(loc)
	for day := 0; day < 400; day++ {
		// Calendar days in the window's timezone: 24h steps skip or repeat
		// a date around DST changes.
		start, _, err := window(set, local.AddDate(0, 0, day))
		if err != nil {
			if set.WindowStart == set.WindowEnd {
				return start, err
			}
			continue // this date's window is lost in a clock change
		}
		date := start.Format("2006-01-02")
		if slices.Contains(set.BlackoutDates, date) || (set.LastRunDate != nil && *set.LastRunDate == date) {
			continue
		}
		if day > 0 || t.Before(start) {
			return start, nil
		}
	}
	return time.Time{}, errors.New("no window in the next 400 days")
}
