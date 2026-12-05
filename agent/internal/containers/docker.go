// Package containers updates Docker containers to their newest image, the
// way Watchtower does: pull each image, and recreate containers whose image
// changed with their original configuration. It talks to the Docker Engine
// API over the local socket; no Docker CLI or SDK is needed.
package containers

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// Socket is the Docker Engine socket.
var Socket = "/var/run/docker.sock"

// client is a minimal Docker Engine API client.
type client struct {
	http *http.Client
	base string // "http://docker" for the socket, a test server URL in tests
}

// socketTransport is shared, so heartbeats (Info every 30 s) reuse one
// connection instead of leaving idle sockets behind.
var socketTransport = &http.Transport{
	DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "unix", Socket)
	},
	MaxIdleConns:    2,
	IdleConnTimeout: 90 * time.Second,
}

func newSocketClient() *client {
	return &client{http: &http.Client{Transport: socketTransport}, base: "http://docker"}
}

// apiError is a non-2xx answer of the daemon.
type apiError struct {
	Status  int
	Message string
}

func (e *apiError) Error() string { return fmt.Sprintf("docker API %d: %s", e.Status, e.Message) }

func isStatus(err error, status int) bool {
	var ae *apiError
	return errors.As(err, &ae) && ae.Status == status
}

// do sends a request; body is JSON-encoded when not nil, and the JSON answer
// is decoded into out when out is not nil.
func (c *client) do(ctx context.Context, method, path string, body, out any) error {
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.base+path, r)
	if err != nil {
		return err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.http.Do(req) // #nosec G704 -- local Docker socket; paths are built from IDs the daemon returned.
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode >= 300 && resp.StatusCode != http.StatusNotModified {
		var msg struct {
			Message string `json:"message"`
		}
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		if json.Unmarshal(data, &msg) != nil || msg.Message == "" {
			msg.Message = strings.TrimSpace(string(data))
		}
		return &apiError{Status: resp.StatusCode, Message: msg.Message}
	}
	if out == nil {
		_, _ = io.Copy(io.Discard, resp.Body)
		return nil
	}
	return json.NewDecoder(resp.Body).Decode(out)
}

// validRef matches image references and IDs. They are used in URL paths
// unescaped because the daemon routes on raw slashes (library/nginx:1).
var validRef = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._/:@-]{0,254}$`)

// dockerConfigFile is where `docker login` stores registry logins.
var dockerConfigFile = func() string {
	if dir := os.Getenv("DOCKER_CONFIG"); dir != "" {
		return filepath.Join(dir, "config.json")
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".docker", "config.json")
}

// registryAuth returns the X-Registry-Auth header for ref's registry from
// the logins `docker login` stored for the agent's user (root), or "".
// shortcut: credential helpers (credsStore, credHelpers) are not asked; add them when a host needs one.
func registryAuth(ref string) string {
	data, err := os.ReadFile(dockerConfigFile())
	if err != nil {
		return ""
	}
	var cfg struct {
		Auths map[string]struct {
			Auth          string `json:"auth"`
			IdentityToken string `json:"identitytoken"`
		} `json:"auths"`
	}
	if json.Unmarshal(data, &cfg) != nil {
		return ""
	}
	// The registry is the first part of a name when it looks like a host.
	host, _, found := strings.Cut(ref, "/")
	// Docker's rule: a dot, a port, "localhost" or an uppercase letter.
	if !found || (!strings.ContainsAny(host, ".:") && host != "localhost" && host == strings.ToLower(host)) {
		host = "docker.io"
	}
	keys := []string{host, "https://" + host, "https://" + host + "/v1/", "https://" + host + "/v2/"}
	if host == "docker.io" {
		keys = []string{"https://index.docker.io/v1/", "index.docker.io", "docker.io", "registry-1.docker.io"}
	}
	for _, k := range keys {
		entry, ok := cfg.Auths[k]
		if !ok {
			continue
		}
		login := map[string]string{"serveraddress": k}
		if entry.IdentityToken != "" {
			login["identitytoken"] = entry.IdentityToken
		}
		if raw, err := base64.StdEncoding.DecodeString(entry.Auth); err == nil {
			if user, pass, ok := strings.Cut(string(raw), ":"); ok {
				login["username"], login["password"] = user, pass
			}
		}
		if len(login) == 1 {
			return ""
		}
		header, _ := json.Marshal(login)
		return base64.URLEncoding.EncodeToString(header)
	}
	return ""
}

// pull downloads ref. The daemon streams progress as JSON lines and reports
// a failure inside the stream, after a 200 status.
func (c *client) pull(ctx context.Context, ref string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.base+"/images/create?fromImage="+url.QueryEscape(ref), nil)
	if err != nil {
		return err
	}
	if auth := registryAuth(ref); auth != "" {
		req.Header.Set("X-Registry-Auth", auth)
	}
	resp, err := c.http.Do(req) // #nosec G704 -- local Docker socket.
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		return &apiError{Status: resp.StatusCode, Message: strings.TrimSpace(string(data))}
	}
	sc := bufio.NewScanner(resp.Body)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		var line struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(sc.Bytes(), &line) == nil && line.Error != "" {
			return errors.New(line.Error)
		}
	}
	return sc.Err()
}

// container is the part of an inspected container the engine needs. Config,
// HostConfig and the network endpoints are kept as raw maps so a recreated
// container keeps every setting, including ones this code does not know.
type container struct {
	ID    string `json:"Id"`
	Name  string `json:"Name"`
	Image string `json:"Image"` // image ID
	State struct {
		Status  string `json:"Status"`
		Running bool   `json:"Running"`
		Health  *struct {
			Status string `json:"Status"`
		} `json:"Health"`
		ExitCode int `json:"ExitCode"`
	} `json:"State"`
	RestartCount    int            `json:"RestartCount"`
	Config          map[string]any `json:"Config"`
	HostConfig      map[string]any `json:"HostConfig"`
	NetworkSettings struct {
		Networks map[string]map[string]any `json:"Networks"`
	} `json:"NetworkSettings"`
	Mounts []struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Destination string `json:"Destination"`
	} `json:"Mounts"`
}

func (c container) name() string { return strings.TrimPrefix(c.Name, "/") }

func (c container) ref() string { s, _ := c.Config["Image"].(string); return s }

func (c container) labels() map[string]string {
	out := map[string]string{}
	if m, ok := c.Config["Labels"].(map[string]any); ok {
		for k, v := range m {
			if s, ok := v.(string); ok {
				out[k] = s
			}
		}
	}
	return out
}

func (c container) networkMode() string { s, _ := c.HostConfig["NetworkMode"].(string); return s }

func (c *client) inspect(ctx context.Context, id string) (container, error) {
	var ct container
	err := c.do(ctx, http.MethodGet, "/containers/"+url.PathEscape(id)+"/json", nil, &ct)
	return ct, err
}

type image struct {
	ID          string         `json:"Id"`
	RepoDigests []string       `json:"RepoDigests"`
	Config      map[string]any `json:"Config"`
}

func (c *client) inspectImage(ctx context.Context, ref string) (image, error) {
	var im image
	if !validRef.MatchString(ref) {
		return im, fmt.Errorf("invalid image reference %q", ref)
	}
	err := c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, &im)
	return im, err
}

// Info returns the number of containers and running containers, and false
// when no Docker daemon answers.
func Info(ctx context.Context) (total, running int, ok bool) {
	if _, err := os.Stat(Socket); err != nil {
		return 0, 0, false
	}
	var info struct {
		Containers        int `json:"Containers"`
		ContainersRunning int `json:"ContainersRunning"`
	}
	if err := newSocketClient().do(ctx, http.MethodGet, "/info", nil, &info); err != nil {
		return 0, 0, false
	}
	return info.Containers, info.ContainersRunning, true
}
