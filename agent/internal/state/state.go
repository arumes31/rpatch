package state

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// stateFile is set by platform-specific init() in state_unix.go / state_windows.go
var stateFile string

// State represents the persistent state of a patch job.
type State struct {
	JobID  string `json:"job_id"`
	Action string `json:"action"`
	Status string `json:"status"` // "running", "completed", "failed"
}

// WriteFileAtomic writes data to path via a temp file in the same directory
// with fsync before rename, so a crash or power cut cannot truncate path.
func WriteFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	name := tmp.Name()
	defer func() { _ = os.Remove(name) }()
	if err := os.Chmod(name, perm); err != nil { // #nosec G302 -- callers pass the file mode explicitly.
		_ = tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(name, path)
}

// SaveState persists the current job state to disk atomically.
func SaveState(state State) error {
	dir := filepath.Dir(stateFile)
	if err := os.MkdirAll(dir, 0750); err != nil {
		return err
	}

	data, err := json.Marshal(state)
	if err != nil {
		return err
	}

	return WriteFileAtomic(stateFile, data, 0600)
}

// LoadState reads the last known job state from disk.
func LoadState() (*State, error) {
	// #nosec G304 -- Fixed local state path initialized at startup, not network input.
	data, err := os.ReadFile(stateFile)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}

	var state State
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}

	return &state, nil
}

// ClearState removes the state file after a job is successfully completed and reported.
func ClearState() error {
	err := os.Remove(stateFile)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	return nil
}

// Status is what the running agent last knew about its connection; it is
// readable by everyone, so `rpatch-agent --status` works without root.
type Status struct {
	ServerURL string `json:"server_url"`
	NodeID    string `json:"node_id"`
	Version   string `json:"version"`
	// LastConnected is the Unix time of the last heartbeat sent.
	LastConnected int64 `json:"last_connected"`
}

func statusFile() string { return filepath.Join(filepath.Dir(stateFile), "status.json") }

// SaveStatus replaces the status file atomically.
func SaveStatus(s Status) error {
	dir := filepath.Dir(stateFile)
	if info, err := os.Stat(dir); err != nil {
		if err := os.MkdirAll(dir, 0o755); err != nil { // #nosec G301 -- the status holds no secrets and is meant to be read without root.
			return err
		}
	} else if info.Mode().Perm() != 0o755 {
		// The job state may have created the directory 0750; its files stay 0600.
		_ = os.Chmod(dir, 0o755) // #nosec G302 -- see above.
	}
	data, err := json.Marshal(s)
	if err != nil {
		return err
	}
	// shortcut: on Windows the file inherits the token directory's admin-only ACL (Chmod does not change it), so --status needs an administrator shell; add an explicit read ACE if users need it.
	return WriteFileAtomic(statusFile(), data, 0o644) // #nosec G302 -- no secrets, see above.
}

// LoadStatus reads the status file.
func LoadStatus() (*Status, error) {
	data, err := os.ReadFile(statusFile())
	if err != nil {
		return nil, err
	}
	var s Status
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}
