package models

import (
	"encoding/json"
	"errors"
)

var ErrAgentOffline = errors.New("agent is offline")

type HeartbeatPayload struct {
	MacAddress   string `json:"mac_address"`
	Hostname     string `json:"hostname"`
	OS           string `json:"os"`
	OSVersion    string `json:"os_version"`
	Kernel       string `json:"kernel"`
	BootID       string `json:"boot_id"`
	AgentVersion string `json:"agent_version"`
	RebootNeeded bool   `json:"reboot_needed"`
	// Metrics is the agent's host report (disks, memory, load), stored as is.
	Metrics json.RawMessage `json:"metrics,omitempty"`
	// Time is the agent's clock (Unix seconds) when it sent the heartbeat;
	// absent from older agents.
	Time int64 `json:"time,omitempty"`
}

type CommandPayload struct {
	ID       string   `json:"id"`
	Action   string   `json:"action"` // see patching.Actions
	Packages []string `json:"packages,omitempty"`
	// NodeID, ExpiresAt and Signature are set when COMMAND_SIGNING_KEY is
	// configured (see package cmdsign).
	NodeID    string `json:"node_id,omitempty"`
	ExpiresAt int64  `json:"expires_at,omitempty"`
	Signature string `json:"signature,omitempty"`
}
