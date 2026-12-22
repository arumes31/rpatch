package websocket

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/DATA-DOG/go-sqlmock"
	"github.com/arumes31/rpatch/server/internal/api"
	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/golang-jwt/jwt/v5"
	"github.com/gorilla/websocket"
)

// enrolled replaces the enrollment table for the tests.
var enrolled sync.Map

func init() {
	auth.SetTestSecrets()
	isEnrolled = func(mac string, _ time.Time) (bool, error) {
		_, ok := enrolled.Load(mac)
		return ok, nil
	}
	for _, mac := range []string{"test-mac", "node", "attacker-node", "bound-node"} {
		enroll(mac)
	}
}

// enroll claims mac, as a successful agent login would.
func enroll(mac string) { enrolled.Store(mac, true) }

func TestHandleWebSocket(t *testing.T) {
	s := httptest.NewServer(http.HandlerFunc(HandleWebSocket))
	defer s.Close()

	u := "ws" + strings.TrimPrefix(s.URL, "http")

	token, _ := auth.GenerateAgentJWT("test-mac")
	header := http.Header{}
	header.Add("Authorization", "Bearer "+token)

	t.Run("Heartbeat", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial(u, header)
		if err != nil {
			t.Fatalf("Failed to connect to websocket: %v", err)
		}
		defer func() { _ = ws.Close() }()

		heartbeat := struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}{
			Type:    "heartbeat",
			Payload: json.RawMessage(`{"mac_address":"test-mac", "hostname":"test-node", "os":"Linux"}`),
		}
		_ = ws.WriteJSON(heartbeat)

		time.Sleep(50 * time.Millisecond)
	})

	t.Run("Metrics and progress", func(t *testing.T) {
		ws, _, err := websocket.DefaultDialer.Dial(u, header)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ws.Close() }()
		send := func(typ, payload string) {
			_ = ws.WriteJSON(struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}{typ, json.RawMessage(payload)})
		}
		send("progress", `{"job_id":"early","output":"ignored before the heartbeat"}`)
		send("heartbeat", `{"mac_address":"test-mac","hostname":"test-node","metrics":{"load1":0.5}}`)
		send("progress", `{"job_id":"j1","output":"Unpacking..."}`)
		send("progress", `"not an object"`)
		time.Sleep(50 * time.Millisecond)
	})

	t.Run("Invalid JSON", func(t *testing.T) {
		ws, _, _ := websocket.DefaultDialer.Dial(u, header)
		if ws != nil {
			defer func() { _ = ws.Close() }()
			_ = ws.WriteMessage(websocket.TextMessage, []byte("invalid json"))
			time.Sleep(50 * time.Millisecond)
		}
	})

	t.Run("Disconnect", func(t *testing.T) {
		ws, _, _ := websocket.DefaultDialer.Dial(u, header)
		if ws != nil {
			heartbeat := struct {
				Type    string          `json:"type"`
				Payload json.RawMessage `json:"payload"`
			}{
				Type:    "heartbeat",
				Payload: json.RawMessage(`{"mac_address":"test-mac", "hostname":"temp"}`),
			}
			_ = ws.WriteJSON(heartbeat)
			time.Sleep(50 * time.Millisecond)
			if err := ws.Close(); err != nil {
				t.Fatal(err)
			}
			time.Sleep(50 * time.Millisecond)
		}
	})
}

func FuzzMessage(f *testing.F) {
	seeds := [][]byte{
		[]byte(`{"type":"heartbeat","payload":{"mac_address":"00:11:22:33:44:55","hostname":"test-node","os":"Linux"}}`),
		[]byte(`{"type":"result","payload":{"job_id":"123","success":true}}`),
	}
	for _, seed := range seeds {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, data []byte) {
		var wsMsg struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(data, &wsMsg); err != nil {
			return
		}

		if wsMsg.Type == "heartbeat" {
			var p models.HeartbeatPayload
			_ = json.Unmarshal(wsMsg.Payload, &p)
		}
	})
}

func TestOriginPolicy(t *testing.T) {
	t.Setenv("TRUSTED_PROXY", "192.0.2.1")
	for _, tc := range []struct {
		name, origin, proto, remote string
		tls, want                   bool
	}{
		{name: "agent without origin", want: true},
		{name: "same host", origin: "http://controller.example", want: true},
		{name: "foreign host", origin: "http://attacker.example", want: false},
		{name: "direct TLS", origin: "https://controller.example", tls: true, want: true},
		{name: "TLS scheme mismatch", origin: "http://controller.example", tls: true, want: false},
		{name: "forwarded TLS from trusted proxy", origin: "https://controller.example", proto: "HTTPS", remote: "192.0.2.1:1234", want: true},
		{name: "forwarded TLS from untrusted client", origin: "https://controller.example", proto: "HTTPS", remote: "192.0.2.2:1234", want: false},
		{name: "unsupported forwarded scheme", origin: "https://controller.example", proto: "ftp", remote: "192.0.2.1:1234", want: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://controller.example/ws", nil)
			if tc.remote != "" {
				req.RemoteAddr = tc.remote
			}
			req.Header.Set("Origin", tc.origin)
			req.Header.Set("X-Forwarded-Proto", tc.proto)
			if tc.tls {
				req.TLS = &tls.ConnectionState{}
			}
			if got := upgrader.CheckOrigin(req); got != tc.want {
				t.Errorf("accepted=%v want=%v", got, tc.want)
			}
		})
	}
}

func TestHandleWebSocketAuthentication(t *testing.T) {
	unsigned, err := jwt.NewWithClaims(jwt.SigningMethodNone, jwt.MapClaims{"sub": "node"}).SignedString(jwt.UnsafeAllowNoneSignatureType)
	if err != nil {
		t.Fatal(err)
	}
	valid, err := auth.GenerateAgentJWT("node")
	if err != nil {
		t.Fatal(err)
	}
	pair, err := auth.GenerateTokenPair("node")
	if err != nil {
		t.Fatal(err)
	}
	legacy, err := jwt.NewWithClaims(jwt.SigningMethodHS256, jwt.MapClaims{"sub": "node", "exp": time.Now().Add(time.Hour).Unix()}).SignedString([]byte("test-jwt-secret-that-is-long-enough"))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name, header string
		status       int
		message      string
	}{
		{"missing header", "", http.StatusUnauthorized, "Invalid Header"},
		{"wrong scheme", "Basic token", http.StatusUnauthorized, "Invalid Header"},
		{"malformed token", "Bearer invalid", http.StatusUnauthorized, "Invalid Token"},
		{"unsigned claims", "Bearer " + unsigned, http.StatusUnauthorized, "Invalid Token"},
		{"refresh token", "Bearer " + pair.RefreshToken, http.StatusUnauthorized, "Invalid Token"},
		{"untyped token", "Bearer " + legacy, http.StatusUnauthorized, "Invalid Token"},
		{"missing websocket handshake", "Bearer " + valid, http.StatusBadRequest, "Bad Request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, "http://controller.example/ws", nil)
			req.Header.Set("Authorization", tc.header)
			rr := httptest.NewRecorder()
			HandleWebSocket(rr, req)
			if rr.Code != tc.status || !strings.Contains(strings.ToLower(rr.Body.String()), strings.ToLower(tc.message)) {
				t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
			}
		})
	}
}

func TestHandleWebSocketIgnoresMalformedHeartbeat(t *testing.T) {
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defer close(done); HandleWebSocket(w, r) }))
	defer server.Close()
	token, err := auth.GenerateAgentJWT("node")
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":"wrong shape"}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, "done"), time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
		if fleet.Registry.IsOnline("node") {
			t.Fatal("malformed heartbeat registered the node")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not process malformed message and close")
	}
}

func TestHandleWebSocketRejectsForeignNodeID(t *testing.T) {
	fleet.Registry.Reset()
	t.Cleanup(fleet.Registry.Reset)
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { defer close(done); HandleWebSocket(w, r) }))
	defer server.Close()
	token, err := auth.GenerateAgentJWT("attacker-node")
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":{"mac_address":"victim-node","hostname":"victim"}}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not close the impersonating connection")
	}
	if fleet.Registry.IsOnline("victim-node") {
		t.Fatal("impersonated node was registered")
	}
}

func TestHandleWebSocketBindsNodeToTokenSubject(t *testing.T) {
	fleet.Registry.Reset()
	t.Cleanup(fleet.Registry.Reset)
	server := httptest.NewServer(http.HandlerFunc(HandleWebSocket))
	defer server.Close()
	token, err := auth.GenerateAgentJWT("bound-node")
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	// Two heartbeats on the same connection must keep it registered.
	for i := 0; i < 2; i++ {
		if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":{"hostname":"bound"}}`)); err != nil {
			t.Fatal(err)
		}
	}
	time.Sleep(100 * time.Millisecond)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if fleet.Registry.IsOnline("bound-node") {
			if err := fleet.Registry.SendCommand("bound-node", models.CommandPayload{ID: "job", Action: "check_updates"}); err != nil {
				t.Fatalf("connection was not kept registered: %v", err)
			}
			return
		}
		time.Sleep(20 * time.Millisecond)
	}
	t.Fatal("node not registered under token subject")
}

func TestHandleWebSocketRejectsUnenrolledNode(t *testing.T) {
	token, err := auth.GenerateAgentJWT("never-enrolled")
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodGet, "http://controller.example/ws", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rr := httptest.NewRecorder()
	HandleWebSocket(rr, req)
	if rr.Code != http.StatusUnauthorized {
		t.Fatalf("unenrolled node: status=%d body=%s", rr.Code, rr.Body.String())
	}
}

// TestRevocationClosesLiveSessionAndRefusesReconnect checks that revoking an
// enrollment drops the node's live WebSocket and that its still-unexpired
// access token cannot open a new one.
func TestRevocationClosesLiveSessionAndRefusesReconnect(t *testing.T) {
	fleet.Registry.Reset()
	t.Cleanup(fleet.Registry.Reset)
	const mac = "revoked-node"
	enroll(mac)
	// The mock is in place before the handler starts and is restored only
	// after it exits, so its heartbeat never races with the swap of db.DB.
	conn2, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := db.DB
	db.DB = conn2
	t.Cleanup(func() { db.DB = previous }) // on early failure; normally restored below
	// The heartbeat may still run during the revocation.
	mock.MatchExpectationsInOrder(false)
	mock.ExpectExec("INSERT INTO nodes").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectBegin()
	mock.ExpectExec("SELECT pg_advisory_xact_lock").WillReturnResult(sqlmock.NewResult(0, 0))
	mock.ExpectExec("DELETE FROM refresh_tokens").WithArgs(mac).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("DELETE FROM node_enrollments").WithArgs(mac).WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()
	handlerDone := make(chan struct{}, 2) // the refused reconnect runs the handler again
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() { handlerDone <- struct{}{} }()
		HandleWebSocket(w, r)
	}))
	defer server.Close()
	u := "ws" + strings.TrimPrefix(server.URL, "http")
	token, err := auth.GenerateAgentJWT(mac)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial(u, header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":{"hostname":"revoked"}}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for fleet.Registry.SendCommand(mac, models.CommandPayload{ID: "probe", Action: "check_updates"}) != nil {
		if time.Now().After(deadline) {
			t.Fatal("node never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	// Drain the probe command.
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	if _, _, err := conn.ReadMessage(); err != nil {
		t.Fatalf("read probe command: %v", err)
	}

	rr := httptest.NewRecorder()
	api.HandleRevokeEnrollment(rr, httptest.NewRequest(http.MethodPost, "/", strings.NewReader(`{"mac":"`+mac+`"}`)))
	if rr.Code != http.StatusNoContent {
		t.Fatalf("revoke: status=%d body=%s", rr.Code, rr.Body.String())
	}
	enrolled.Delete(mac) // what the deleted enrollment row means for isEnrolled

	if _, _, err := conn.ReadMessage(); err == nil {
		t.Fatal("live connection survived revocation")
	}
	select {
	case <-handlerDone:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not exit after revocation")
	}
	db.DB = previous
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatal(err)
	}
	_ = conn2.Close()
	if err := fleet.Registry.SendCommand(mac, models.CommandPayload{ID: "after", Action: "check_updates"}); !errors.Is(err, models.ErrAgentOffline) {
		t.Fatalf("revoked node still receives commands: %v", err)
	}
	again, resp2, err := websocket.DefaultDialer.Dial(u, header)
	if resp2 != nil {
		defer func() { _ = resp2.Body.Close() }()
	}
	if err == nil {
		_ = again.Close()
		t.Fatal("revoked node reconnected with its unexpired access token")
	}
	if resp2 == nil || resp2.StatusCode != http.StatusUnauthorized {
		t.Fatalf("reconnect: want 401, got %v", resp2)
	}
}

func TestTailUTF8(t *testing.T) {
	if got := tailUTF8("short", 10); got != "short" {
		t.Fatalf("short: %q", got)
	}
	s := strings.Repeat("é", 10) // 20 bytes
	got := tailUTF8(s, 7)        // would start inside a character
	if !utf8.ValidString(got) || got != "ééé" {
		t.Fatalf("tail: %q", got)
	}
}

func TestHandleWebSocketResultAndAck(t *testing.T) {
	fleet.Registry.Reset()
	t.Cleanup(fleet.Registry.Reset)
	const mac = "result-node"
	enroll(mac)
	t.Cleanup(func() { enrolled.Delete(mac) })

	conn2, mock, err := sqlmock.New()
	if err != nil {
		t.Fatal(err)
	}
	previous := db.DB
	db.DB = conn2
	t.Cleanup(func() { db.DB = previous; _ = conn2.Close() })
	mock.MatchExpectationsInOrder(false)
	mock.ExpectExec("INSERT INTO nodes").WillReturnResult(sqlmock.NewResult(0, 1))
	// j-miss hits a DB error in GetJob (HandleResult false) -> server must NOT ack.
	mock.ExpectQuery("SELECT j.id, j.node_id").WithArgs("j-miss").WillReturnError(errors.New("transient db error"))
	// j-ok succeeds recording result -> server sends ack.
	jobCols := []string{"id", "node_id", "hostname", "action", "state", "trigger", "error", "output", "reboot_needed", "containers_updated", "created_at", "finished_at"}
	mock.ExpectQuery("SELECT j.id, j.node_id").WithArgs("j-ok").WillReturnRows(
		sqlmock.NewRows(jobCols).AddRow("j-ok", mac, "result-host", "check_updates", "sent", "manual", "", "", false, 0, time.Now(), nil),
	)
	mock.ExpectBegin()
	mock.ExpectExec("UPDATE jobs").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectExec("UPDATE nodes").WillReturnResult(sqlmock.NewResult(0, 1))
	mock.ExpectCommit()

	server := httptest.NewServer(http.HandlerFunc(HandleWebSocket))
	defer server.Close()
	token, err := auth.GenerateAgentJWT(mac)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()

	// Pre-registration result must be ignored (no ack, no DB query).
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"result","payload":{"job_id":"j-early","success":true}}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":{"hostname":"result-host"}}`)); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(3 * time.Second)
	for !fleet.Registry.IsOnline(mac) {
		if time.Now().After(deadline) {
			t.Fatal("node never registered")
		}
		time.Sleep(20 * time.Millisecond)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"result","payload":{"job_id":"j-miss","success":true}}`)); err != nil {
		t.Fatal(err)
	}
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"result","payload":{"job_id":"j-ok","success":true}}`)); err != nil {
		t.Fatal(err)
	}
	_ = conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, raw, err := conn.ReadMessage()
	if err != nil {
		t.Fatalf("read ack: %v", err)
	}
	if !strings.Contains(string(raw), `"type":"ack"`) || !strings.Contains(string(raw), `"j-ok"`) {
		t.Fatalf("unexpected ack message: %s", raw)
	}
	if err := mock.ExpectationsWereMet(); err != nil {
		t.Fatalf("unmet sql expectations: %v", err)
	}
}

func TestHandleWebSocketPostRegisterRevocation(t *testing.T) {
	fleet.Registry.Reset()
	t.Cleanup(fleet.Registry.Reset)
	const mac = "race-revoke-node"
	orig := isEnrolled
	t.Cleanup(func() { isEnrolled = orig })
	var mu sync.Mutex
	calls := 0
	isEnrolled = func(m string, _ time.Time) (bool, error) {
		if m != mac {
			return orig(m, time.Time{})
		}
		mu.Lock()
		defer mu.Unlock()
		calls++
		// 1: HTTP upgrade check, 2: pre-register check, 3: post-register check fails.
		return calls < 3, nil
	}
	done := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer close(done)
		HandleWebSocket(w, r)
	}))
	defer server.Close()
	token, err := auth.GenerateAgentJWT(mac)
	if err != nil {
		t.Fatal(err)
	}
	header := http.Header{"Authorization": []string{"Bearer " + token}}
	conn, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), header)
	if resp != nil {
		defer func() { _ = resp.Body.Close() }()
	}
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = conn.Close() }()
	if err := conn.WriteMessage(websocket.TextMessage, []byte(`{"type":"heartbeat","payload":{"hostname":"race"}}`)); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("handler did not close after post-register revocation")
	}
	if fleet.Registry.IsOnline(mac) {
		t.Fatal("revoked node remained registered after post-register check failed")
	}
}
