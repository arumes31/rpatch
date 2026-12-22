package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"github.com/arumes31/rpatch/agent/internal/state"
)

// heartbeatInterval is how often a connected agent sends a heartbeat.
const heartbeatInterval = 30 * time.Second

var (
	saveStatusFunc = state.SaveStatus
	loadStatusFunc = state.LoadStatus
)

// recordConnected notes a sent heartbeat for `rpatch-agent --status`.
func recordConnected(nodeID string) {
	if err := saveStatusFunc(state.Status{ServerURL: os.Getenv("SERVER_URL"), NodeID: nodeID, Version: Version, LastConnected: time.Now().Unix()}); err != nil {
		log.Printf("Failed to save the status for --status: %v", err)
	}
}

// tokenExpiry reads the exp claim of a JWT without verifying it (display only).
func tokenExpiry(token string) (time.Time, bool) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return time.Time{}, false
	}
	payload, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		return time.Time{}, false
	}
	var claims struct {
		Exp int64 `json:"exp"`
	}
	if json.Unmarshal(payload, &claims) != nil || claims.Exp == 0 {
		return time.Time{}, false
	}
	return time.Unix(claims.Exp, 0), true
}

// printStatus writes what the agent's files say and returns the exit code:
// 0 when the running agent sent a heartbeat within two intervals, else 1.
// It neither starts the agent nor contacts the server.
func printStatus(w io.Writer, now time.Time) int {
	st, serr := loadStatusFunc()
	server, node, last := os.Getenv("SERVER_URL"), "unknown", "never"
	connected, version := false, Version
	if serr == nil {
		if st.Version != "" {
			version = st.Version // the running agent's, which may differ from this binary
		}
		if st.ServerURL != "" {
			server = st.ServerURL
		}
		if st.NodeID != "" {
			node = st.NodeID
		}
		if st.LastConnected > 0 {
			at := time.Unix(st.LastConnected, 0)
			last = at.Format(time.RFC3339) + " (" + now.Sub(at).Round(time.Second).String() + " ago)"
			// A heartbeat "from the future" (the clock went back) proves nothing.
			age := now.Sub(at)
			connected = age >= 0 && age <= 2*heartbeatInterval
		}
	} else if !errors.Is(serr, os.ErrNotExist) {
		last = "unknown (" + serr.Error() + ")"
	}
	enrolled, expiry := "no", "-"
	switch tokens, err := loadTokensFunc(); {
	case err == nil && tokens != nil:
		exp, ok := tokenExpiry(tokens.RefreshToken)
		switch {
		case !ok:
			enrolled, expiry = "unknown (unreadable credentials)", "unknown"
		case !now.Before(exp):
			enrolled, expiry = "no (credentials expired)", exp.Format(time.RFC3339)
		default:
			enrolled, expiry = "yes", exp.Format(time.RFC3339)
		}
	case err != nil && !errors.Is(err, os.ErrNotExist):
		enrolled, expiry = "unknown ("+err.Error()+")", "unknown"
	}
	if server == "" {
		server = "unknown"
	}
	state := "not connected"
	if connected {
		state = "connected"
	}
	if version != Version {
		version += "\nCLI version:      " + Version
	}
	_, _ = fmt.Fprintf(w, "Version:          %s\nServer:           %s\nNode ID:          %s\nEnrolled:         %s\nToken expires:    %s\nLast connection:  %s\nStatus:           %s\n",
		version, server, node, enrolled, expiry, last, state)
	if connected {
		return 0
	}
	return 1
}
