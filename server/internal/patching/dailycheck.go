package patching

import (
	"context"
	"log"
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
)

// dailyCheckWorkers is how many daily update checks run at the same time.
var dailyCheckWorkers = 3

// checkTimeout bounds the wait for one daily check job.
const checkTimeout = 30 * time.Minute

// checkDue reports whether the daily update check of sch is due at t (the
// check time hhmm has passed today in its timezone and its window is not
// open), and the local date.
func checkDue(sch db.Schedule, hhmm string, t time.Time) (string, bool) {
	loc, err := time.LoadLocation(sch.Timezone)
	if err != nil || sch.Kind != db.KindHosts || !sch.Enabled {
		return "", false
	}
	at, err := time.ParseInLocation("15:04", hhmm, loc)
	if err != nil {
		return "", false
	}
	local := t.In(loc)
	day := local
	if local.Hour()*60+local.Minute() < at.Hour()*60+at.Minute() {
		// Not yet today; yesterday's check is still due if it fell into a
		// window that ran past midnight (it waited for the window's end).
		day = local.AddDate(0, 0, -1)
		start, end, err := window(sch, day)
		checkAt := time.Date(day.Year(), day.Month(), day.Day(), at.Hour(), at.Minute(), 0, 0, loc)
		if err != nil || checkAt.Before(start) || !checkAt.Before(end) {
			return "", false
		}
	}
	if _, _, open := openWindow(sch, t); open {
		return "", false // later, once the window closed
	}
	return day.Format("2006-01-02"), true
}

// dailyCheck starts the daily update check of every schedule that is due,
// once per schedule and day, in the background. Hosts that are offline or
// busy are skipped; nothing starts while a window or an agent update runs
// (a check job would stop the update at its host).
func (s *Scheduler) dailyCheck(ctx context.Context) {
	rolloutMu.Lock()
	if s.isRunning() || rollout.Running || !s.checking.CompareAndSwap(false, true) {
		rolloutMu.Unlock()
		return
	}
	rolloutMu.Unlock()
	started := false
	defer func() {
		if !started {
			s.checking.Store(false)
		}
	}()
	set, err := db.GetDailyCheck()
	if err != nil || !set.Enabled {
		return
	}
	schedules, err := db.ListSchedules()
	if err != nil {
		return
	}
	var dueSchedules []struct {
		sch  db.Schedule
		date string
	}
	for _, sch := range schedules {
		date, ok := checkDue(sch, set.Time, now())
		if !ok || (sch.CheckDate != nil && *sch.CheckDate == date) {
			continue
		}
		dueSchedules = append(dueSchedules, struct {
			sch  db.Schedule
			date string
		}{sch, date})
	}
	if len(dueSchedules) == 0 {
		return
	}
	// Read before claiming: a failed read must not use up today's claims.
	nodes, err := db.ListNodes()
	if err != nil {
		log.Printf("Daily check: cannot list nodes: %v", err)
		return
	}
	claimed := map[int]bool{}
	for _, ds := range dueSchedules {
		if first, err := db.ClaimDailyCheck(ds.sch.ID, ds.date); err != nil {
			log.Printf("Daily check of %q: %v", ds.sch.Name, err)
		} else if first {
			claimed[ds.sch.ID] = true
		}
	}
	if len(claimed) == 0 {
		return
	}
	var hosts []db.Node
	for _, n := range nodes {
		if claimed[n.ScheduleID] && isOnline(n.ID) {
			hosts = append(hosts, n)
		}
	}
	started = true
	s.bgwg.Add(1)
	go func() {
		defer s.bgwg.Done()
		defer s.checking.Store(false)
		s.runChecks(ctx, hosts)
	}()
}

// runChecks sends check_updates to hosts, dailyCheckWorkers at a time, and
// stops starting new checks when a window starts.
func (s *Scheduler) runChecks(ctx context.Context, hosts []db.Node) {
	log.Printf("Daily update check of %d host(s)", len(hosts))
	work := make(chan db.Node)
	var wg sync.WaitGroup
	for range dailyCheckWorkers {
		wg.Go(func() {
			for n := range work {
				// shortcut: hosts skipped while a window runs are checked on the next day's run; retry after the window if same-day checks matter.
				if s.isRunning() || ctx.Err() != nil {
					continue
				}
				id, err := Dispatch(n.ID, "check_updates", "schedule")
				if err != nil {
					continue // offline or busy
				}
				_, _ = Wait(ctx, id, checkTimeout)
			}
		})
	}
	for _, n := range hosts {
		work <- n
	}
	close(work)
	wg.Wait()
}
