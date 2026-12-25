package main

import (
	"bytes"
	"cmp"
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"math/rand/v2"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/arumes31/rpatch/agent/internal/containers"
	"github.com/arumes31/rpatch/agent/internal/identity"
	"github.com/arumes31/rpatch/agent/internal/state"
	"github.com/arumes31/rpatch/agent/internal/updater"
	"github.com/coreos/go-systemd/v22/daemon"
	"github.com/gorilla/websocket"
)

// trustedPubKeyBuild is the release signing key, set at build time with
// -ldflags "-X main.trustedPubKeyBuild=<base64>"; TRUSTED_PUB_KEY overrides it.
var trustedPubKeyBuild string

var TrustedPubKey = strings.TrimSpace(cmp.Or(os.Getenv("TRUSTED_PUB_KEY"), trustedPubKeyBuild))

// buildUnix is the build time (Unix seconds, -X main.buildUnix=...). A
// self-update only accepts a signed build that is newer.
var buildUnix = "0"

var (
	rebootRequired   atomic.Bool
	rebootCacheReady atomic.Bool
)

func refreshRebootRequired(pm updater.PackageManager) {
	rebootRequired.Store(pm.RebootRequired())
	rebootCacheReady.Store(true)
}

// Version is the agent release version, set at build time with
// -ldflags "-X main.Version=<version>".
var Version = "dev"

const (
	// maxAgentBinaryBytes caps the size of a downloaded agent binary.
	maxAgentBinaryBytes = 256 << 20
	// maxManifestBytes caps the update manifest and its signature.
	maxManifestBytes = 64 << 10
)

// Keep service-owned storage and destructive host operations behind injectable
// boundaries so command tests never depend on or modify the host installation.
var (
	getIdentityFunc     = identity.GetOrGenerate
	loadStateFunc       = state.LoadState
	loadTokensFunc      = loadTokens
	saveStateFunc       = state.SaveState
	clearStateFunc      = state.ClearState
	selfDestructFunc    = updater.SelfDestruct
	canSelfDestructFunc = updater.CanSelfDestruct
)

// Message types matching server
const (
	MsgTypeHeartbeat = "heartbeat"
	MsgTypeCommand   = "command"
	MsgTypeResult    = "result"
	MsgTypeAck       = "ack"
	MsgTypeProgress  = "progress"
)

type WSMessage struct {
	Type    string          `json:"type"`
	Payload json.RawMessage `json:"payload"`
}

type HeartbeatPayload struct {
	MacAddress   string       `json:"mac_address"`
	Hostname     string       `json:"hostname"`
	OS           string       `json:"os"`
	OSVersion    string       `json:"os_version"`
	Kernel       string       `json:"kernel"`
	BootID       string       `json:"boot_id"`
	AgentVersion string       `json:"agent_version"`
	RebootNeeded bool         `json:"reboot_needed"`
	Metrics      *HostMetrics `json:"metrics,omitempty"`
	// Time lets the server detect clock skew (older servers ignore it).
	Time int64 `json:"time,omitempty"`
}

type CommandPayload struct {
	ID        string   `json:"id"`
	Action    string   `json:"action"`
	Packages  []string `json:"packages,omitempty"`
	NodeID    string   `json:"node_id,omitempty"`
	ExpiresAt int64    `json:"expires_at,omitempty"`
	Signature string   `json:"signature,omitempty"`
}

type TokenPair struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// getDataDir returns the platform-specific data directory for rpatch.
func getDataDir() string {
	if runtime.GOOS == "windows" {
		pd := os.Getenv("PROGRAMDATA")
		if pd == "" {
			pd = `C:\ProgramData`
		}
		return filepath.Join(pd, "rpatch")
	}
	return "/etc/rpatch"
}

func performSelfDiagnosis() {
	fmt.Println("--- rpatch Agent Self-Diagnosis ---")

	fmt.Print("1. Identity check: ")
	nodeID, err := getIdentityFunc()
	if err != nil {
		fmt.Printf("FAILED: %v\n", err)
	} else {
		fmt.Printf("UUID=%s [OK]\n", nodeID)
	}

	fmt.Print("2. Package Manager check: ")
	pm, err := updater.DetectPackageManager()
	if err != nil {
		fmt.Printf("FAILED: %v\n", err)
	} else {
		fmt.Printf("Detected=%T [OK]\n", pm)
	}

	fmt.Print("3. Disk Space check: ")
	if err := updater.CheckDiskSpace(getDataDir(), 100*1024*1024); err != nil {
		fmt.Printf("FAILED: %v\n", err)
	} else {
		fmt.Println("Available > 100MB [OK]")
	}

	fmt.Print("4. Network (Server) check: ")
	req, err := controllerRequest(context.Background(), "GET", os.Getenv("SERVER_URL"), "/health", nil)
	if err != nil {
		fmt.Printf("FAILED: %v\n", err)
		return
	}
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := controllerClient(30 * time.Second).Do(req)
	if err != nil {
		fmt.Printf("FAILED: %v\n", err)
	} else {
		fmt.Printf("Server Health=%d [OK]\n", resp.StatusCode)
		_ = resp.Body.Close()
	}

	fmt.Println("Self-diagnosis complete.")
}

// controllerHealthy asks the controller's /health endpoint.
func controllerHealthy(ctx context.Context, serverURL string) error {
	req, err := controllerRequest(ctx, "GET", serverURL, "/health", nil)
	if err != nil {
		return err
	}
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := controllerClient(10 * time.Second).Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4<<10))
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("health check answered %d", resp.StatusCode)
	}
	return nil
}

func getTokenFile() string {
	return filepath.Join(getDataDir(), "tokens.json")
}

func saveTokens(pair TokenPair) error {
	// #nosec G117 -- Intentional credential persistence, written only to an owner-restricted file by writeTokens.
	data, err := json.Marshal(pair)
	if err != nil {
		return err
	}
	return writeTokens(getTokenFile(), data)
}

func loadTokens() (*TokenPair, error) {
	data, err := os.ReadFile(getTokenFile())
	if err != nil {
		return nil, err
	}
	var pair TokenPair
	if err := json.Unmarshal(data, &pair); err != nil {
		return nil, err
	}
	return &pair, nil
}

func refreshTokens(ctx context.Context, serverURL, nodeID string, refreshToken string) (*TokenPair, error) {
	reqBody, _ := json.Marshal(map[string]string{
		"mac":           nodeID,
		"refresh_token": refreshToken,
	})

	req, err := controllerRequest(ctx, "POST", serverURL, "/api/v1/auth/refresh", bytes.NewBuffer(reqBody))
	if err != nil {
		return nil, fmt.Errorf("failed to create refresh request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")

	client := controllerClient(30 * time.Second)
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("refresh failed: %d", resp.StatusCode)
	}

	var pair TokenPair
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestBytes)).Decode(&pair); err != nil {
		return nil, err
	}
	if pair.AccessToken == "" || pair.RefreshToken == "" {
		return nil, errors.New("refresh response missing tokens")
	}
	return &pair, nil
}

func main() {
	verifyFlag := flag.Bool("verify", false, "Perform self-diagnosis and exit")
	enrollFlag := flag.Bool("enroll", false, "Redeem the installer's registration grant (RPATCH_* env) and exit")
	versionFlag := flag.Bool("version", false, "Print the version and exit")
	statusFlag := flag.Bool("status", false, "Print the connection status and exit (1 when not connected)")
	flag.Parse()

	if *versionFlag {
		fmt.Println(Version)
		return
	}
	if *statusFlag {
		os.Exit(printStatus(os.Stdout, time.Now()))
	}

	if *enrollFlag {
		if err := enroll(context.Background()); err != nil {
			log.Fatalf("Enrollment failed: %v", err)
		}
		return
	}

	if *verifyFlag {
		performSelfDiagnosis()
		return
	}

	_, _ = daemon.SdNotify(false, daemon.SdNotifyReady)
	RunAgent(context.Background())
}

func RunAgent(ctx context.Context) {
	log.Println("Starting rpatch Agent...")

	pm, err := updater.DetectPackageManager()
	if err != nil {
		log.Fatalf("Failed to detect package manager: %v", err)
	}

	nodeID, err := getIdentityFunc()
	if err != nil {
		log.Fatalf("Failed to get agent identity: %v", err)
	}
	log.Printf("Agent Identity (UUID): %s", nodeID)

	CommandPubKey = strings.TrimSpace(CommandPubKey)
	if CommandPubKey == "" {
		log.Println("WARNING: COMMAND_PUB_KEY is not set; server commands are executed without signature verification.")
	} else if _, err := validateCommandPubKey(CommandPubKey); err != nil {
		log.Fatalf("Invalid COMMAND_PUB_KEY: %v", err)
	}

	cleanupOldBackup()
	_ = dockerInfoFunc() // start the first Docker probe before the first heartbeat
	lastState, serr := loadStateFunc()
	if serr != nil {
		log.Printf("Failed to load saved job state: %v", serr)
	}
	reportInterruptedJob(lastState)
	disableUnattendedUpgrades()
	refreshAutoUpdates()
	refreshRebootRequired(pm)
	go runWatchdog(ctx)

	serverURL := os.Getenv("SERVER_URL")
	// Refuse to start rather than send credentials to, or take commands from,
	// a controller whose identity cannot be established.
	if _, err := controllerEndpoint(serverURL, ""); err != nil {
		log.Fatalf("Invalid controller configuration: %v", err)
	}
	// A recreated rpatch server container must answer before it is kept.
	containers.SelfHealthy = func(ctx context.Context) error { return controllerHealthy(ctx, serverURL) }

	backoff := minBackoff
	retried := false
	for {
		markAlive()
		started := time.Now()
		err := connectOnce(ctx, serverURL, nodeID, pm)
		if ctx.Err() != nil {
			return
		}
		if errors.Is(err, errRetryNow) && !retried {
			retried = true
			continue
		}
		retried = false
		if time.Since(started) > time.Minute {
			backoff = minBackoff // the session ran; reconnect quickly
		}
		wait := jitter(backoff)
		if err != nil {
			log.Printf("Connection error: %v. Retrying in %v...", err, wait.Round(time.Second))
		}
		backoff = min(backoff*2, maxBackoff)
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// Reconnect backoff: quick after a control-plane restart, at most 30s.
var (
	minBackoff = 2 * time.Second
	maxBackoff = 30 * time.Second
)

// jitter spreads reconnects of many agents over [d/2, d], so a wait never
// exceeds the backoff cap.
func jitter(d time.Duration) time.Duration {
	return d/2 + time.Duration(rand.Int64N(int64(d)/2+1)) // #nosec G404 -- jitter, not security.
}

var (
	errRetryNow  = errors.New("retry now")
	errReconnect = errors.New("scheduled reconnect")
)

// sessionLifetime forces a periodic reconnect. The reconnect refreshes the
// expired access token, which also rotates the refresh token and extends the
// enrollment claim; without it a connection that stays up longer than the
// refresh token lifetime (7 days) would lose its enrollment.
var sessionLifetime = 12 * time.Hour

// readTimeout covers three 30s heartbeat pings without a pong.
var readTimeout = 90 * time.Second

func connectOnce(ctx context.Context, serverURL, nodeID string, pm updater.PackageManager) error {
	tokens, err := loadTokensFunc()
	if err != nil || tokens == nil {
		return fmt.Errorf("agent is not enrolled (no tokens in %s); run the installer from the rpatch setup page", getTokenFile())
	}

	u, err := controllerEndpoint(serverURL, "/ws")
	if err != nil {
		return err
	}
	if u.Scheme == "https" {
		u.Scheme = "wss"
	} else {
		u.Scheme = "ws"
	}
	header := http.Header{}
	header.Set("Authorization", "Bearer "+tokens.AccessToken)

	// #nosec G706 -- %q escapes newlines and other control characters.
	log.Printf("Connecting to %q", u.String())
	conn, resp, err := websocket.DefaultDialer.DialContext(ctx, u.String(), header)
	if err != nil {
		if resp != nil && resp.StatusCode == http.StatusUnauthorized {
			log.Println("Unauthorized. Attempting token refresh...")
			newTokens, rerr := refreshTokens(ctx, serverURL, nodeID, tokens.RefreshToken)
			if rerr != nil {
				return fmt.Errorf("token refresh failed: %w", rerr)
			}
			if serr := saveTokens(*newTokens); serr != nil {
				return fmt.Errorf("cannot store refreshed tokens: %w", serr)
			}
			return errRetryNow
		}
		return fmt.Errorf("websocket dial: %w", err)
	}
	defer func() { _ = conn.Close() }()
	log.Println("Connected to controller")
	return runSession(ctx, conn, nodeID, pm)
}

// runSession reads commands in a goroutine and does all writes itself:
// gorilla/websocket allows only one concurrent writer.
func runSession(ctx context.Context, conn *websocket.Conn, nodeID string, pm updater.PackageManager) error {
	// A controller that vanished without closing (host reboot behind NAT)
	// leaves writes succeeding for ~15 min; pings plus a read deadline
	// notice it within readTimeout. The server answers pings automatically.
	conn.SetReadLimit(1 << 20)
	_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
	conn.SetPongHandler(func(string) error { return conn.SetReadDeadline(time.Now().Add(readTimeout)) })
	readErr := make(chan error, 1)
	go func() {
		for {
			var wsMsg WSMessage
			if err := conn.ReadJSON(&wsMsg); err != nil {
				readErr <- err
				return
			}
			conn.SetReadLimit(1 << 20)
			_ = conn.SetReadDeadline(time.Now().Add(readTimeout))
			if wsMsg.Type == MsgTypeAck {
				var ack struct {
					JobID string `json:"job_id"`
				}
				if json.Unmarshal(wsMsg.Payload, &ack) == nil {
					ackResult(ack.JobID)
				}
				continue
			}
			if wsMsg.Type != MsgTypeCommand {
				continue
			}
			var cmd CommandPayload
			if err := json.Unmarshal(wsMsg.Payload, &cmd); err != nil {
				log.Printf("Command unmarshal error: %v", err)
				continue
			}
			// Command fields are untrusted until verified; %q escapes
			// control characters so they cannot forge log lines.
			log.Printf("Received command: %q (Job: %q)", cmd.Action, cmd.ID)
			if err := verifyCommand(cmd, nodeID, time.Now()); err != nil {
				log.Printf("Rejected command %q: %v", cmd.ID, err)
				continue
			}
			go executeCommand(ctx, pm, cmd)
		}
	}()

	write := func(msgType string, payload []byte) error {
		_ = conn.SetWriteDeadline(time.Now().Add(30 * time.Second))
		return conn.WriteJSON(WSMessage{Type: msgType, Payload: payload})
	}
	sendHeartbeat := func() error {
		data, _ := json.Marshal(newHeartbeat(nodeID, pm))
		err := write(MsgTypeHeartbeat, data)
		if err == nil {
			recordConnected(nodeID)
		}
		return err
	}
	// sendProgress sends job output produced since the last call: a few
	// chunks at a time, so the session keeps serving heartbeats and
	// shutdown while a long backlog drains. more: output is left.
	sendProgress := func() (more bool, err error) {
		for range 8 {
			data, ok := progress.take()
			if !ok {
				return false, nil
			}
			if err := write(MsgTypeProgress, data); err != nil {
				progress.resend() // send it on the next connection
				return false, err
			}
		}
		return true, nil
	}
	resultsHeld := false // results wait until the rest of the output is sent
	const (
		progressIdleEvery  = 3 * time.Second
		progressDrainEvery = 50 * time.Millisecond
	)
	progressTicker := time.NewTicker(progressIdleEvery)
	defer progressTicker.Stop()
	// Results stay queued until the controller acknowledges them; a result
	// sent again after a reconnect is recorded only once. The rest of a
	// job's output goes first, so the controller has the whole log.
	setHeld := func(held bool) {
		if held == resultsHeld {
			return
		}
		resultsHeld = held
		if held {
			progressTicker.Reset(progressDrainEvery)
		} else {
			progressTicker.Reset(progressIdleEvery)
		}
	}
	flushResults := func() error {
		more, err := sendProgress()
		setHeld(more)
		if err != nil || more {
			return err
		}
		for _, data := range pendingResults() {
			if err := write(MsgTypeResult, data); err != nil {
				return err
			}
		}
		return nil
	}

	// Heartbeat first: the controller registers the node on its heartbeat.
	if err := sendHeartbeat(); err != nil {
		return err
	}
	if err := flushResults(); err != nil {
		return err
	}

	ticker := time.NewTicker(heartbeatInterval)
	defer ticker.Stop()
	reconnect := time.NewTimer(sessionLifetime)
	defer reconnect.Stop()
	for {
		var err error
		select {
		case <-ctx.Done():
			return ctx.Err()
		case err = <-readErr:
			return err
		case <-reconnect.C:
			return errReconnect
		case <-ticker.C:
			markAlive()
			if err = conn.WriteControl(websocket.PingMessage, nil, time.Now().Add(10*time.Second)); err == nil {
				err = sendHeartbeat()
			}
		case <-progressTicker.C:
			if resultsHeld {
				err = flushResults()
			} else {
				_, err = sendProgress()
			}
		case <-resultsReady:
			err = flushResults()
		}
		if err != nil {
			return err
		}
	}
}

func newHeartbeat(nodeID string, pm updater.PackageManager) HeartbeatPayload {
	hostname, _ := os.Hostname()
	osVersion, kernel, bootID := hostInfo()
	reboot := pm.RebootRequired()
	if rebootCacheReady.Load() {
		reboot = rebootRequired.Load()
	}
	return HeartbeatPayload{
		MacAddress:   nodeID,
		Hostname:     hostname,
		OS:           runtime.GOOS,
		OSVersion:    osVersion,
		Kernel:       kernel,
		BootID:       bootID,
		AgentVersion: Version,
		RebootNeeded: reboot,
		Metrics:      collectMetrics(),
		Time:         time.Now().Unix(),
	}
}

// enroll redeems the one-time registration grant from the installer
// (RPATCH_GROUP, RPATCH_TIMESTAMP, RPATCH_NONCE, RPATCH_SIGNATURE) for a token pair.
func enroll(ctx context.Context) error {
	serverURL := os.Getenv("SERVER_URL")
	if _, err := controllerEndpoint(serverURL, ""); err != nil {
		return fmt.Errorf("invalid SERVER_URL: %w", err)
	}
	nodeID, err := getIdentityFunc()
	if err != nil {
		return fmt.Errorf("identity: %w", err)
	}
	// A reinstall keeps working credentials. Credentials the controller no
	// longer accepts (expired or revoked) are replaced with the fresh grant.
	if t, err := loadTokensFunc(); err == nil && t != nil {
		fresh, rerr := refreshTokens(ctx, serverURL, nodeID, t.RefreshToken)
		if rerr == nil {
			if err := saveTokens(*fresh); err != nil {
				return err
			}
			log.Println("Already enrolled; credentials refreshed.")
			return nil
		}
		log.Printf("Stored credentials were rejected (%v); enrolling with the new grant.", rerr)
	}
	body, _ := json.Marshal(map[string]string{
		"mac":       nodeID,
		"group":     os.Getenv("RPATCH_GROUP"),
		"timestamp": os.Getenv("RPATCH_TIMESTAMP"),
		"nonce":     os.Getenv("RPATCH_NONCE"),
		"signature": os.Getenv("RPATCH_SIGNATURE"),
	})
	req, err := controllerRequest(ctx, "POST", serverURL, "/api/v1/auth/login", bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := controllerClient(30 * time.Second).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		return fmt.Errorf("enrollment rejected: %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	var pair TokenPair
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxManifestBytes)).Decode(&pair); err != nil || pair.AccessToken == "" || pair.RefreshToken == "" {
		return fmt.Errorf("invalid enrollment response: %v", err)
	}
	if err := saveTokens(pair); err != nil {
		return err
	}
	log.Printf("Enrolled as node %s", nodeID)
	return nil
}

// agentManifest describes a signed agent release. The Ed25519 signature
// (TRUSTED_PUB_KEY) covers the raw manifest bytes, binding the binary hash to
// a version and platform so an older signed build cannot be replayed.
type agentManifest struct {
	Version string `json:"version"`
	OS      string `json:"os"`
	Arch    string `json:"arch"`
	SHA256  string `json:"sha256"`
	Size    int64  `json:"size"`
	Built   int64  `json:"built"` // Unix seconds; must be newer than this agent's build
}

var performSecureAgentUpdateFunc = performSecureAgentUpdate

func performSecureAgentUpdate(ctx context.Context) updater.UpdateResult {
	serverURL := os.Getenv("SERVER_URL")
	client := controllerClient(5 * time.Minute)

	binPath := "/download/rpatch-agent-" + runtime.GOOS + "-" + runtime.GOARCH
	manifestBytes, err := fetchLimited(ctx, client, serverURL, binPath+".manifest", maxManifestBytes)
	if err != nil {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("failed to download manifest: %v", err)}
	}
	sigBytes, err := fetchLimited(ctx, client, serverURL, binPath+".manifest.sig", maxManifestBytes)
	if err != nil {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("failed to download manifest signature: %v", err)}
	}
	manifest, err := verifyManifest(manifestBytes, sigBytes, Version, buildUnix)
	if err != nil {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("manifest verification failed: %v", err)}
	}

	req, err := controllerRequest(ctx, "GET", serverURL, binPath, nil)
	if err != nil {
		return updater.UpdateResult{Success: false, Error: err}
	}
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := client.Do(req)
	if err != nil {
		return updater.UpdateResult{Success: false, Error: err}
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("HTTP %d during agent download", resp.StatusCode)}
	}

	agentPath, err := os.Executable()
	if err != nil {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("failed to determine executable path: %v", err)}
	}
	if resolved, rerr := filepath.EvalSymlinks(agentPath); rerr == nil {
		agentPath = resolved
	}
	// Next to the binary, so the final rename stays on one filesystem.
	tmpFile, err := os.CreateTemp(filepath.Dir(agentPath), ".rpatch-agent-*")
	if err != nil {
		return updater.UpdateResult{Success: false, Error: err}
	}
	tmpName := tmpFile.Name()
	defer func() {
		_ = os.Remove(tmpName)
	}()

	// Never read more than the signed size, and verify the signed hash.
	hasher := sha256.New()
	n, err := io.Copy(io.MultiWriter(tmpFile, hasher), io.LimitReader(resp.Body, manifest.Size+1))
	if err != nil {
		_ = tmpFile.Close()
		return updater.UpdateResult{Success: false, Error: err}
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return updater.UpdateResult{Success: false, Error: err}
	}
	if err := tmpFile.Close(); err != nil {
		return updater.UpdateResult{Success: false, Error: err}
	}
	if n != manifest.Size {
		return updater.UpdateResult{Success: false, Error: fmt.Errorf("binary size %d does not match manifest size %d", n, manifest.Size)}
	}
	if !strings.EqualFold(hex.EncodeToString(hasher.Sum(nil)), manifest.SHA256) {
		return updater.UpdateResult{Success: false, Error: errors.New("binary hash does not match signed manifest")}
	}

	// #nosec G302 -- This is the Ed25519-verified executable; others may execute but cannot modify it.
	if err := os.Chmod(tmpName, 0755); err != nil {
		return updater.UpdateResult{Success: false, Error: err}
	}

	// One rename replaces the binary atomically. Windows cannot replace a
	// running exe, only rename it, so it is moved aside first.
	backupPath := ""
	if runtime.GOOS == "windows" {
		backupPath = agentPath + ".bak"
		if err := os.Rename(agentPath, backupPath); err != nil && !os.IsNotExist(err) {
			return updater.UpdateResult{Success: false, Error: err}
		}
	}

	if err := os.Rename(tmpName, agentPath); err != nil {
		if backupPath != "" {
			_ = os.Rename(backupPath, agentPath) // Rollback
		}
		return updater.UpdateResult{Success: false, Error: err}
	}

	log.Printf("Agent updated from %s to %s", Version, manifest.Version)
	// executeCommand restarts the service once the result is delivered.
	return updater.UpdateResult{Success: true, Output: "updated to " + manifest.Version}
}

// fetchLimited downloads a small controller resource, failing if it exceeds limit.
func fetchLimited(ctx context.Context, client *http.Client, serverURL, endpoint string, limit int64) ([]byte, error) {
	req, err := controllerRequest(ctx, "GET", serverURL, endpoint, nil)
	if err != nil {
		return nil, err
	}
	// #nosec G704 -- Request URL comes from validated operator SERVER_URL; TLS is verified and redirects are disabled.
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, errors.New("response too large")
	}
	return data, nil
}

// verifyManifest checks the manifest signature against TRUSTED_PUB_KEY and
// that it targets this platform with another version built after this one
// (versions are commit hashes, so the build time orders them; an older
// signed build cannot be replayed).
func verifyManifest(manifestBytes, sigBase64 []byte, currentVersion, currentBuild string) (*agentManifest, error) {
	if TrustedPubKey == "" {
		return nil, fmt.Errorf("TRUSTED_PUB_KEY not set: refusing to verify signature")
	}

	pubKeyBytes, err := base64.StdEncoding.DecodeString(TrustedPubKey)
	if err != nil {
		return nil, fmt.Errorf("failed to decode trusted public key: %v", err)
	}
	if len(pubKeyBytes) != ed25519.PublicKeySize {
		return nil, fmt.Errorf("invalid public key size")
	}

	sigBytes, err := base64.StdEncoding.DecodeString(strings.TrimSpace(string(sigBase64)))
	if err != nil {
		return nil, fmt.Errorf("failed to decode signature: %v", err)
	}
	if !ed25519.Verify(pubKeyBytes, manifestBytes, sigBytes) {
		return nil, fmt.Errorf("cryptographic signature verification failed")
	}

	var m agentManifest
	if err := json.Unmarshal(manifestBytes, &m); err != nil {
		return nil, fmt.Errorf("invalid manifest: %v", err)
	}
	if m.OS != runtime.GOOS || m.Arch != runtime.GOARCH {
		return nil, fmt.Errorf("manifest targets %s/%s, not %s/%s", m.OS, m.Arch, runtime.GOOS, runtime.GOARCH)
	}
	if m.Size <= 0 || m.Size > maxAgentBinaryBytes {
		return nil, fmt.Errorf("invalid binary size %d", m.Size)
	}
	if len(m.SHA256) != sha256.Size*2 {
		return nil, fmt.Errorf("invalid binary hash")
	}
	built, err := strconv.ParseInt(currentBuild, 10, 64)
	if err != nil {
		return nil, fmt.Errorf("invalid build timestamp %q: %w", currentBuild, err)
	}
	if m.Version == "" || m.Version == currentVersion {
		return nil, fmt.Errorf("version %q is already running", m.Version)
	}
	if m.Built <= built {
		return nil, fmt.Errorf("refusing build from %d: not newer than this build (%d)", m.Built, built)
	}
	return &m, nil
}

func restartAgent(ctx context.Context) ([]byte, error) {
	if runtime.GOOS == "windows" {
		return restartWindowsAgent()
	}
	if isOpenRC() {
		// "rc-service restart" from inside the service dies with it: the stop
		// cleans up the service's processes before the start. Under
		// supervise-daemon (the installer's init script) exiting is enough,
		// it starts the new binary after respawn_delay.
		if underSupervisor() {
			log.Println("Exiting; supervise-daemon starts the new binary")
			exitFunc(1)
			return nil, nil
		}
		return exec.CommandContext(ctx, "rc-service", "rpatch-agent", "restart").CombinedOutput()
	}
	return exec.CommandContext(ctx, "systemctl", "restart", "rpatch-agent").CombinedOutput()
}

var exitFunc = os.Exit

var isOpenRC = func() bool { _, err := os.Stat("/run/openrc"); return err == nil }

// underSupervisor reports whether the parent process is supervise-daemon.
// It reads the executable path: /proc/<pid>/comm is cut to 15 characters
// ("supervise-daemo").
var underSupervisor = func() bool {
	exe, err := os.Readlink(fmt.Sprintf("/proc/%d/exe", os.Getppid()))
	return err == nil && isSupervisorExe(exe)
}

func isSupervisorExe(path string) bool { return filepath.Base(path) == "supervise-daemon" }
