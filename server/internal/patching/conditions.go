package patching

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
	"time"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/webhooks"
)

// conditionInterval is how often the host conditions are checked.
const conditionInterval = 10 * time.Minute

// conditionStartDelay skips the checks after a start until the agents have
// reconnected; otherwise every host would be reported offline, then resolved.
const conditionStartDelay = 5 * time.Minute

// conditionsDue reports whether the conditions, last checked at last, are
// checked now.
func conditionsDue(last time.Time) bool {
	return now().Sub(startedAt) >= conditionStartDelay && now().Sub(last) >= conditionInterval
}

// reminderInterval repeats the notice of a condition that lasts.
const reminderInterval = 24 * time.Hour

// activeCondition is a condition that holds now. It is notified once it
// has lasted delay (measured from when it was first seen).
type activeCondition struct {
	name, msg string
	delay     time.Duration
}

type conditionKey struct{ node, event string }

// evaluate returns the condition events that hold for nodes at t, for the
// events that are switched on in rules (see db.Notifications.WithDefaults).
func evaluate(nodes []db.Node, online func(string) bool, rules map[string]db.EventRule, t time.Time) map[conditionKey]activeCondition {
	out := map[conditionKey]activeCondition{}
	on := func(event string) (int, bool) {
		r, ok := rules[event]
		return r.Threshold, ok && r.On != nil && *r.On
	}
	for _, n := range nodes {
		add := func(event, msg string, delay time.Duration) {
			out[conditionKey{n.ID, event}] = activeCondition{n.Name(), n.Name() + ": " + msg, delay}
		}
		// Every heartbeat stores the agent version; enrollment alone leaves it
		// empty (and last_heartbeat at the enrollment time): never connected.
		if h, ok := on("host_offline"); ok && !online(n.ID) && n.AgentVersion != "" && t.Sub(n.LastHeartbeat) > time.Duration(h)*time.Hour {
			add("host_offline", fmt.Sprintf("offline for more than %d hours (last seen %s)", h, n.LastHeartbeat.UTC().Format("2006-01-02 15:04 UTC")), 0)
		}
		if pct, ok := on("disk_full"); ok {
			// shortcut: one condition per host for its fullest filesystem, so a report without the full filesystem (but with others) resolves it; track per filesystem if hosts report partial disk lists.
			if path, used := fullestDisk(n.Metrics); used > float64(pct) {
				add("disk_full", fmt.Sprintf("filesystem %s is %.0f%% full", path, used), 0)
			}
		}
		if d, ok := on("reboot_pending"); ok && n.RebootRequired {
			add("reboot_pending", fmt.Sprintf("a reboot has been pending for more than %d days", d), days(d))
		}
		if d, ok := on("security_pending"); ok && hasSecurityUpdates(n.PendingPackages) {
			add("security_pending", fmt.Sprintf("security updates have been pending for more than %d days", d), days(d))
		}
		if d, ok := on("enrollment_expiring"); ok && n.EnrollmentExpires != nil && n.EnrollmentExpires.Sub(t) < days(d) {
			add("enrollment_expiring", "the enrollment expires on "+n.EnrollmentExpires.UTC().Format("2006-01-02")+"; reinstall the agent", 0)
		}
		// As the agent rollout: a server without a release version has nothing to compare.
		if d, ok := on("agent_outdated"); ok && AgentVersion != "" && AgentVersion != "dev" && n.AgentVersion != "" && n.AgentVersion != AgentVersion {
			add("agent_outdated", fmt.Sprintf("agent %s differs from the server's %s for more than %d days", n.AgentVersion, AgentVersion, d), days(d))
		}
		if m, ok := on("clock_skew"); ok && n.ClockSkew != nil && max(*n.ClockSkew, -*n.ClockSkew) > m*60 {
			add("clock_skew", fmt.Sprintf("the clock is off by %d seconds", *n.ClockSkew), 0)
		}
	}
	return out
}

func days(d int) time.Duration { return time.Duration(d) * 24 * time.Hour }

// fullestDisk returns the most used filesystem of an agent's metrics and its
// usage in percent.
func fullestDisk(metrics json.RawMessage) (string, float64) {
	var m struct {
		Disks []struct {
			Path        string `json:"path"`
			Free, Total uint64
		} `json:"disks"`
	}
	path, worst := "", 0.0
	if json.Unmarshal(metrics, &m) != nil {
		return path, worst
	}
	for _, d := range m.Disks {
		if d.Total == 0 || d.Free > d.Total {
			continue
		}
		if used := 100 - float64(d.Free)/float64(d.Total)*100; used > worst {
			path, worst = d.Path, used
		}
	}
	return path, worst
}

func hasSecurityUpdates(packages json.RawMessage) bool {
	var list []struct {
		Security bool `json:"security"`
	}
	_ = json.Unmarshal(packages, &list)
	for _, p := range list {
		if p.Security {
			return true
		}
	}
	return false
}

// checkConditions notifies the condition events that hold (once, then once
// a day) and the ones that ended. While notifications are off nothing is
// sent and nothing is marked as notified; conditions are still tracked, so
// their durations count.
func checkConditions() {
	set, _, err := db.GetNotifications()
	if err != nil {
		return
	}
	nodes, err := db.ListNodes()
	if err != nil {
		return
	}
	stored, err := db.ListConditions()
	if err != nil {
		log.Printf("Reading host conditions failed: %v", err)
		return
	}
	t := now()
	active := evaluate(nodes, isOnline, set.Events, t)
	// Missing data (no disk reading, unknown package list) neither raises
	// nor resolves these conditions.
	unknown := map[conditionKey]bool{}
	for _, n := range nodes {
		if path, _ := fullestDisk(n.Metrics); path == "" {
			unknown[conditionKey{n.ID, "disk_full"}] = true
		}
		if p := string(n.PendingPackages); p == "" || p == "null" {
			unknown[conditionKey{n.ID, "security_pending"}] = true
		}
	}
	known := map[conditionKey]db.Condition{}
	for _, c := range stored {
		key := conditionKey{c.NodeID, c.Event}
		if _, ok := active[key]; ok {
			known[key] = c
			continue
		}
		if unknown[key] {
			continue
		}
		// Ended, switched off, or the host is gone.
		if c.NotifiedAt != nil {
			if !set.Enabled {
				// shortcut: the row keeps its old first_seen, so a new occurrence before notifications are on reuses that timer; needs a "resolved" column to separate them.
				continue // the resolved notice waits until notifications are on
			}
			if r := set.Events[c.Event]; r.On != nil && *r.On {
				notify(webhooks.WebhookPayload{Event: c.Event, Message: "Resolved: " + c.Name + ": no longer " + strings.ReplaceAll(c.Event, "_", " "), NodeMac: c.NodeID})
			}
		}
		if err := db.DeleteCondition(c.NodeID, c.Event); err != nil {
			log.Printf("Removing host condition failed: %v", err)
		}
	}
	for key, a := range active {
		c, seen := known[key]
		if !seen {
			c = db.Condition{NodeID: key.node, Event: key.event, Name: a.name, FirstSeen: t}
		}
		send := set.Enabled && t.Sub(c.FirstSeen) >= a.delay && (c.NotifiedAt == nil || t.Sub(*c.NotifiedAt) >= reminderInterval)
		if send {
			notify(webhooks.WebhookPayload{Event: key.event, Message: a.msg, NodeMac: key.node})
			// shortcut: delivery runs in the background, so a failed delivery still counts as notified until the next reminder; needs per-target delivery state (a schema change) if missed alerts matter.
			c.NotifiedAt, c.Name = &t, a.name
		}
		if !seen || send {
			if err := db.SaveCondition(c); err != nil {
				log.Printf("Saving host condition failed: %v", err)
			}
		}
	}
}
