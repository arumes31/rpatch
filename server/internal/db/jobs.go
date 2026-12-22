package db

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
)

var errNoDB = errors.New("database not initialized")

// Node is a managed host as shown in the UI and used by the scheduler.
type Node struct {
	ID             string     `json:"id"`
	Hostname       string     `json:"hostname"`
	OS             string     `json:"os"`
	OSVersion      string     `json:"os_version"`
	Kernel         string     `json:"kernel"`
	AgentVersion   string     `json:"agent_version"`
	LastHeartbeat  time.Time  `json:"last_heartbeat"`
	RebootRequired bool       `json:"reboot_required"`
	PendingUpdates int        `json:"pending_updates"`
	LastCheckAt    *time.Time `json:"last_check_at"`
	LastPatchAt    *time.Time `json:"last_patch_at"`
	AutoReboot     bool       `json:"auto_reboot"`
	Excluded       bool       `json:"excluded"`
	Slot           int        `json:"slot"`
	BootID         string     `json:"-"`
	DisplayName    string     `json:"display_name"`
	ScheduleID     int        `json:"schedule_id"`
	// Container updates: after_host (default), schedule, check or off.
	ContainerMode       string     `json:"container_mode"`
	ContainerScheduleID *int       `json:"container_schedule_id"`
	ContainersPending   int        `json:"containers_pending"` // -1 unknown
	ContainersCheckedAt *time.Time `json:"containers_checked_at"`
	ContainersUpdatedAt *time.Time `json:"containers_updated_at"`
	// Metrics is the agent's last host report (disks, memory, load), or null.
	Metrics json.RawMessage `json:"metrics"`
	// PendingPackages lists the upgrades found by the last check
	// ([{name, from, to, security}]), or null when unknown.
	PendingPackages json.RawMessage `json:"pending_packages"`
	// ClockSkew is the agent's clock minus the server's in seconds at the
	// last heartbeat, or null for agents that do not send their time.
	ClockSkew *int `json:"clock_skew"`
	// EnrollmentExpires is when the node's enrollment claim ends.
	EnrollmentExpires *time.Time `json:"enrollment_expires"`
}

// nullJSON passes JSON to SQL, or NULL for empty input (keeping "null" distinct
// so RecordResult's NULLIF clears pending_packages on a rejected list).
func nullJSON(b []byte) any {
	if len(b) == 0 {
		return nil
	}
	return string(b)
}

// IsContainerAction reports whether action checks or updates containers.
func IsContainerAction(action string) bool {
	return action == "check_containers" || action == "update_containers"
}

// Name is the name shown to people: the display name, or the hostname.
func (n Node) Name() string {
	if n.DisplayName != "" {
		return n.DisplayName
	}
	return n.Hostname
}

// HasDocker reports whether the node's agent reported a Docker daemon.
func (n Node) HasDocker() bool {
	var m struct {
		Docker *struct{} `json:"docker"`
	}
	return json.Unmarshal(n.Metrics, &m) == nil && m.Docker != nil
}

// HasContainer reports whether the node's agent listed a container of that
// name in its last heartbeat. Only agents that honour only= and exclude=
// send that list.
func (n Node) HasContainer(name string) bool {
	var m struct {
		Docker *struct {
			List []struct {
				Name string `json:"name"`
			} `json:"list"`
		} `json:"docker"`
	}
	if json.Unmarshal(n.Metrics, &m) != nil || m.Docker == nil {
		return false
	}
	for _, c := range m.Docker.List {
		if c.Name == name {
			return true
		}
	}
	return false
}

// Job is one command sent to an agent.
type Job struct {
	ID           string `json:"id"`
	NodeID       string `json:"node_id"`
	Hostname     string `json:"hostname"`
	Action       string `json:"action"`
	State        string `json:"state"`
	Trigger      string `json:"trigger"`
	Error        string `json:"error,omitempty"`
	Output       string `json:"output,omitempty"`
	RebootNeeded *bool  `json:"reboot_needed"`
	// ContainersUpdated is what a container job reported (0 for other jobs).
	ContainersUpdated int        `json:"containers_updated"`
	CreatedAt         time.Time  `json:"created_at"`
	FinishedAt        *time.Time `json:"finished_at"`
}

// Schedule is a daily patch window. Every node belongs to one schedule;
// DefaultSchedule cannot be deleted and holds new nodes.
type Schedule struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	// Kind is "hosts" (patch windows) or "containers" (container updates).
	Kind        string  `json:"kind"`
	WindowStart string  `json:"window_start"` // HH:MM
	WindowEnd   string  `json:"window_end"`   // HH:MM
	Timezone    string  `json:"timezone"`
	Enabled     bool    `json:"enabled"`
	LastRunDate *string `json:"last_run_date"`
	// BlackoutDates are local dates (YYYY-MM-DD) without a window.
	BlackoutDates []string `json:"blackout_dates"`
	// AfterScheduleID (host schedules): run only after that schedule's
	// window of the same day had no failed host.
	AfterScheduleID *int `json:"after_schedule_id"`
	// LastRunFailed is the number of failed hosts of the last window.
	LastRunFailed int `json:"last_run_failed"`
	// CheckDate is the last local date the daily update check was claimed.
	CheckDate *string `json:"-"`
}

// DefaultSchedule is the schedule of new nodes.
const DefaultSchedule = 1

const nodeColumns = `mac_address, hostname, COALESCE(os_name,''), COALESCE(os_version,''), COALESCE(kernel_version,''),
	COALESCE(agent_version,''), COALESCE(last_heartbeat, to_timestamp(0)), COALESCE(reboot_required,false), pending_updates,
	last_check_at, last_patch_at, auto_reboot, excluded, slot, COALESCE(boot_id,''), COALESCE(display_name,''), COALESCE(metrics::text,'null'), schedule_id,
	container_mode, container_schedule_id, containers_pending, containers_checked_at, containers_updated_at,
	COALESCE(pending_packages::text,'null'), clock_skew,
	(SELECT expires_at FROM node_enrollments e WHERE e.mac_address = nodes.mac_address)`

func scanNode(row interface{ Scan(...any) error }) (Node, error) {
	var n Node
	var metrics, packages string
	err := row.Scan(&n.ID, &n.Hostname, &n.OS, &n.OSVersion, &n.Kernel, &n.AgentVersion, &n.LastHeartbeat,
		&n.RebootRequired, &n.PendingUpdates, &n.LastCheckAt, &n.LastPatchAt, &n.AutoReboot, &n.Excluded, &n.Slot, &n.BootID,
		&n.DisplayName, &metrics, &n.ScheduleID,
		&n.ContainerMode, &n.ContainerScheduleID, &n.ContainersPending, &n.ContainersCheckedAt, &n.ContainersUpdatedAt, &packages,
		&n.ClockSkew, &n.EnrollmentExpires)
	n.Metrics = json.RawMessage(metrics)
	n.PendingPackages = json.RawMessage(packages)
	return n, err
}

// ListNodes returns enrolled nodes in patch order (slot, then hostname).
func ListNodes() ([]Node, error) {
	if DB == nil {
		return nil, errNoDB
	}
	return listNodesQ(DB)
}

func listNodesQ(q querier) ([]Node, error) {
	rows, err := q.Query(`SELECT ` + nodeColumns + ` FROM nodes
		WHERE mac_address IN (SELECT mac_address FROM node_enrollments) ORDER BY slot, hostname`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Node
	for rows.Next() {
		n, err := scanNode(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	return out, rows.Err()
}

// GetNode returns one node.
func GetNode(id string) (Node, error) {
	if DB == nil {
		return Node{}, errNoDB
	}
	return scanNode(DB.QueryRow(`SELECT `+nodeColumns+` FROM nodes WHERE mac_address = $1`, id))
}

// UpdateHeartbeat stores a heartbeat: the agent's
// self-reported state, its host metrics (valid JSON; nil keeps the stored
// ones, which are only rewritten when they differ), and the completion of
// open reboot jobs of a node that came back with a different boot ID. It
// returns the IDs of the completed reboot jobs. clockSkew is nil for agents
// that do not send their time. Only an enrolled node is written: a heartbeat
// racing DeleteNode must not bring the removed host back (the enrollment row
// lock orders the two, see DeleteNode).
func UpdateHeartbeat(id, hostname, osName, osVersion, kernel, bootID, agentVersion string, rebootRequired bool, metrics []byte, clockSkew *int) ([]string, error) {
	if DB == nil {
		return nil, errNoDB
	}
	var m any
	if metrics != nil {
		m = string(metrics)
	}
	// Two statements, so the node row is not held while job rows are locked:
	// RecordResult locks the job row before the node row.
	if _, err := DB.Exec(`INSERT INTO nodes (mac_address, hostname, os_name, os_version, kernel_version, boot_id, agent_version, reboot_required, last_heartbeat, metrics, clock_skew)
			SELECT $1::varchar, $2::varchar, $3::varchar, $4::varchar, $5::varchar, $6::varchar, $7::varchar, $8::boolean, CURRENT_TIMESTAMP, $9::jsonb, $10::int
			WHERE EXISTS (SELECT 1 FROM node_enrollments WHERE mac_address = $1::varchar FOR KEY SHARE)
			ON CONFLICT (mac_address) DO UPDATE SET hostname = EXCLUDED.hostname, os_name = EXCLUDED.os_name,
				os_version = EXCLUDED.os_version, kernel_version = EXCLUDED.kernel_version, boot_id = EXCLUDED.boot_id,
				agent_version = EXCLUDED.agent_version, reboot_required = EXCLUDED.reboot_required,
				last_heartbeat = CURRENT_TIMESTAMP, clock_skew = EXCLUDED.clock_skew,
				metrics = CASE WHEN $9::jsonb IS NULL OR nodes.metrics IS NOT DISTINCT FROM $9::jsonb THEN nodes.metrics ELSE $9::jsonb END`,
		id, hostname, osName, osVersion, kernel, bootID, agentVersion, rebootRequired, m, clockSkew); err != nil {
		return nil, err
	}
	if bootID == "" {
		return nil, nil
	}
	rows, err := DB.Query(`UPDATE jobs SET state = 'ok', error = NULL, finished_at = CURRENT_TIMESTAMP
		WHERE $2::varchar <> '' AND node_id = $1 AND action = 'reboot' AND state IN ('sent', 'rebooting')
			AND boot_id_before IS NOT NULL AND boot_id_before <> $2::varchar
		RETURNING id`, id, bootID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var done []string
	for rows.Next() {
		var jobID string
		if err := rows.Scan(&jobID); err != nil {
			return nil, err
		}
		done = append(done, jobID)
	}
	return done, rows.Err()
}

// MaxJobOutput caps the live output kept for a running job (bytes).
const MaxJobOutput = 1 << 20

// UpdateJobProgress stores live output of a job that is still running:
// appended to what is stored (until MaxJobOutput), or replacing it for
// agents that send their whole output tail each time.
func UpdateJobProgress(nodeID, jobID, output string, appendChunk bool) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE jobs SET output = CASE
			WHEN NOT $4::bool THEN $3::text
			WHEN octet_length(COALESCE(output,'')) < $5::int THEN COALESCE(output,'') || $3::text
			ELSE output END
		WHERE id = $1 AND node_id = $2 AND state = 'sent'`, jobID, nodeID, output, appendChunk, MaxJobOutput)
	return err
}

// PurgeJobs deletes jobs created more than days ago.
func PurgeJobs(days int) (int64, error) {
	if DB == nil {
		return 0, errNoDB
	}
	res, err := DB.Exec(`DELETE FROM jobs WHERE created_at < CURRENT_TIMESTAMP - make_interval(days => $1::int)`, days)
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

// LongestPatch returns the longest of the node's last 10 successful patch
// runs, or 0 without history.
func LongestPatch(nodeID string) (time.Duration, error) {
	if DB == nil {
		return 0, errNoDB
	}
	var secs sql.NullFloat64
	err := DB.QueryRow(`SELECT MAX(EXTRACT(EPOCH FROM finished_at - created_at)) FROM (
			SELECT created_at, finished_at FROM jobs
			WHERE node_id = $1 AND action = 'apply_updates' AND state = 'ok' AND finished_at IS NOT NULL
			ORDER BY created_at DESC LIMIT 10) recent`, nodeID).Scan(&secs)
	if err != nil || !secs.Valid {
		return 0, err
	}
	return time.Duration(secs.Float64 * float64(time.Second)), nil
}

// SetPaused pauses or resumes the patch window; it survives restarts.
func SetPaused(paused bool) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE settings SET paused = $1 WHERE id = 1`, paused)
	return err
}

// NodePatch holds the node settings to change; nil fields keep their value.
// DisplayName "" shows the hostname again. ContainerScheduleID belongs to
// ContainerMode: it is stored (or cleared) whenever the mode is set.
type NodePatch struct {
	AutoReboot          *bool
	Excluded            *bool
	Slot                *int
	DisplayName         *string
	ScheduleID          *int
	ContainerMode       *string
	ContainerScheduleID *int
}

// PatchNode applies p in one statement, so a request changes everything or
// nothing. sql.ErrNoRows: unknown node, or a schedule of the wrong kind.
func PatchNode(id string, p NodePatch) error {
	if DB == nil {
		return errNoDB
	}
	res, err := DB.Exec(`UPDATE nodes SET
			auto_reboot = COALESCE($2::bool, auto_reboot), excluded = COALESCE($3::bool, excluded), slot = COALESCE($4::int, slot),
			display_name = CASE WHEN $5::varchar IS NULL THEN display_name ELSE NULLIF($5::varchar,'') END,
			schedule_id = COALESCE($6::int, schedule_id),
			container_mode = COALESCE($7::varchar, container_mode),
			container_schedule_id = CASE WHEN $7::varchar IS NULL THEN container_schedule_id ELSE $8::int END
		WHERE mac_address = $1
			AND ($6::int IS NULL OR EXISTS (SELECT 1 FROM patch_schedules WHERE id = $6::int AND kind = 'hosts'))
			AND ($8::int IS NULL OR EXISTS (SELECT 1 FROM patch_schedules WHERE id = $8::int AND kind = 'containers'))`,
		id, p.AutoReboot, p.Excluded, p.Slot, p.DisplayName, p.ScheduleID, p.ContainerMode, p.ContainerScheduleID)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	return nil
}

// ErrNodeBusy is returned by CreateJob when the node already has an open job.
var ErrNodeBusy = errors.New("node already has an open job")

// CreateJob records a job before it is sent. bootID is the node's boot ID at
// that moment, used to confirm a reboot. A node has one open job at a time
// (ErrNodeBusy).
func CreateJob(nodeID, action, trigger, bootID string) (string, error) {
	if DB == nil {
		return "", errNoDB
	}
	var id string
	// FOR KEY SHARE waits for a DeleteNode in progress; a deleted node gets
	// no job (sql.ErrNoRows).
	err := DB.QueryRow(`INSERT INTO jobs (node_id, action, trigger, boot_id_before)
		SELECT $1::varchar, $2::varchar, $3::varchar, NULLIF($4::varchar,'')
		WHERE EXISTS (SELECT 1 FROM nodes WHERE mac_address = $1::varchar FOR KEY SHARE) RETURNING id`,
		nodeID, action, trigger, bootID).Scan(&id)
	if IsUniqueViolation(err) { // idx_jobs_one_open
		return "", ErrNodeBusy
	}
	return id, err
}

// FailJob marks an open job as failed.
func FailJob(id, reason string) error {
	if DB == nil {
		return errNoDB
	}
	_, err := DB.Exec(`UPDATE jobs SET state = 'failed', error = $2, finished_at = CURRENT_TIMESTAMP
		WHERE id = $1 AND state IN ('sent', 'rebooting')`, id, reason)
	return err
}

// RecordResult stores an agent's result for one of its own jobs and updates
// the node. A successful reboot result only moves the job to "rebooting";
// the job completes when the node returns with a new boot ID; a late one
// does not reopen a finished job (failed, e.g. after DeleteNode).
// packages is the pending package list (JSON) of a check, nil to keep the
// stored one, or "null" to mark it unknown; a successful apply_updates
// clears it.
func RecordResult(nodeID, jobID, action string, success bool, errText, output string, rebootNeeded bool, pending, containersPending, containersUpdated int, packages []byte) error {
	if DB == nil {
		return errNoDB
	}
	tx, err := DB.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	state := "failed"
	switch {
	case success && action == "reboot":
		state = "rebooting"
	case success:
		state = "ok"
	}
	res, err := tx.Exec(`UPDATE jobs SET state = $3::varchar, error = NULLIF($4::text,''), output = $5::text, reboot_needed = $6::bool,
			containers_updated = $7::int,
			finished_at = CASE WHEN $3::varchar = 'rebooting' THEN NULL ELSE CURRENT_TIMESTAMP END
		WHERE id = $1 AND node_id = $2 AND state IN ('sent', 'rebooting')`, jobID, nodeID, state, errText, output, rebootNeeded, containersUpdated)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return sql.ErrNoRows
	}
	if IsContainerAction(action) {
		// Container jobs say nothing about packages or reboots.
		if _, err := tx.Exec(`UPDATE nodes SET
				containers_pending = CASE WHEN $2::int >= 0 THEN $2::int ELSE containers_pending END,
				containers_checked_at = CASE WHEN $3::bool THEN CURRENT_TIMESTAMP ELSE containers_checked_at END,
				containers_updated_at = CASE WHEN $3::bool AND $4::text = 'update_containers' THEN CURRENT_TIMESTAMP ELSE containers_updated_at END
			WHERE mac_address = $1`, nodeID, containersPending, success, action); err != nil {
			return err
		}
		return tx.Commit()
	}
	if _, err := tx.Exec(`UPDATE nodes SET
			reboot_required = CASE WHEN $4::bool THEN $2::bool ELSE reboot_required END,
			pending_updates = CASE WHEN $3::int >= 0 THEN $3::int ELSE pending_updates END,
			last_check_at = CASE WHEN $4::bool AND $5::text IN ('check_updates','apply_updates') THEN CURRENT_TIMESTAMP ELSE last_check_at END,
			last_patch_at = CASE WHEN $4::bool AND $5::text = 'apply_updates' THEN CURRENT_TIMESTAMP ELSE last_patch_at END,
			pending_packages = CASE
				WHEN $4::bool AND $5::text = 'apply_updates' THEN '[]'::jsonb
				WHEN $4::bool AND $5::text = 'check_updates' AND $6::text IS NOT NULL THEN NULLIF($6::jsonb, 'null'::jsonb)
				ELSE pending_packages END
		WHERE mac_address = $1`, nodeID, rebootNeeded, pending, success, action, nullJSON(packages)); err != nil {
		return err
	}
	return tx.Commit()
}

// GetJob returns one job.
func GetJob(id string) (Job, error) {
	if DB == nil {
		return Job{}, errNoDB
	}
	var j Job
	var errText, output sql.NullString
	err := DB.QueryRow(`SELECT j.id, j.node_id, COALESCE(NULLIF(j.hostname,''), n.hostname, ''), j.action, j.state, j.trigger, j.error, j.output,
			j.reboot_needed, j.containers_updated, j.created_at, j.finished_at
		FROM jobs j LEFT JOIN nodes n ON n.mac_address = j.node_id WHERE j.id = $1`, id).
		Scan(&j.ID, &j.NodeID, &j.Hostname, &j.Action, &j.State, &j.Trigger, &errText, &output, &j.RebootNeeded, &j.ContainersUpdated, &j.CreatedAt, &j.FinishedAt)
	j.Error, j.Output = errText.String, output.String
	return j, err
}

// ListJobs returns recent jobs, newest first, optionally for one node. The
// output is left out; GetJob returns it.
func ListJobs(nodeID string, limit int) ([]Job, error) {
	if DB == nil {
		return nil, errNoDB
	}
	var rows *sql.Rows
	var err error
	if nodeID == "" {
		rows, err = DB.Query(`SELECT j.id, j.node_id, COALESCE(NULLIF(j.hostname,''), n.hostname, ''), j.action, j.state, j.trigger, COALESCE(j.error,''),
				j.reboot_needed, j.created_at, j.finished_at
			FROM jobs j LEFT JOIN nodes n ON n.mac_address = j.node_id
			ORDER BY j.created_at DESC LIMIT $1`, limit)
	} else {
		rows, err = DB.Query(`SELECT j.id, j.node_id, COALESCE(NULLIF(j.hostname,''), n.hostname, ''), j.action, j.state, j.trigger, COALESCE(j.error,''),
				j.reboot_needed, j.created_at, j.finished_at
			FROM jobs j LEFT JOIN nodes n ON n.mac_address = j.node_id
			WHERE j.node_id = $1::varchar ORDER BY j.created_at DESC LIMIT $2`, nodeID, limit)
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.NodeID, &j.Hostname, &j.Action, &j.State, &j.Trigger, &j.Error, &j.RebootNeeded, &j.CreatedAt, &j.FinishedAt); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}

// OpenJob returns the ID of a node job that has not finished, or "".
func OpenJob(nodeID string) (string, error) {
	if DB == nil {
		return "", errNoDB
	}
	var id string
	err := DB.QueryRow(`SELECT id FROM jobs WHERE node_id = $1 AND state IN ('sent','rebooting')
		ORDER BY created_at DESC LIMIT 1`, nodeID).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	return id, err
}

// ListOpenJobs returns every unfinished job (ID and action) keyed by node.
func ListOpenJobs() (map[string]Job, error) {
	if DB == nil {
		return nil, errNoDB
	}
	// DISTINCT ON keeps each node's newest open job, as OpenJob does.
	rows, err := DB.Query(`SELECT DISTINCT ON (node_id) node_id, id, action FROM jobs
		WHERE state IN ('sent','rebooting') ORDER BY node_id, created_at DESC`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := map[string]Job{}
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.NodeID, &j.ID, &j.Action); err != nil {
			return nil, err
		}
		out[j.NodeID] = j
	}
	return out, rows.Err()
}

// ExpireJobs fails jobs whose result never arrived and returns them:
// reboots after 20 minutes, container updates after 190 minutes (the agent
// may take 180), everything else after 2 hours.
func ExpireJobs() ([]Job, error) {
	if DB == nil {
		return nil, errNoDB
	}
	rows, err := DB.Query(`UPDATE jobs j SET state = 'failed', error = 'timeout: no result from the agent', finished_at = CURRENT_TIMESTAMP
		WHERE (state IN ('sent','rebooting') AND action = 'reboot' AND created_at < CURRENT_TIMESTAMP - INTERVAL '20 minutes')
		   OR (state = 'sent' AND action = 'update_containers' AND created_at < CURRENT_TIMESTAMP - INTERVAL '190 minutes')
		   OR (state = 'sent' AND action NOT IN ('reboot', 'update_containers') AND created_at < CURRENT_TIMESTAMP - INTERVAL '2 hours')
		RETURNING id, node_id, action, COALESCE((SELECT hostname FROM nodes WHERE mac_address = j.node_id), j.hostname, '')`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var out []Job
	for rows.Next() {
		var j Job
		if err := rows.Scan(&j.ID, &j.NodeID, &j.Action, &j.Hostname); err != nil {
			return nil, err
		}
		out = append(out, j)
	}
	return out, rows.Err()
}
