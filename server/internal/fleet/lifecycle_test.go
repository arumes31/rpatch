package fleet

import (
	"crypto/ed25519"
	"crypto/rand"
	"errors"
	"github.com/arumes31/rpatch/server/internal/cmdsign"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/gorilla/websocket"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func socketPair(t *testing.T) (*websocket.Conn, *websocket.Conn) {
	t.Helper()
	accepted := make(chan *websocket.Conn, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		accepted <- conn
	}))
	t.Cleanup(server.Close)
	client, resp, err := websocket.DefaultDialer.Dial("ws"+strings.TrimPrefix(server.URL, "http"), nil)
	if err != nil {
		t.Fatal(err)
	}
	if resp != nil {
		_ = resp.Body.Close()
	}
	var peer *websocket.Conn
	select {
	case peer = <-accepted:
	case <-time.After(time.Second):
		t.Fatal("upgrade timed out")
	}
	t.Cleanup(func() { _ = client.Close(); _ = peer.Close() })
	return peer, client
}

func TestAgentLifecycleAndCommandDelivery(t *testing.T) {
	manager := &AgentManager{}
	manager.Reset()
	peer, client := socketPair(t)
	manager.Register("node", peer)
	if !manager.IsOnline("node") {
		t.Fatal("registration missing")
	}
	if err := manager.SendCommand("node", models.CommandPayload{ID: "job", Action: "apply_updates", Packages: []string{"curl"}}); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var message struct {
		Type    string                `json:"type"`
		Payload models.CommandPayload `json:"payload"`
	}
	if err := client.ReadJSON(&message); err != nil {
		t.Fatal(err)
	}
	if message.Type != "command" || message.Payload.ID != "job" || message.Payload.Packages[0] != "curl" {
		t.Fatalf("wrong command: %+v", message)
	}
	replacement, _ := socketPair(t)
	manager.Register("node", replacement)
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	if _, _, err := client.ReadMessage(); err == nil {
		t.Fatal("re-registration left previous connection open")
	} else {
		var networkError net.Error
		if errors.As(err, &networkError) && networkError.Timeout() {
			t.Fatal("old connection timed out instead of being closed")
		}
	}
	if err := manager.SendCommand("unknown", models.CommandPayload{}); !errors.Is(err, models.ErrAgentOffline) {
		t.Fatalf("offline command: %v", err)
	}
}

func TestUnregisterConnIgnoresReplacedConnection(t *testing.T) {
	manager := &AgentManager{}
	manager.Reset()
	first, _ := socketPair(t)
	second, _ := socketPair(t)
	manager.Register("node", first)
	// Re-registering the same connection (a later heartbeat) must keep it open.
	manager.Register("node", first)
	if err := manager.SendCommand("node", models.CommandPayload{ID: "job"}); err != nil {
		t.Fatalf("heartbeat closed its own connection: %v", err)
	}
	manager.Register("node", second)
	if manager.UnregisterConn("node", first) {
		t.Fatal("replaced connection evicted its successor")
	}
	if !manager.IsOnline("node") {
		t.Fatal("successor marked offline")
	}
	if !manager.UnregisterConn("node", second) {
		t.Fatal("current connection not unregistered")
	}
	if manager.IsOnline("node") {
		t.Fatal("unregister did not mark offline")
	}
	if manager.UnregisterConn("node", second) {
		t.Fatal("unregistered twice")
	}
}

func TestSendCommandSignsWhenKeyConfigured(t *testing.T) {
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	cmdsign.SetKey(priv)
	t.Cleanup(func() { cmdsign.SetKey(nil) })
	manager := &AgentManager{}
	manager.Reset()
	peer, client := socketPair(t)
	manager.Register("node", peer)
	if err := manager.SendCommand("node", models.CommandPayload{ID: "job", Action: "check_updates"}); err != nil {
		t.Fatal(err)
	}
	if err := client.SetReadDeadline(time.Now().Add(time.Second)); err != nil {
		t.Fatal(err)
	}
	var message struct {
		Payload models.CommandPayload `json:"payload"`
	}
	if err := client.ReadJSON(&message); err != nil {
		t.Fatal(err)
	}
	if message.Payload.NodeID != "node" || message.Payload.Signature == "" || message.Payload.ExpiresAt == 0 {
		t.Fatalf("command not signed: %+v", message.Payload)
	}
}

func TestDisconnectClosesAndUnregistersNode(t *testing.T) {
	manager := &AgentManager{}
	manager.Reset()
	if manager.Disconnect("node") {
		t.Fatal("disconnected a node that was never registered")
	}
	conn, peer := socketPair(t)
	manager.Register("node", conn)
	if !manager.Disconnect("node") {
		t.Fatal("registered node was not disconnected")
	}
	if err := manager.SendCommand("node", models.CommandPayload{ID: "after"}); err != models.ErrAgentOffline {
		t.Fatalf("disconnected node still reachable: %v", err)
	}
	_ = peer.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, _, err := peer.ReadMessage(); err == nil {
		t.Fatal("peer connection still open after disconnect")
	}
}
