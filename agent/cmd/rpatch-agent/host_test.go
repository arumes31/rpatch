package main

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/coreos/go-systemd/v22/daemon"
)

func TestCollectMetrics(t *testing.T) {
	dir := t.TempDir()
	write := func(name, body string) {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("uptime", "3600.52 100.0\n")
	write("loadavg", "1.50 0.75 0.20 1/100 999\n")
	write("meminfo", "MemTotal:       1000 kB\nMemAvailable:    250 kB\nSwapTotal:       400 kB\nSwapFree:        100 kB\n")
	oldProc, oldDisk, oldDev := procDir, diskUsageFunc, deviceIDFunc
	t.Cleanup(func() { procDir, diskUsageFunc, deviceIDFunc = oldProc, oldDisk, oldDev })
	procDir = dir
	// / and /var share a device; equal capacities alone must not merge paths.
	deviceIDFunc = func(p string) (uint64, bool) { return map[string]uint64{"/": 1, "/var": 1, "/boot": 2}[p], true }
	diskUsageFunc = func(p string) (uint64, uint64, error) {
		switch p {
		case "/":
			return 10, 100, nil
		case "/var":
			return 10, 100, nil // same filesystem as /
		case "/boot":
			return 5, 50, nil
		}
		return 0, 0, errors.New("missing")
	}
	m := collectMetrics()
	if m.UptimeSec != 3600 || m.Load1 != 1.5 || m.Load5 != 0.75 {
		t.Fatalf("uptime/load: %+v", m)
	}
	if m.MemTotal != 1000<<10 || m.MemAvail != 250<<10 || m.SwapTotal != 400<<10 || m.SwapFree != 100<<10 {
		t.Fatalf("memory: %+v", m)
	}
	if len(m.Disks) != 2 || m.Disks[0].Path != "/" || m.Disks[1].Path != "/boot" {
		t.Fatalf("disks: %+v", m.Disks)
	}
}

func TestDisableUnattendedUpgrades(t *testing.T) {
	if !isApt() {
		t.Skip("needs apt-get")
	}
	oldFile, oldTimer := noUnattendedFile, disableTimerFunc
	t.Cleanup(func() { noUnattendedFile, disableTimerFunc = oldFile, oldTimer })
	noUnattendedFile = filepath.Join(t.TempDir(), "99rpatch")
	timer := 0
	disableTimerFunc = func() error { timer++; return nil }
	disableUnattendedUpgrades()
	disableUnattendedUpgrades() // idempotent
	got, err := os.ReadFile(noUnattendedFile)
	if err != nil || string(got) != noUnattendedContent || timer != 2 {
		t.Fatalf("override %q %v, timer calls %d", got, err, timer)
	}

	oldCfg := aptConfigFunc
	t.Cleanup(func() { aptConfigFunc = oldCfg })
	aptConfigFunc = func() ([]byte, error) { return []byte(`APT::Periodic::Unattended-Upgrade "1";`), nil }
	refreshAutoUpdates()
	if !autoUpdatesEnabled() || !collectMetrics().AutoUpdates {
		t.Error("enabled unattended-upgrades not reported")
	}
	aptConfigFunc = func() ([]byte, error) { return []byte(`APT::Periodic::Unattended-Upgrade "0";`), nil }
	if autoUpdatesEnabled() {
		t.Error("disabled unattended-upgrades reported as enabled")
	}
	aptConfigFunc = func() ([]byte, error) { return []byte(`APT::Periodic::Unattended-Upgrade "always";`), nil }
	if !autoUpdatesEnabled() {
		t.Error("\"always\" not reported as enabled")
	}
}

func TestJobProgress(t *testing.T) {
	var p jobProgress
	if _, ok := p.take(); ok {
		t.Fatal("progress without a job")
	}
	chunk := func() string {
		t.Helper()
		data, ok := p.take()
		if !ok {
			t.Fatal("no progress after output")
		}
		var raw map[string]any
		_ = json.Unmarshal(data, &raw)
		if raw["job_id"] != "job-1" || raw["append"] != true {
			t.Fatalf("progress message: %v", raw)
		}
		return raw["output"].(string)
	}
	p.start("job-1")
	want := strings.Repeat("ä", progressChunk) + "tail" // 2 bytes each: chunks must not split one
	_, _ = p.Write([]byte(want))
	first := chunk()
	if len(first) > progressChunk || !utf8.ValidString(first) {
		t.Fatalf("first chunk: %d bytes, valid UTF-8 %v", len(first), utf8.ValidString(first))
	}
	p.resend() // a failed send keeps the chunk for the next connection
	got := ""
	p.stop() // output written before the job ended is still handed out
	_, _ = p.Write([]byte("late"))
	for {
		data, ok := p.take()
		if !ok {
			break
		}
		var raw map[string]any
		_ = json.Unmarshal(data, &raw)
		got += raw["output"].(string)
	}
	if got != want {
		t.Fatalf("output lost or repeated: %d bytes, want %d", len(got), len(want))
	}
	if _, ok := p.take(); ok {
		t.Fatal("progress after the job ended")
	}
}

func TestWatchdogHealthy(t *testing.T) {
	now := time.Now()
	lastAlive.Store(now.Add(-time.Hour).UnixNano())
	jobRunning.Store(false)
	if watchdogHealthy(time.Minute, now) {
		t.Fatal("stalled agent reported healthy")
	}
	jobRunning.Store(true) // a long patch must never trip the watchdog
	if !watchdogHealthy(time.Minute, now) {
		t.Fatal("running job tripped the watchdog")
	}
	jobRunning.Store(false)
	markAlive()
	if !watchdogHealthy(time.Minute, time.Now()) {
		t.Fatal("live agent reported unhealthy")
	}
}

func TestRunWatchdogPings(t *testing.T) {
	t.Setenv("WATCHDOG_USEC", "30000") // 30ms
	t.Setenv("WATCHDOG_PID", "")
	pings := make(chan string, 10)
	old := sdNotify
	t.Cleanup(func() { sdNotify = old })
	sdNotify = func(_ bool, state string) (bool, error) {
		select { // never block the watchdog goroutine
		case pings <- state:
		default:
		}
		return true, nil
	}
	jobRunning.Store(true) // healthy regardless of scheduling delays
	defer jobRunning.Store(false)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { runWatchdog(ctx); close(done) }()
	// Stop the goroutine before Cleanup restores sdNotify.
	defer func() { cancel(); <-done }()
	select {
	case s := <-pings:
		if s != daemon.SdNotifyWatchdog {
			t.Fatalf("ping %q", s)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no watchdog ping")
	}
}

func TestJitter(t *testing.T) {
	for range 100 {
		if d := jitter(2 * time.Second); d < time.Second || d > 2*time.Second {
			t.Fatalf("jitter %v out of range", d)
		}
	}
}

func TestOpenRCRestartExitsUnderSupervisor(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix restart path")
	}
	oldRC, oldSup, oldExit := isOpenRC, underSupervisor, exitFunc
	t.Cleanup(func() { isOpenRC, underSupervisor, exitFunc = oldRC, oldSup, oldExit })
	isOpenRC = func() bool { return true }
	underSupervisor = func() bool { return true }
	code := -1
	exitFunc = func(c int) { code = c }
	if _, err := restartAgent(context.Background()); err != nil || code != 1 {
		t.Fatalf("restart under supervise-daemon: code %d, err %v", code, err)
	}
}

func TestIsSupervisorExe(t *testing.T) {
	if !isSupervisorExe("/sbin/supervise-daemon") || isSupervisorExe("/sbin/supervise-daemo") || isSupervisorExe("/usr/lib/systemd/systemd") {
		t.Fatal("supervise-daemon detection")
	}
}
