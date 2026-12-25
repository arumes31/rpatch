package patching

import (
	"context"
	"fmt"
	"log"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// containerOptions encodes the container settings, the node's excluded
// containers and the container to update alone (only, may be "") as
// "key=value" entries for the signed Packages field of a container command
// (see the agent's containers.ParseOptions). Older agents ignore keep=,
// exclude= and only= and use cleanup=. Names are validated when stored, and
// again by the agent.
func containerOptions(nodeID, only string) ([]string, error) {
	c, err := db.GetContainerSettings()
	if err != nil {
		return nil, err
	}
	excl, err := db.ContainerExclusions(nodeID)
	if err != nil {
		return nil, err
	}
	opts := []string{
		"cleanup=" + strconv.FormatBool(c.KeepImages <= 1),
		"keep=" + strconv.Itoa(c.KeepImages),
		"include_stopped=" + strconv.FormatBool(c.IncludeStopped),
		"revive_stopped=" + strconv.FormatBool(c.ReviveStopped),
		"label_enable=" + strconv.FormatBool(c.LabelEnable),
		"stop_timeout=" + strconv.Itoa(c.StopTimeout),
	}
	for _, name := range excl[nodeID] {
		opts = append(opts, "exclude="+name)
	}
	if only != "" {
		opts = append(opts, "only="+only)
	}
	return opts, nil
}

const (
	containerTimeout = 185 * time.Minute // the agent's 180 plus margin
	containerCheck   = 35 * time.Minute
	// After a container step changed something (it may have restarted the
	// reverse proxy agents connect through), an offline host gets this long
	// to come back before the window skips it.
	containerReconnect = 3 * time.Minute
)

// dockerStartWait is how long to wait before retrying a container job that
// found no Docker daemon yet (right after a reboot).
var dockerStartWait = time.Minute

// containerStep runs a container job on n and waits for it. It returns the
// number of updated containers and an error text for the summary; err is
// set only when ctx ended. Container failures never count toward the
// window's failure stop or retry.
func containerStep(ctx context.Context, n db.Node, action string) (int, string, error) {
	timeout := containerTimeout
	if action == "check_containers" {
		timeout = containerCheck
	}
	job, err := waitForJob(ctx, n, action, timeout)
	if err != nil {
		return 0, "", err
	}
	// Right after a reboot the Docker daemon (or the agent's first Docker
	// probe) may not be ready yet: retry once.
	if job.State != "ok" && (strings.Contains(job.Error+job.Output, "listing containers") || strings.Contains(job.Error, ErrNoDocker.Error())) {
		log.Printf("Window: Docker on %s not ready; retrying %s once", n.Hostname, action)
		select {
		case <-ctx.Done():
			return 0, "", ctx.Err()
		case <-time.After(dockerStartWait):
		}
		if job, err = waitForJob(ctx, n, action, timeout); err != nil {
			return 0, "", err
		}
	}
	updated := job.ContainersUpdated
	if job.State != "ok" {
		return updated, job.Error, nil
	}
	return updated, "", nil
}

// effectiveContainerMode is the node's container mode; "schedule" without a
// schedule (its schedule was deleted concurrently) counts as "after_host".
func effectiveContainerMode(n db.Node) string {
	if n.ContainerMode == "schedule" && n.ContainerScheduleID == nil {
		return "after_host"
	}
	return n.ContainerMode
}

// awaitReconnect waits up to containerReconnect for n to come back online.
func awaitReconnect(ctx context.Context, n db.Node) {
	deadline := now().Add(containerReconnect)
	for !isOnline(n.ID) && now().Before(deadline) {
		select {
		case <-ctx.Done():
			return
		case <-time.After(pollInterval):
		}
	}
}

// containerSummary is the container part of a window summary.
func containerSummary(updates map[string]int, failed []string) string {
	out := ""
	if len(updates) > 0 {
		total := 0
		var hosts []string
		for h, n := range updates {
			total += n
			hosts = append(hosts, fmt.Sprintf("%s (%d)", h, n))
		}
		slices.Sort(hosts)
		out += fmt.Sprintf(" Containers: %d updated on %s.", total, strings.Join(hosts, ", "))
	}
	if len(failed) > 0 {
		out += " Container failures: " + strings.Join(failed, "; ") + "."
	}
	return out
}

// runContainerWindow updates the containers of the hosts on a container
// schedule, one host at a time. Container failures never stop the window.
func (s *Scheduler) runContainerWindow(ctx context.Context, set db.Schedule, nodes []db.Node, end time.Time) bool {
	updates := map[string]int{}
	var failed, skipped []string
	stop := ""
	var lastChange time.Time
	cutoff := end.Add(-10 * time.Minute)
	for _, n := range nodes {
		if stop == "" && (!s.waitWhilePaused(ctx, end) || now().After(cutoff)) {
			if ctx.Err() != nil {
				return false
			}
			stop = "window ended"
		}
		if stop != "" {
			skipped = append(skipped, n.Name()+" ("+stop+")")
			continue
		}
		if !isOnline(n.ID) && now().Sub(lastChange) < containerReconnect {
			awaitReconnect(ctx, n)
		}
		// The policy may have changed since the window started.
		if fresh, err := db.GetNode(n.ID); err == nil {
			n = fresh
		}
		switch {
		case effectiveContainerMode(n) != "schedule" || *n.ContainerScheduleID != set.ID:
			skipped = append(skipped, n.Name()+" (moved off this schedule)")
			continue
		case n.Excluded:
			skipped = append(skipped, n.Name()+" (excluded)")
			continue
		case !isOnline(n.ID):
			skipped = append(skipped, n.Name()+" (offline)")
			continue
		case !n.HasDocker():
			skipped = append(skipped, n.Name()+" (no Docker)")
			continue
		}
		s.setCurrent(true, n.Hostname+" (containers)")
		updated, msg, err := containerStep(ctx, n, "update_containers")
		if err != nil {
			return false
		}
		if updated > 0 {
			updates[n.Name()] += updated
			lastChange = now()
		}
		if msg != "" {
			failed = append(failed, n.Name()+": "+msg)
		}
	}
	msg := fmt.Sprintf("Container window %q done: %d host(s).", set.Name, len(nodes)-len(skipped))
	if len(updates) == 0 && len(failed) == 0 {
		msg += " No container updates."
	}
	msg += containerSummary(updates, failed)
	if len(skipped) > 0 {
		msg += " Skipped: " + strings.Join(skipped, ", ") + "."
	}
	s.lastFailed = len(failed)
	log.Printf("%q", msg)
	notify(webhooks.WebhookPayload{Event: "window_summary", Message: msg})
	return true
}
