package fleet

import (
	"sync"
	"time"

	"github.com/arumes31/rpatch/server/internal/cmdsign"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/gorilla/websocket"
)

type agentConn struct {
	conn    *websocket.Conn
	writeMu sync.Mutex
}

// AgentManager holds the live agent connections.
type AgentManager struct {
	agents map[string]*agentConn
	mu     sync.RWMutex
}

var Registry = AgentManager{agents: make(map[string]*agentConn)}

// Register makes conn the connection of node mac.
func (am *AgentManager) Register(mac string, conn *websocket.Conn) {
	am.mu.Lock()
	if am.agents == nil {
		am.agents = make(map[string]*agentConn)
	}
	old := am.agents[mac]
	am.agents[mac] = &agentConn{conn: conn}
	am.mu.Unlock()
	// Close the replaced connection outside the fleet-wide lock.
	if old != nil && old.conn != conn {
		_ = old.conn.Close()
	}
}

// UnregisterConn unregisters mac only if conn is still the registered
// connection for it, so a replaced connection cannot evict its successor.
// It reports whether the agent was unregistered.
func (am *AgentManager) UnregisterConn(mac string, conn *websocket.Conn) bool {
	am.mu.Lock()
	defer am.mu.Unlock()
	if current, ok := am.agents[mac]; !ok || current.conn != conn {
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
	ac, ok := am.agents[mac]
	delete(am.agents, mac)
	am.mu.Unlock()
	if !ok {
		return false
	}
	closeAgentConn(ac, websocket.ClosePolicyViolation, "enrollment revoked")
	return true
}

// CloseAll disconnects every live agent cleanly during server shutdown.
func (am *AgentManager) CloseAll() {
	am.mu.Lock()
	conns := am.agents
	am.agents = make(map[string]*agentConn)
	am.mu.Unlock()
	for _, ac := range conns {
		closeAgentConn(ac, websocket.CloseGoingAway, "server shutting down")
	}
}

func closeAgentConn(ac *agentConn, code int, reason string) {
	ac.writeMu.Lock()
	defer ac.writeMu.Unlock()
	_ = ac.conn.WriteControl(websocket.CloseMessage,
		websocket.FormatCloseMessage(code, reason),
		time.Now().Add(time.Second))
	_ = ac.conn.Close()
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

// send writes one message using only the target connection's write lock so a
// stalled host never blocks the rest of the fleet.
func (am *AgentManager) send(mac, msgType string, payload interface{}) error {
	am.mu.RLock()
	ac, ok := am.agents[mac]
	am.mu.RUnlock()
	if !ok {
		return models.ErrAgentOffline
	}
	ac.writeMu.Lock()
	err := ac.conn.SetWriteDeadline(time.Now().Add(10 * time.Second))
	if err == nil {
		err = ac.conn.WriteJSON(struct {
			Type    string      `json:"type"`
			Payload interface{} `json:"payload"`
		}{Type: msgType, Payload: payload})
	}
	ac.writeMu.Unlock()
	if err != nil {
		// gorilla/websocket latches write errors permanently; drop the dead
		// socket so the host does not stay "online" until readTimeout.
		am.UnregisterConn(mac, ac.conn)
		_ = ac.conn.Close()
	}
	return err
}

// Reset drops all connections (tests).
func (am *AgentManager) Reset() {
	am.mu.Lock()
	defer am.mu.Unlock()
	am.agents = make(map[string]*agentConn)
}

// IsOnline reports whether the node has a live connection.
func (am *AgentManager) IsOnline(mac string) bool {
	am.mu.RLock()
	defer am.mu.RUnlock()
	_, ok := am.agents[mac]
	return ok
}
