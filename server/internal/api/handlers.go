package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"html/template"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/arumes31/rpatch/server/internal/auth"
	"github.com/arumes31/rpatch/server/internal/cmdsign"
	"github.com/arumes31/rpatch/server/internal/proxy"
	"github.com/arumes31/rpatch/server/static"
)

var validGroupRegex = regexp.MustCompile("^[a-zA-Z0-9._-]+$")

// validHostRegex matches a plain host name, IPv4 or bracketed IPv6 address
// with an optional port. It is applied to the Host header when BASE_URL is
// not configured.
var validHostRegex = regexp.MustCompile(`^([a-zA-Z0-9.-]+|\[[0-9a-fA-F:.]+\])(:[0-9]{1,5})?$`)

var (
	errInvalidBaseURL  = errors.New("invalid base URL")
	errInsecureBaseURL = errors.New("base URL must use HTTPS for non-loopback hosts")
)

func isValidGroupName(group string) bool {
	return validGroupRegex.MatchString(group)
}

func escapeBash(s string) string {
	return strings.ReplaceAll(s, "'", "'\\''")
}

// resolveBaseURL returns the externally visible server URL. BASE_URL should
// always be set in production; the Host header fallback is restricted to
// well-formed host[:port] values so it cannot inject markup or script text.
func resolveBaseURL(r *http.Request) (string, error) {
	baseURL := os.Getenv("BASE_URL")
	if baseURL == "" {
		// NOTE: If TRUSTED_PROXY is not set, X-Forwarded-Proto is ignored and only r.TLS is used.
		// Set TRUSTED_PROXY to the proxy's IP to enable X-Forwarded-Proto trust.
		if !validHostRegex.MatchString(r.Host) {
			return "", errInvalidBaseURL
		}
		baseURL = fmt.Sprintf("%s://%s", proxy.Scheme(r), r.Host)
	}
	parsedURL, err := url.Parse(baseURL)
	if err != nil || parsedURL.Host == "" {
		return "", errInvalidBaseURL
	}
	parsedURL.Scheme = strings.ToLower(parsedURL.Scheme)
	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return "", errInvalidBaseURL
	}
	if parsedURL.User != nil || parsedURL.RawQuery != "" || parsedURL.Fragment != "" ||
		strings.ContainsAny(parsedURL.Path, " \t\r\n'\"`$;|&\\<>()") {
		return "", errInvalidBaseURL
	}
	// Generated install commands pipe the downloaded script into a privileged
	// shell, so remote origins must be authenticated with TLS. Plain HTTP is
	// only acceptable for a controller on the same host.
	if parsedURL.Scheme == "http" && !isLoopbackHost(parsedURL.Hostname()) {
		return "", errInsecureBaseURL
	}
	return strings.TrimRight(parsedURL.String(), "/"), nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

// SetupTokenHeader carries a one-time install token from the Add host page.
const SetupTokenHeader = "X-Setup-Token" // #nosec G101 -- a header name, not a credential.

type setupNonceKey struct{}

func groupParam(r *http.Request) string {
	if g := r.URL.Query().Get("group"); g != "" {
		return g
	}
	return "default"
}

// HandleSetupRoute serves the installer to the admin (Bearer token or UI
// session) or to a host holding a one-time install token. The token's nonce
// becomes the enrollment nonce, so each token enrolls one agent.
func HandleSetupRoute(w http.ResponseWriter, r *http.Request) {
	token := r.Header.Get(SetupTokenHeader)
	if token == "" {
		AuthMiddleware(HandleSetup)(w, r)
		return
	}
	// Wrong install tokens count against the same per-IP budget as wrong Bearer tokens.
	ip := clientIP(r)
	if !badTokenLimiter.allow(ip) {
		tooManyRequests(w)
		return
	}
	nonce, ok := auth.ValidateSetupToken(groupParam(r), token, time.Now())
	if !ok {
		http.Error(w, "Invalid or expired install token", http.StatusUnauthorized)
		return
	}
	badTokenLimiter.refund(ip)
	HandleSetup(w, r.WithContext(context.WithValue(r.Context(), setupNonceKey{}, nonce)))
}

// HandleSetupToken issues a one-time install token for the Add host page.
func HandleSetupToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	group := groupParam(r)
	if !isValidGroupName(group) {
		http.Error(w, "Invalid group name", http.StatusBadRequest)
		return
	}
	setAuditDetail(r, "group="+group)
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"token":      auth.NewSetupToken(group, time.Now()),
		"expires_in": int(auth.SetupTokenTTL.Seconds()),
	})
}

func HandleSetup(w http.ResponseWriter, r *http.Request) {
	group := groupParam(r)
	if !isValidGroupName(group) {
		http.Error(w, "Invalid group name", http.StatusBadRequest)
		return
	}
	// The installer is a POSIX sh script for Linux (systemd or OpenRC).
	if osType := r.URL.Query().Get("os"); osType == "windows" {
		http.Error(w, "Only Linux hosts are supported", http.StatusBadRequest)
		return
	}

	baseURL, err := resolveBaseURL(r)
	if err != nil {
		log.Printf("BaseURL rejected for setup script (host %q): %v", r.Host, err) // #nosec G706 -- %q escapes control characters.
		http.Error(w, "Invalid server configuration", http.StatusInternalServerError)
		return
	}

	timestamp := time.Now().Format(time.RFC3339)
	nonce, _ := r.Context().Value(setupNonceKey{}).(string)
	if nonce == "" {
		nonce = auth.NewRegistrationNonce()
		actor := "ui"
		if strings.HasPrefix(r.Header.Get("Authorization"), "Bearer ") {
			actor = "api"
		}
		recordAudit(r, actor, "installer fetched", "", "group="+group)
	}
	signature := auth.GenerateRegistrationSignature(group, timestamp, nonce)

	script := generateLinuxScript(group, timestamp, nonce, signature, baseURL)

	w.Header().Set("Content-Type", "text/plain")
	w.Header().Set("Cache-Control", "no-store")
	if _, err := fmt.Fprint(w, script); err != nil {
		log.Printf("Setup response write failed: %v", err)
	}
}

var setupTemplate = template.Must(template.ParseFS(static.FS, "setup.html"))

func ServeSetupUI(w http.ResponseWriter, r *http.Request) {
	baseURL, err := resolveBaseURL(r)
	if err != nil {
		log.Printf("BaseURL rejected for host %q: %v", r.Host, err) // #nosec G706 -- %q escapes control characters.
		http.Error(w, "Invalid server configuration", http.StatusInternalServerError)
		return
	}

	var buf bytes.Buffer
	if err := setupTemplate.Execute(&buf, struct{ BaseURL string }{BaseURL: baseURL}); err != nil {
		log.Printf("Error executing template: %v", err)
		http.Error(w, "Failed to render setup page", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(buf.Bytes())
}

// generateLinuxScript returns a POSIX sh installer for systemd and OpenRC
// hosts. It downloads the agent from this server, redeems the one-time
// registration grant and starts the service. Re-running it upgrades the agent
// and keeps the existing enrollment.
func generateLinuxScript(group, ts, nonce, sig, url string) string {
	pub := cmdsign.PublicKey()
	insecure := ""
	if strings.HasPrefix(url, "http://") {
		// resolveBaseURL only allows plain HTTP for loopback (development).
		insecure = "ALLOW_INSECURE_LOOPBACK=true\n"
	}
	return fmt.Sprintf(`#!/bin/sh
set -eu
echo "--- rpatch agent setup ---"
SERVER_URL='%s'
COMMAND_PUB_KEY='%s'
RPATCH_GROUP='%s'
RPATCH_TIMESTAMP='%s'
RPATCH_NONCE='%s'
RPATCH_SIGNATURE='%s'
export RPATCH_GROUP RPATCH_TIMESTAMP RPATCH_NONCE RPATCH_SIGNATURE

[ "$(id -u)" -eq 0 ] || { echo "Run as root (sudo sh)." >&2; exit 1; }
case "$(uname -m)" in
  x86_64|amd64) ARCH=amd64 ;;
  aarch64|arm64) ARCH=arm64 ;;
  *) echo "Unsupported architecture: $(uname -m)" >&2; exit 1 ;;
esac

echo "1. Downloading agent (linux/$ARCH)..."
mkdir -p /etc/rpatch /var/lib/rpatch
chmod 700 /etc/rpatch /var/lib/rpatch
TMP=$(mktemp)
trap 'rm -f "$TMP"' EXIT
URL="$SERVER_URL/download/rpatch-agent-linux-$ARCH"
PROTO=$(echo "$SERVER_URL" | cut -d: -f1)
# curl is required: BusyBox wget cannot refuse redirects.
command -v curl >/dev/null 2>&1 || { echo "curl is required (apt-get install curl / apk add curl)." >&2; exit 1; }
curl -fsS --proto "=$PROTO" --max-redirs 0 -o "$TMP" "$URL"
install -m 0755 "$TMP" /usr/local/bin/rpatch-agent.new
mv -f /usr/local/bin/rpatch-agent.new /usr/local/bin/rpatch-agent

echo "2. Writing configuration..."
umask 077
printf 'SERVER_URL=%%s\nCOMMAND_PUB_KEY=%%s\n%s' "$SERVER_URL" "$COMMAND_PUB_KEY" > /etc/rpatch/agent.env

echo "3. Enrolling..."
set -a
# shellcheck source=/dev/null
. /etc/rpatch/agent.env
set +a
/usr/local/bin/rpatch-agent --enroll

echo "4. Installing service..."
if [ -d /run/systemd/system ] && command -v systemctl >/dev/null 2>&1; then
  cat > /etc/systemd/system/rpatch-agent.service <<'UNIT'
[Unit]
Description=rpatch patch management agent
After=network-online.target
Wants=network-online.target

[Service]
EnvironmentFile=/etc/rpatch/agent.env
ExecStart=/usr/local/bin/rpatch-agent
Restart=always
RestartSec=10
# The agent pings systemd while it is healthy (and during jobs).
WatchdogSec=300
NotifyAccess=main
# Package upgrades must not be killed with the agent.
KillMode=process

[Install]
WantedBy=multi-user.target
UNIT
  systemctl daemon-reload
  systemctl enable rpatch-agent >/dev/null 2>&1
  systemctl restart rpatch-agent
elif command -v rc-update >/dev/null 2>&1; then
  cat > /etc/init.d/rpatch-agent <<'RC'
#!/sbin/openrc-run
name="rpatch-agent"
description="rpatch patch management agent"
command="/usr/local/bin/rpatch-agent"
supervisor="supervise-daemon"
respawn_delay=10
output_log="/var/log/rpatch-agent.log"
error_log="/var/log/rpatch-agent.log"
depend() { need net; }
start_pre() { set -a; . /etc/rpatch/agent.env; set +a; }
RC
  chmod 0755 /etc/init.d/rpatch-agent
  rc-update add rpatch-agent default >/dev/null 2>&1
  rc-service rpatch-agent restart
else
  echo "No systemd or OpenRC found; start /usr/local/bin/rpatch-agent with /etc/rpatch/agent.env yourself." >&2
  exit 1
fi

echo "5. Installing rpatch-uninstall..."
mkdir -p /usr/local/sbin
cat > /usr/local/sbin/rpatch-uninstall <<'UNINSTALL'
#!/bin/sh
# Removes the rpatch agent from this host. Also remove the host in rpatch
# (POST /api/v1/nodes/revoke) so its enrollment is released.
set -eu
[ "$(id -u)" -eq 0 ] || { echo "Run as root." >&2; exit 1; }
if [ -f /etc/systemd/system/rpatch-agent.service ]; then
  systemctl disable --now rpatch-agent >/dev/null 2>&1 || true
  rm -f /etc/systemd/system/rpatch-agent.service
  systemctl daemon-reload
fi
if [ -f /etc/init.d/rpatch-agent ]; then
  rc-service rpatch-agent stop >/dev/null 2>&1 || true
  rc-update del rpatch-agent default >/dev/null 2>&1 || true
  rm -f /etc/init.d/rpatch-agent
fi
rm -rf /etc/rpatch /var/lib/rpatch
rm -f /usr/local/bin/rpatch-agent /usr/local/bin/rpatch-agent.bak /var/log/rpatch-agent.log
if [ -f /etc/apt/apt.conf.d/99rpatch-no-unattended ]; then
  rm -f /etc/apt/apt.conf.d/99rpatch-no-unattended
  echo "unattended-upgrades config restored; re-enable its timer with: systemctl enable --now apt-daily-upgrade.timer"
fi
rm -f /usr/local/sbin/rpatch-uninstall
echo "rpatch agent removed."
UNINSTALL
chmod 0755 /usr/local/sbin/rpatch-uninstall

echo "6. Self-check..."
/usr/local/bin/rpatch-agent --verify || true
echo "SUCCESS: rpatch agent installed and enrolled (group: $RPATCH_GROUP)"
echo "To remove it later: sudo rpatch-uninstall"
`, escapeBash(url), escapeBash(pub), escapeBash(group), escapeBash(ts), escapeBash(nonce), escapeBash(sig), insecure)
}

// agentFiles are the only files served from AGENT_DIR: the agent binaries
// and the signed release manifests the agents verify before a self-update.
// Nothing from the request reaches the file system.
var agentFiles = map[string]string{
	"rpatch-agent-linux-amd64":              "rpatch-agent-linux-amd64",
	"rpatch-agent-linux-arm64":              "rpatch-agent-linux-arm64",
	"rpatch-agent-linux-amd64.manifest":     "rpatch-agent-linux-amd64.manifest",
	"rpatch-agent-linux-arm64.manifest":     "rpatch-agent-linux-arm64.manifest",
	"rpatch-agent-linux-amd64.manifest.sig": "rpatch-agent-linux-amd64.manifest.sig",
	"rpatch-agent-linux-arm64.manifest.sig": "rpatch-agent-linux-arm64.manifest.sig",
}

func HandleAgentDownload(w http.ResponseWriter, r *http.Request) {
	name, ok := agentFiles[r.PathValue("file")]
	if !ok {
		http.NotFound(w, r)
		return
	}
	dir := os.Getenv("AGENT_DIR")
	if dir == "" {
		dir = "/app/agents"
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	http.ServeFileFS(progressWriter{w, http.NewResponseController(w)}, r, os.DirFS(dir), name)
}

// progressWriter renews the write deadline before every write: the ~10 MB
// binary takes longer than the server's WriteTimeout on slow links, while a
// client that stops reading is still dropped after a minute.
type progressWriter struct {
	http.ResponseWriter
	rc *http.ResponseController
}

func (p progressWriter) Write(b []byte) (int, error) {
	_ = p.rc.SetWriteDeadline(time.Now().Add(time.Minute))
	return p.ResponseWriter.Write(b)
}
