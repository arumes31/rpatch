package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/arumes31/rpatch/agent/internal/containers"
	"github.com/arumes31/rpatch/agent/internal/updater"
	"github.com/coreos/go-systemd/v22/daemon"
)

// DiskMetric is the space of one filesystem.
type DiskMetric struct {
	Path  string `json:"path"`
	Free  uint64 `json:"free"`
	Total uint64 `json:"total"`
}

// HostMetrics is the host state sent with every heartbeat.
type HostMetrics struct {
	Disks       []DiskMetric `json:"disks,omitempty"`
	UptimeSec   int64        `json:"uptime_sec"`
	Load1       float64      `json:"load1"`
	Load5       float64      `json:"load5"`
	CPUs        int          `json:"cpus"`
	MemTotal    uint64       `json:"mem_total"`
	MemAvail    uint64       `json:"mem_avail"`
	SwapTotal   uint64       `json:"swap_total"`
	SwapFree    uint64       `json:"swap_free"`
	AutoUpdates bool         `json:"auto_updates"` // unattended-upgrades enabled
	// Docker is set when a Docker daemon answers; the controller only sends
	// container jobs to agents that report it.
	Docker *DockerMetrics `json:"docker,omitempty"`
}

// DockerMetrics counts and lists the host's containers.
type DockerMetrics struct {
	Containers int `json:"containers"`
	Running    int `json:"running"`
	// List is sorted by name and capped (older controllers ignore it).
	List []containers.Container `json:"list,omitempty"`
}

// The engine can be slow on a loaded host, so heartbeats report the last
// result and a background probe refreshes it.
var (
	dockerMu      sync.Mutex
	dockerLast    *DockerMetrics
	dockerProbed  time.Time
	dockerProbing bool
	dockerProbe   = func() *DockerMetrics {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		list, total, running, ok := containers.List(ctx)
		if !ok {
			return nil
		}
		return &DockerMetrics{Containers: total, Running: running, List: list}
	}
)

const dockerProbeEvery = 30 * time.Second

var dockerInfoFunc = func() *DockerMetrics {
	dockerMu.Lock()
	defer dockerMu.Unlock()
	if !dockerProbing && time.Since(dockerProbed) >= dockerProbeEvery {
		dockerProbing = true
		go func() {
			m := dockerProbe()
			_, serr := os.Stat(containers.SocketPath())
			dockerMu.Lock()
			// A slow or failed probe keeps the last value while the daemon exists.
			if m != nil || serr != nil {
				dockerLast = m
			}
			dockerProbed, dockerProbing = time.Now(), false
			dockerMu.Unlock()
		}()
	}
	return dockerLast
}

var (
	procDir       = "/proc"
	diskUsageFunc = updater.DiskUsage
	deviceIDFunc  = updater.DeviceID
)

func readProc(name string) string {
	b, err := os.ReadFile(procDir + "/" + name) // #nosec G304 -- fixed /proc files.
	if err != nil {
		return ""
	}
	return string(b)
}

// collectMetrics reads disk, memory, load and uptime. Missing values stay 0.
func collectMetrics() *HostMetrics {
	m := &HostMetrics{CPUs: runtime.NumCPU(), AutoUpdates: autoUpdates.Load(), Docker: dockerInfoFunc()}
	seen := map[uint64]bool{}
	for _, p := range []string{"/", "/var", "/boot"} {
		free, total, err := diskUsageFunc(p)
		if err != nil || total == 0 {
			continue
		}
		if dev, ok := deviceIDFunc(p); ok {
			if seen[dev] {
				continue // same filesystem as an earlier path
			}
			seen[dev] = true
		}
		m.Disks = append(m.Disks, DiskMetric{Path: p, Free: free, Total: total})
	}
	if f := strings.Fields(readProc("uptime")); len(f) > 0 {
		up, _ := strconv.ParseFloat(f[0], 64)
		m.UptimeSec = int64(up)
	}
	if f := strings.Fields(readProc("loadavg")); len(f) > 1 {
		m.Load1, _ = strconv.ParseFloat(f[0], 64)
		m.Load5, _ = strconv.ParseFloat(f[1], 64)
	}
	for _, line := range strings.Split(readProc("meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseUint(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			m.MemTotal = kb << 10
		case "MemAvailable:":
			m.MemAvail = kb << 10
		case "SwapTotal:":
			m.SwapTotal = kb << 10
		case "SwapFree:":
			m.SwapFree = kb << 10
		}
	}
	return m
}

// Unattended upgrades would race the patch window for the dpkg lock; rpatch
// owns patching on its hosts, so the agent switches them off.
var (
	noUnattendedFile    = "/etc/apt/apt.conf.d/99rpatch-no-unattended"
	noUnattendedContent = "// Managed by rpatch: patching runs in the rpatch window.\nAPT::Periodic::Unattended-Upgrade \"0\";\n"
	aptConfigFunc       = func() ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "apt-config", "dump", "APT::Periodic::Unattended-Upgrade").Output()
	}
	// autoUpdates caches autoUpdatesEnabled: the heartbeat must not fork
	// apt-config every 30 seconds. Refreshed at start and after each job.
	autoUpdates      atomic.Bool
	disableTimerFunc = func() error {
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		return exec.CommandContext(ctx, "systemctl", "disable", "--now", "apt-daily-upgrade.timer").Run()
	}
)

func isApt() bool { _, err := os.Stat("/usr/bin/apt-get"); return err == nil }

// disableUnattendedUpgrades writes the apt override and stops the timer.
func disableUnattendedUpgrades() {
	if !isApt() {
		return
	}
	if cur, err := os.ReadFile(noUnattendedFile); err != nil || string(cur) != noUnattendedContent {
		// #nosec G306 -- apt configuration must be world-readable.
		if err := os.WriteFile(noUnattendedFile, []byte(noUnattendedContent), 0o644); err != nil {
			log.Printf("Cannot disable unattended-upgrades: %v", err)
			return
		}
		log.Println("Disabled unattended-upgrades (rpatch patches this host)")
	}
	_ = disableTimerFunc()
}

func refreshAutoUpdates() { autoUpdates.Store(autoUpdatesEnabled()) }

func autoUpdatesEnabled() bool {
	if !isApt() {
		return false
	}
	out, err := aptConfigFunc()
	if err != nil {
		return false
	}
	// APT::Periodic::Unattended-Upgrade "N"; any value but 0 (days, "always") enables it.
	_, v, ok := strings.Cut(string(out), `"`)
	v, _, _ = strings.Cut(v, `"`)
	return ok && v != "" && v != "0"
}

// agentEnabledFunc reports an error unless the agent starts at boot; a host
// rebooted without it would never report back.
var agentEnabledFunc = func(ctx context.Context) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	if _, err := os.Stat("/run/openrc"); err == nil {
		out, err := exec.CommandContext(ctx, "rc-update", "show", "default").Output()
		if err != nil || !bytes.Contains(out, []byte("rpatch-agent")) {
			return errors.New("rpatch-agent is not in the default runlevel")
		}
		return nil
	}
	out, _ := exec.CommandContext(ctx, "systemctl", "is-enabled", "rpatch-agent").Output()
	if s := strings.TrimSpace(string(out)); s != "enabled" {
		return fmt.Errorf("rpatch-agent is %q at boot, not enabled", s)
	}
	return nil
}

// jobProgress collects the output of the running job and hands it to the
// session in chunks, each sent once (the controller appends them).
type jobProgress struct {
	mu    sync.Mutex
	jobID string
	buf   []byte // not sent yet
	last  []byte // the chunk handed out last, for resend
	done  bool   // the job ended; forget it once buf is sent
}

const (
	// progressChunk keeps a progress message well under the controller's
	// 1 MiB WebSocket read limit, also when JSON escaping grows it.
	progressChunk = 8 << 10
	// maxProgressBuffer bounds what waits while the controller is away.
	maxProgressBuffer = 1 << 20
)

var progress jobProgress

func (p *jobProgress) start(jobID string) {
	p.mu.Lock()
	p.jobID, p.buf, p.last, p.done = jobID, nil, nil, false
	p.mu.Unlock()
}

// stop ends the job; output that is not sent yet is still handed out.
func (p *jobProgress) stop() {
	p.mu.Lock()
	p.done = true
	p.mu.Unlock()
}

func (p *jobProgress) Write(b []byte) (int, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jobID == "" || p.done {
		return len(b), nil
	}
	p.buf = append(p.buf, b...)
	if len(p.buf) > maxProgressBuffer {
		i := len(p.buf) - maxProgressBuffer
		for i < len(p.buf) && !utf8.RuneStart(p.buf[i]) {
			i++
		}
		p.buf = p.buf[i:]
	}
	return len(b), nil
}

// resend puts the chunk handed out last back after a failed send.
func (p *jobProgress) resend() {
	p.mu.Lock()
	p.buf = append(p.last, p.buf...)
	p.last = nil
	p.mu.Unlock()
}

// take returns a progress message with the next chunk of unsent output.
func (p *jobProgress) take() ([]byte, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.jobID == "" || len(p.buf) == 0 {
		if p.done {
			p.jobID, p.buf, p.last = "", nil, nil
		}
		return nil, false
	}
	n := min(len(p.buf), progressChunk)
	// Do not split a UTF-8 character between two chunks.
	for n < len(p.buf) && n > progressChunk-utf8.UTFMax && !utf8.RuneStart(p.buf[n]) {
		n--
	}
	p.last = append([]byte(nil), p.buf[:n]...)
	p.buf = p.buf[n:]
	if len(p.buf) == 0 {
		p.buf = nil
	}
	data, err := json.Marshal(map[string]any{"job_id": p.jobID, "output": string(p.last), "append": true})
	return data, err == nil
}

// Watchdog: systemd restarts the agent if it stops pinging. It pings while
// the connection loop makes progress or a job runs, so a long patch is never
// killed.
var (
	lastAlive  atomic.Int64
	jobRunning atomic.Bool
	sdNotify   = daemon.SdNotify
)

func markAlive() { lastAlive.Store(time.Now().UnixNano()) }

func watchdogHealthy(interval time.Duration, now time.Time) bool {
	return jobRunning.Load() || now.Sub(time.Unix(0, lastAlive.Load())) < interval
}

func runWatchdog(ctx context.Context) {
	interval, err := daemon.SdWatchdogEnabled(false)
	if err != nil || interval <= 0 {
		return
	}
	markAlive()
	t := time.NewTicker(max(interval/3, time.Millisecond))
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-t.C:
			if watchdogHealthy(interval, now) {
				_, _ = sdNotify(false, daemon.SdNotifyWatchdog)
			}
		}
	}
}
