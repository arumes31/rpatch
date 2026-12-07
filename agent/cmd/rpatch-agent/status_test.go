package main

import (
	"bytes"
	"encoding/base64"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/arumes31/rpatch/agent/internal/state"
)

func TestPrintStatus(t *testing.T) {
	oldLoad, oldTokens := loadStatusFunc, loadTokensFunc
	t.Cleanup(func() { loadStatusFunc, loadTokensFunc = oldLoad, oldTokens })
	now := time.Unix(1_800_000_000, 0)
	exp := base64.RawURLEncoding.EncodeToString([]byte(`{"exp":1800086400}`))
	loadTokensFunc = func() (*TokenPair, error) { return &TokenPair{RefreshToken: "h." + exp + ".s"}, nil }
	loadStatusFunc = func() (*state.Status, error) {
		return &state.Status{ServerURL: "https://patch.example", NodeID: "node-1", Version: "v-running", LastConnected: now.Unix() - 20}, nil
	}
	var out bytes.Buffer
	if code := printStatus(&out, now); code != 0 || !strings.Contains(out.String(), "Status:           connected") ||
		!strings.Contains(out.String(), "Version:          v-running\nCLI version:      "+Version) ||
		!strings.Contains(out.String(), "node-1") || !strings.Contains(out.String(), "Enrolled:         yes") || !strings.Contains(out.String(), time.Unix(1800086400, 0).Format(time.RFC3339)) {
		t.Fatalf("connected: %d\n%s", code, out.String())
	}
	// Older than two heartbeat intervals: not connected.
	loadStatusFunc = func() (*state.Status, error) { return &state.Status{LastConnected: now.Unix() - 61}, nil }
	out.Reset()
	if code := printStatus(&out, now); code != 1 || !strings.Contains(out.String(), "not connected") {
		t.Fatalf("stale: %d\n%s", code, out.String())
	}
	loadStatusFunc = func() (*state.Status, error) { return &state.Status{LastConnected: now.Unix() + 3600}, nil }
	out.Reset()
	if code := printStatus(&out, now); code != 1 {
		t.Fatalf("future heartbeat: %d\n%s", code, out.String())
	}
	// A refresh token without a readable expiry proves no enrollment.
	loadTokensFunc = func() (*TokenPair, error) { return &TokenPair{RefreshToken: "garbage"}, nil }
	out.Reset()
	if printStatus(&out, now); !strings.Contains(out.String(), "Enrolled:         unknown") {
		t.Fatalf("bad token:\n%s", out.String())
	}
	// No status file, tokens unreadable (not root).
	loadStatusFunc = func() (*state.Status, error) { return nil, os.ErrNotExist }
	loadTokensFunc = func() (*TokenPair, error) { return nil, errors.New("permission denied") }
	out.Reset()
	if code := printStatus(&out, now); code != 1 || !strings.Contains(out.String(), "unknown (permission denied)") || !strings.Contains(out.String(), "never") {
		t.Fatalf("missing: %d\n%s", code, out.String())
	}
}
