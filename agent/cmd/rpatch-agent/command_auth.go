package main

import (
	"crypto/ed25519"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/agent/internal/state"
)

// CommandPubKey is the base64 Ed25519 public key matching the server's
// COMMAND_SIGNING_KEY. When set, only commands signed for this node and not
// yet expired are executed.
var CommandPubKey = strings.TrimSpace(os.Getenv("COMMAND_PUB_KEY"))

// validateCommandPubKey checks that raw (when trimmed) is a valid 32-byte
// base64-encoded Ed25519 public key.
func validateCommandPubKey(raw string) ([]byte, error) {
	pub, err := base64.StdEncoding.DecodeString(strings.TrimSpace(raw))
	if err != nil || len(pub) != ed25519.PublicKeySize {
		return nil, errors.New("invalid COMMAND_PUB_KEY")
	}
	return pub, nil
}

// commandSignaturePrefix must match the server (internal/cmdsign).
const commandSignaturePrefix = "rpatch-command-v1\n"

// commandSignedFields mirrors the server's canonical command encoding. Field
// order and JSON names must stay identical on both sides. The script fields
// are always empty (the agent never ran scripts) but belong to the v1 format.
type commandSignedFields struct {
	ID                 string   `json:"id"`
	Action             string   `json:"action"`
	Packages           []string `json:"packages"`
	PrePatchScript     string   `json:"pre_patch_script"`
	PostPatchScript    string   `json:"post_patch_script"`
	HealthCheckCommand string   `json:"health_check_command"`
	NodeID             string   `json:"node_id"`
	ExpiresAt          int64    `json:"expires_at"`
}

func commandMessage(cmd CommandPayload) ([]byte, error) {
	pkgs := cmd.Packages
	if pkgs == nil {
		pkgs = []string{}
	}
	data, err := json.Marshal(commandSignedFields{
		ID:        cmd.ID,
		Action:    cmd.Action,
		Packages:  pkgs,
		NodeID:    cmd.NodeID,
		ExpiresAt: cmd.ExpiresAt,
	})
	if err != nil {
		return nil, err
	}
	return append([]byte(commandSignaturePrefix), data...), nil
}

var (
	seenCommandsMu     sync.Mutex
	seenCommands       = map[string]time.Time{}
	seenCommandsLoaded bool
	// seenCommandsFile keeps the replay cache across agent restarts: a signed
	// reboot or update_agent restarts the agent well within the command lifetime.
	seenCommandsFile = filepath.Join(getDataDir(), "seen-commands.json")
)

// loadSeenCommands reads the persisted replay cache once. Caller holds seenCommandsMu.
// Any read or decode error other than os.ErrNotExist fails closed so a
// corrupted replay cache cannot silently allow command replays.
func loadSeenCommands() error {
	if seenCommandsLoaded {
		return nil
	}
	data, err := os.ReadFile(seenCommandsFile) // #nosec G304 -- fixed agent state path.
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			seenCommandsLoaded = true
			return nil
		}
		return fmt.Errorf("read replay cache: %w", err)
	}
	var saved map[string]int64 // base64 signature -> unix expiry
	if err := json.Unmarshal(data, &saved); err != nil {
		return fmt.Errorf("decode replay cache: %w", err)
	}
	for k, exp := range saved {
		if sig, err := base64.StdEncoding.DecodeString(k); err == nil {
			seenCommands[string(sig)] = time.Unix(exp, 0)
		}
	}
	seenCommandsLoaded = true
	return nil
}

// saveSeenCommands persists the replay cache atomically with fsync. Caller holds seenCommandsMu.
func saveSeenCommands() error {
	saved := make(map[string]int64, len(seenCommands))
	for k, exp := range seenCommands {
		saved[base64.StdEncoding.EncodeToString([]byte(k))] = exp.Unix()
	}
	data, err := json.Marshal(saved)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(seenCommandsFile), 0700); err != nil {
		return err
	}
	return state.WriteFileAtomic(seenCommandsFile, data, 0600)
}

// verifyCommand enforces command signatures when COMMAND_PUB_KEY is set.
// Without a key, commands are accepted for backwards compatibility (a warning
// is logged at startup); controllerEndpoint only allows that over verified
// TLS.
func verifyCommand(cmd CommandPayload, nodeID string, now time.Time) error {
	if strings.TrimSpace(CommandPubKey) == "" {
		return nil
	}
	pub, err := validateCommandPubKey(CommandPubKey)
	if err != nil {
		return err
	}
	if cmd.Signature == "" {
		return errors.New("command is not signed")
	}
	sig, err := base64.StdEncoding.Strict().DecodeString(cmd.Signature)
	if err != nil || len(sig) != ed25519.SignatureSize {
		return errors.New("malformed command signature")
	}
	msg, err := commandMessage(cmd)
	if err != nil {
		return err
	}
	if !ed25519.Verify(pub, msg, sig) {
		return errors.New("command signature verification failed")
	}
	if cmd.NodeID != nodeID {
		return fmt.Errorf("command addressed to node %q", cmd.NodeID)
	}
	expires := time.Unix(cmd.ExpiresAt, 0)
	if !now.Before(expires) {
		return errors.New("command expired")
	}

	// Reject replays of the same signed command within its lifetime. The
	// cache is keyed by the verified signature bytes, not their text, so an
	// alternative encoding of a seen signature is still a replay.
	replayKey := string(sig)
	seenCommandsMu.Lock()
	defer seenCommandsMu.Unlock()
	if err := loadSeenCommands(); err != nil {
		return err
	}
	for k, exp := range seenCommands {
		if !now.Before(exp) {
			delete(seenCommands, k)
		}
	}
	if _, seen := seenCommands[replayKey]; seen {
		return errors.New("command replayed")
	}
	seenCommands[replayKey] = expires
	if err := saveSeenCommands(); err != nil {
		// Fail closed: a command that is not recorded could be replayed after a restart.
		delete(seenCommands, replayKey)
		return fmt.Errorf("persist replay cache: %w", err)
	}
	return nil
}
