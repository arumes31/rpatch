package websocket

import (
	"context"
	"encoding/json"
	"log"
	"net/http"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/fleet"
	"github.com/arumes31/rpatch/server/internal/models"
	"github.com/arumes31/rpatch/server/internal/patching"
	"github.com/arumes31/rpatch/server/internal/proxy"
	"github.com/gorilla/websocket"
)

// maxProgressOutput caps the live output of agents that send their whole
// output tail in every progress message.
const maxProgressOutput = 16 << 10

// tailUTF8 returns at most the last n bytes of s, starting on a character
// boundary so the result stays valid UTF-8.
func tailUTF8(s string, n int) string {
	if len(s) <= n {
		return s
	}
	s = s[len(s)-n:]
	for len(s) > 0 && !utf8.RuneStart(s[0]) {
		s = s[1:]
	}
	return s
}

const (
	// maxMessageBytes caps a single agent message; a result carries up to
	// 300 packages plus 16 KiB output and error each.
	maxMessageBytes = 1 << 20
	// readTimeout must exceed the agent heartbeat interval (30s).
	readTimeout = 2 * time.Minute
)

// isEnrolled is a test seam.
var isEnrolled = db.IsEnrolled

var activeHandlers sync.WaitGroup

// WaitHandlers blocks until all active WebSocket handlers return or ctx expires.
func WaitHandlers(ctx context.Context) {
	done := make(chan struct{})
	go func() {
		activeHandlers.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-ctx.Done():
	}
}

var upgrader = websocket.Upgrader{
	ReadBufferSize:  1024,
	WriteBufferSize: 1024,
	CheckOrigin: func(r *http.Request) bool {
		origin := r.Header.Get("Origin")
		// X-Forwarded-Proto is only honored from TRUSTED_PROXY.
		expectedOrigin := proxy.Scheme(r) + "://" + r.Host
		if origin != "" && origin != expectedOrigin {
			return false
		}
		return true
	},
}

func HandleWebSocket(w http.ResponseWriter, r *http.Request) {
	activeHandlers.Add(1)
	defer activeHandlers.Done()
	// Require Auth
	authHeader := r.Header.Get("Authorization")
	if !strings.HasPrefix(authHeader, "Bearer ") {
		http.Error(w, "Unauthorized - Invalid Header", http.StatusUnauthorized)
		return
	}

	tokenStr := strings.TrimPrefix(authHeader, "Bearer ")

	// Only access tokens are accepted, and the node identity is bound to the
	// token subject for the lifetime of the connection.
	claims, err := auth.ValidateAccessToken(tokenStr)
	if err != nil {
		http.Error(w, "Unauthorized - Invalid Token", http.StatusUnauthorized)
		return
	}
	nodeID, err := claims.GetSubject()
	iat, iatErr := claims.GetIssuedAt()
	if err != nil || nodeID == "" || iatErr != nil || iat == nil {
		http.Error(w, "Unauthorized - Invalid Token", http.StatusUnauthorized)
		return
	}
	issuedAt := iat.Time

	// The access token outlives an enrollment revocation by up to its lifetime,
	// so the enrollment claim is the authority on whether the node may connect.
	enrolled, err := isEnrolled(nodeID, issuedAt)
	if err != nil {
		log.Printf("Enrollment lookup for %q failed: %v", nodeID, err) // #nosec G706 -- %q escapes control characters.
		http.Error(w, "Service unavailable", http.StatusServiceUnavailable)
		return
	}
	if !enrolled {
		http.Error(w, "Unauthorized - Enrollment revoked", http.StatusUnauthorized)
		return
	}

	conn, err := upgrader.Upgrade(w, r, nil)
	if err != nil {
		log.Printf("Upgrade error: %v", err)
		return
	}
	defer func() { _ = conn.Close() }()

	conn.SetReadLimit(maxMessageBytes)
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))

	var registered bool

	// markOffline only cleans up if this connection still owns the node ID;
	// a newer connection for the same node may have replaced it.
	markOffline := func() {
		if !registered || !fleet.Registry.UnregisterConn(nodeID, conn) {
			return
		}
		log.Printf("Agent %q disconnected", nodeID) // #nosec G706 -- %q escapes control characters.
	}

	for {
		_, message, err := conn.ReadMessage()
		if err != nil {
			markOffline()
			break
		}
		_ = conn.SetReadDeadline(time.Now().Add(readTimeout))

		var wsMsg struct {
			Type    string          `json:"type"`
			Payload json.RawMessage `json:"payload"`
		}
		if err := json.Unmarshal(message, &wsMsg); err != nil {
			log.Printf("Unmarshal error: %v", err)
			continue
		}

		switch wsMsg.Type {
		case "heartbeat":
			var p models.HeartbeatPayload
			if err := json.Unmarshal(wsMsg.Payload, &p); err != nil {
				log.Printf("Heartbeat unmarshal error: %v", err)
				continue
			}
			if p.MacAddress != "" && p.MacAddress != nodeID {
				log.Printf("Rejecting heartbeat: node ID %q does not match token subject %q", p.MacAddress, nodeID) // #nosec G706 -- %q escapes control characters.
				_ = conn.WriteControl(websocket.CloseMessage,
					websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "node ID mismatch"),
					time.Now().Add(time.Second))
				markOffline()
				return
			}
			p.MacAddress = nodeID
			if !registered {
				// Check before registering so a stale revoked connection cannot
				// evict a healthy successor, then re-check after registering so
				// a concurrent revocation cannot miss this socket.
				if ok, err := isEnrolled(nodeID, issuedAt); err != nil || !ok {
					_ = conn.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "enrollment revoked"),
						time.Now().Add(time.Second))
					return
				}
				fleet.Registry.Register(nodeID, conn)
				if ok, err := isEnrolled(nodeID, issuedAt); err != nil || !ok {
					fleet.Registry.UnregisterConn(nodeID, conn)
					_ = conn.WriteControl(websocket.CloseMessage,
						websocket.FormatCloseMessage(websocket.ClosePolicyViolation, "enrollment revoked"),
						time.Now().Add(time.Second))
					return
				}
				registered = true
			}

			patching.HandleHeartbeat(nodeID, p)

		case "progress":
			if !registered {
				continue
			}
			var pr struct {
				JobID  string `json:"job_id"`
				Output string `json:"output"`
				// Append: output is what came after the last message (agents
				// before that sent their whole output tail each time).
				Append bool `json:"append"`
			}
			if err := json.Unmarshal(wsMsg.Payload, &pr); err != nil {
				continue
			}
			if !pr.Append {
				pr.Output = tailUTF8(pr.Output, maxProgressOutput)
			}
			if err := db.UpdateJobProgress(nodeID, pr.JobID, pr.Output, pr.Append); err != nil {
				log.Printf("Storing progress of job %q failed: %v", pr.JobID, err) // #nosec G706 -- %q escapes control characters.
			}

		case "result":
			if !registered {
				continue
			}
			var res patching.Result
			if err := json.Unmarshal(wsMsg.Payload, &res); err != nil {
				log.Printf("Result unmarshal error: %v", err)
				continue
			}
			if patching.HandleResult(nodeID, res) {
				if err := fleet.Registry.Ack(nodeID, res.JobID); err != nil {
					log.Printf("Acknowledging job %q failed: %v", res.JobID, err) // #nosec G706 -- %q escapes control characters.
				}
			}
		}
	}
}
