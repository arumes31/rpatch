package fleet

import (
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/cmdsign"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/gorilla/websocket"
)

// AgentManager holds the live agent connections.
type AgentManager struct {
	agents map[string]*websocket.Conn
	mu     sync.RWMutex
}

var Registry = AgentManager{agents: make(map[string]*websocket.Conn)}

// Register makes conn the connection of node mac.
func (am *AgentManager) Register(mac string, conn *websocket.Conn) {
	am.mu.Lock()
	defer am.mu.Unlock()
	// Close existing connection to prevent resource leak on re-registration
	if oldConn, ok := am.agents[mac]; ok && oldConn != conn {
		_ = oldConn.Close() // The old connection is being replaced.
	}
	am.agents[mac] = conn
}

// UnregisterConn unregisters mac only if conn is still the registered
// connection for it, so a replaced connection cannot evict its successor.
// It reports whether the agent was unregistered.
func (am *AgentManager) UnregisterConn(mac string, conn *websocket.Conn) bool {
	am.mu.Lock()
	defer am.mu.Unlock()
	if current, ok := am.agents[mac]; !ok || current != conn {
		return false
	}
	delete(am.agents, mac)
	return true
}

// Disconnect unregisters mac and closes its live connection, if any. It is
// used when a node's enrollment is revoked, so the revoked node cannot keep
// an already authenticated session. It reports whether a connection was
// closed.
func (am *AgentManager) Disconnect(mac string) bool {
	am.mu.Lock()
	defer am.mu.Unlock()
	conn, ok := am.agents[mac]
	delete(am.agents, mac)
	if !ok {
		return false
	}
	_ = conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "enrollment revoked"),
		time.Now().Add(time.Second))
	_ = conn.Close()
	return true
}
func (am *AgentManager) SendCommand(mac string, cmd models.CommandPayload) error {
	cmd, err := cmdsign.Sign(cmd, mac)
	if err != nil {
		return err
	}
	return am.send(mac, "command", cmd)
}

// Ack tells the agent that the result of jobID is stored.
func (am *AgentManager) Ack(mac, jobID string) error {
	return am.send(mac, "ack", map[string]string{"job_id": jobID})
}

// send writes one message; the lock keeps a single writer per connection.
func (am *AgentManager) send(mac, msgType string, payload interface{}) error {
	am.mu.Lock()
	defer am.mu.Unlock()
	conn, ok := am.agents[mac]
	if !ok {
		return models.ErrAgentOffline
	}
	// The fleet-wide lock is held: a stalled agent must not block the others.
	if err := conn.SetWriteDeadline(time.Now().Add(10 * time.Second)); err != nil {
		return err
	}
	return conn.WriteJSON(struct {
		Type    string      `json:"type"`
		Payload interface{} `json:"payload"`
	}{Type: msgType, Payload: payload})
}

// Reset drops all connections (tests).
func (am *AgentManager) Reset() {
	am.mu.Lock()
	defer am.mu.Unlock()
	am.agents = make(map[string]*websocket.Conn)
}

// IsOnline reports whether the node has a live connection.
func (am *AgentManager) IsOnline(mac string) bool {
	am.mu.RLock()
	defer am.mu.RUnlock()
	_, ok := am.agents[mac]
	return ok
}
