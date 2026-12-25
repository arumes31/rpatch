package main

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gorilla/websocket"

	"github.com/arumes31/rpatch/agent/internal/state"
	"github.com/arumes31/rpatch/agent/internal/updater"
)

type mockPM struct{}

func (m *mockPM) CheckUpdates(ctx context.Context) (updater.UpdateResult, error) {
	return updater.UpdateResult{Success: true}, nil
}
func (m *mockPM) ApplyUpdates(ctx context.Context) (updater.UpdateResult, error) {
	return updater.UpdateResult{Success: true}, nil
}
func (m *mockPM) RebootRequired() bool                     { return false }
func (m *mockPM) PreFlightCheck(ctx context.Context) error { return nil }

func useTempResults(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	old := resultsDirFunc
	t.Cleanup(func() { resultsDirFunc = old })
	resultsDirFunc = func() string { return dir }
	oldStatus := saveStatusFunc
	t.Cleanup(func() { saveStatusFunc = oldStatus })
	saveStatusFunc = func(state.Status) error { return nil }
	return dir
}

func readResults(t *testing.T) map[string]ResultPayload {
	t.Helper()
	out := map[string]ResultPayload{}
	for _, data := range pendingResults() {
		var r ResultPayload
		if err := json.Unmarshal(data, &r); err != nil {
			t.Fatal(err)
		}
		out[r.JobID] = r
	}
	return out
}

func TestRunAgentWithoutTokensWaitsForEnrollment(t *testing.T) {
	oldIdentity, oldState, oldTokens := getIdentityFunc, loadStateFunc, loadTokensFunc
	t.Cleanup(func() { getIdentityFunc, loadStateFunc, loadTokensFunc = oldIdentity, oldState, oldTokens })
	getIdentityFunc = func() (string, error) { return "fixture-node", nil }
	loadStateFunc = func() (*state.State, error) { return nil, nil }
	loadTokensFunc = func() (*TokenPair, error) { return nil, os.ErrNotExist }

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Errorf("unenrolled agent contacted the server: %s", r.URL.Path)
	}))
	defer server.Close()
	allowLoopbackHTTP(t)
	t.Setenv("SERVER_URL", server.URL)

	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	RunAgent(ctx)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) {
		t.Fatalf("agent did not exit after cancellation: %v", ctx.Err())
	}
}

// TestSessionRoundTrip runs heartbeat -> signed command -> result over a real
// WebSocket, the path every patch job takes.
func TestSessionRoundTrip(t *testing.T) {
	useTempResults(t)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	oldKey, oldSeen := CommandPubKey, seenCommandsFile
	t.Cleanup(func() { CommandPubKey, seenCommandsFile = oldKey, oldSeen })
	CommandPubKey = base64.StdEncoding.EncodeToString(pub)
	seenCommandsFile = filepath.Join(t.TempDir(), "seen-commands.json")

	got := make(chan WSMessage, 4)
	acks := make(chan string, 1)
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer func() { _ = conn.Close() }()
		go func() {
			for id := range acks {
				payload, _ := json.Marshal(map[string]string{"job_id": id})
				_ = conn.WriteJSON(WSMessage{Type: MsgTypeAck, Payload: payload})
			}
		}()
		for {
			var m WSMessage
			if err := conn.ReadJSON(&m); err != nil {
				return
			}
			got <- m
			if m.Type == MsgTypeHeartbeat {
				cmd := signTestCommand(t, priv, CommandPayload{ID: "job-1", Action: "check_updates", NodeID: "node-1", ExpiresAt: time.Now().Add(time.Minute).Unix()})
				payload, _ := json.Marshal(cmd)
				_ = conn.WriteJSON(WSMessage{Type: MsgTypeCommand, Payload: payload})
			}
		}
	}))
	defer server.Close()

	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	sessionDone := make(chan struct{})
	go func() { _ = runSession(ctx, conn, "node-1", &mockPM{}); close(sessionDone) }()
	// Runs before the results-dir cleanup: stop the session first.
	t.Cleanup(func() { cancel(); _ = conn.Close(); <-sessionDone })

	deadline := time.After(5 * time.Second)
	var sawHeartbeat bool
	for {
		select {
		case m := <-got:
			switch m.Type {
			case MsgTypeHeartbeat:
				sawHeartbeat = true
			case MsgTypeResult:
				var r ResultPayload
				_ = json.Unmarshal(m.Payload, &r)
				if !sawHeartbeat || r.JobID != "job-1" || !r.Success {
					t.Fatalf("unexpected result %+v (heartbeat first: %v)", r, sawHeartbeat)
				}
				if !resultQueued(r.JobID) {
					t.Fatal("result dropped before the controller acknowledged it")
				}
				acks <- r.JobID
				deadline := time.Now().Add(2 * time.Second)
				for resultQueued(r.JobID) {
					if time.Now().After(deadline) {
						t.Fatal("acknowledged result was not removed from the queue")
					}
					time.Sleep(20 * time.Millisecond)
				}
				return
			}
		case <-deadline:
			t.Fatal("no result received")
		}
	}
}

// TestSessionDetectsSilentController: a controller that stops answering
// (rebooted host, connection never closed) must end the session.
func TestSessionDetectsSilentController(t *testing.T) {
	useTempResults(t)
	old := readTimeout
	t.Cleanup(func() { readTimeout = old })
	readTimeout = 300 * time.Millisecond
	release := make(chan struct{})
	upgrader := websocket.Upgrader{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := upgrader.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		<-release // never reads, so never answers pings or sends anything
		_ = conn.Close()
	}))
	defer server.Close()
	defer close(release)
	conn, _, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	done := make(chan error, 1)
	go func() { done <- runSession(context.Background(), conn, "node-1", &mockPM{}) }()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("session ended without an error")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("silent controller not detected")
	}
}

func TestExecuteCommand(t *testing.T) {
	// An earlier test's job may still run its deferred cleanup after its
	// result was queued; wait for it, or these jobs are rejected as busy.
	jobMu.Lock()
	jobMu.Unlock() //nolint:staticcheck // SA2001: waiting for the lock is the point
	// The commands wait rebootDelay for the server's ack; the bubble's fake clock skips that.
	synctest.Test(t, testExecuteCommand)
}

func testExecuteCommand(t *testing.T) {
	useTempResults(t)
	oldAptConfig := aptConfigFunc
	t.Cleanup(func() { aptConfigFunc = oldAptConfig })
	aptConfigFunc = func() ([]byte, error) { return nil, errors.New("no apt") }
	pm := &mockPM{}
	oldSave, oldClear, oldDestruct, oldReboot := saveStateFunc, clearStateFunc, selfDestructFunc, rebootFunc
	t.Cleanup(func() {
		saveStateFunc, clearStateFunc, selfDestructFunc, rebootFunc = oldSave, oldClear, oldDestruct, oldReboot
	})
	var saved *state.State
	cleared, destructed := false, false
	saveStateFunc = func(value state.State) error { saved = &value; return nil }
	clearStateFunc = func() error { cleared = true; return nil }
	selfDestructFunc = func() error { destructed = true; return nil }
	oldCan := canSelfDestructFunc
	t.Cleanup(func() { canSelfDestructFunc = oldCan })
	canSelfDestructFunc = func() error { return nil }
	rebooted := make(chan struct{}, 1)
	rebootFunc = func() error { rebooted <- struct{}{}; return nil }
	oldRestart := restartFunc
	t.Cleanup(func() { restartFunc = oldRestart })
	restarted := false
	restartFunc = func() error { restarted = true; return nil }
	oldEnabled := agentEnabledFunc
	t.Cleanup(func() { agentEnabledFunc = oldEnabled })
	agentEnabledFunc = func(context.Context) error { return nil }

	oldUpdate := performSecureAgentUpdateFunc
	t.Cleanup(func() { performSecureAgentUpdateFunc = oldUpdate })
	performSecureAgentUpdateFunc = func(ctx context.Context) updater.UpdateResult { return updater.UpdateResult{Success: true} }

	for _, c := range []CommandPayload{
		{Action: "check_updates", ID: "job1"},
		{Action: "apply_updates", ID: "job2"},
		{Action: "update_agent", ID: "job4"},
		{Action: "self_destruct", ID: "job5"},
		{Action: "unknown", ID: "job6"},
		{Action: "check_updates", ID: "../escape"},
	} {
		executeCommand(context.Background(), pm, c)
	}
	if saved == nil || saved.JobID != "job2" || saved.Status != "running" || !cleared {
		t.Fatalf("apply_updates state handling: saved=%+v cleared=%v", saved, cleared)
	}
	if !restarted {
		t.Fatal("a successful update_agent did not restart the agent")
	}
	if !destructed {
		t.Fatal("self-destruct command did not reach the host operation boundary")
	}
	results := readResults(t)
	for _, id := range []string{"job1", "job2", "job4", "job5"} {
		if !results[id].Success {
			t.Errorf("%s: want success, got %+v", id, results[id])
		}
	}
	if results["job2"].Pending != 0 || results["job1"].Pending != -1 {
		t.Errorf("pending counts: %+v %+v", results["job1"], results["job2"])
	}
	if r := results["job6"]; r.Success || r.Error == "" {
		t.Errorf("unknown action must fail: %+v", r)
	}
	if len(results) != 5 {
		t.Errorf("invalid job ID must not be stored, got %d results", len(results))
	}

	executeCommand(context.Background(), pm, CommandPayload{Action: "reboot", ID: "job7"})
	if r := readResults(t)["job7"]; !r.Success {
		t.Fatalf("reboot result: %+v", r)
	}
	select {
	case <-rebooted:
	case <-time.After(rebootDelay + 2*time.Second):
		t.Fatal("reboot was not triggered")
	}
}

func TestBusyAgentRejectsSecondJob(t *testing.T) {
	useTempResults(t)
	jobMu.Lock()
	executeCommand(context.Background(), &mockPM{}, CommandPayload{Action: "check_updates", ID: "busy-1"})
	jobMu.Unlock()
	if r := readResults(t)["busy-1"]; r.Success || !strings.Contains(r.Error, "busy") {
		t.Fatalf("want busy failure, got %+v", r)
	}
}

func TestInterruptedJobIsReported(t *testing.T) {
	useTempResults(t)
	oldClear := clearStateFunc
	t.Cleanup(func() { clearStateFunc = oldClear })
	clearStateFunc = func() error { return nil }
	reportInterruptedJob(&state.State{JobID: "job-int", Action: "apply_updates", Status: "running"})
	if r := readResults(t)["job-int"]; r.Success || !strings.Contains(r.Error, "interrupted") {
		t.Fatalf("got %+v", r)
	}
}
