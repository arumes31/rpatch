package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/patching"
)

func stubFleet(t *testing.T, nodes []db.Node, online map[string]bool, open map[string]db.Job) {
	t.Helper()
	oldList, oldOnline, oldOpen, oldExcl := listNodes, isOnline, listOpenJobs, containerExclusions
	t.Cleanup(func() { listNodes, isOnline, listOpenJobs, containerExclusions = oldList, oldOnline, oldOpen, oldExcl })
	containerExclusions = func(string) (map[string][]string, error) { return map[string][]string{"b": {"db"}}, nil }
	listNodes = func() ([]db.Node, error) { return nodes, nil }
	isOnline = func(id string) bool { return online[id] }
	listOpenJobs = func() (map[string]db.Job, error) { return open, nil }
}

func TestHandleNodesStatus(t *testing.T) {
	stubFleet(t, []db.Node{
		{ID: "a", PendingUpdates: 0},
		{ID: "b", PendingUpdates: 4},
		{ID: "c", RebootRequired: true},
		{ID: "d"},
		{ID: "e", PendingUpdates: 2},
		{ID: "f", PendingUpdates: -1},
	}, map[string]bool{"a": true, "b": true, "c": true, "e": true, "f": true},
		map[string]db.Job{"e": {ID: "j1", Action: "apply_updates"}})

	rr := httptest.NewRecorder()
	HandleNodes(rr, httptest.NewRequest(http.MethodGet, "/api/v1/nodes", nil))
	var got []NodeView
	if err := json.Unmarshal(rr.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got[1].ContainerExclusions[0] != "db" || got[0].ContainerExclusions == nil {
		t.Errorf("exclusions: %v %v", got[0].ContainerExclusions, got[1].ContainerExclusions)
	}
	want := []string{"up to date", "updates", "reboot required", "offline", "patching", "unknown"}
	for i, w := range want {
		if got[i].Status != w {
			t.Errorf("node %s: status %q want %q", got[i].ID, got[i].Status, w)
		}
	}

	rr = httptest.NewRecorder()
	HandleStats(rr, httptest.NewRequest(http.MethodGet, "/api/v1/stats", nil))
	var st map[string]int
	_ = json.Unmarshal(rr.Body.Bytes(), &st)
	if st["total"] != 6 || st["online"] != 5 || st["with_updates"] != 2 || st["pending_updates"] != 6 || st["reboot_required"] != 1 {
		t.Errorf("stats %v", st)
	}

	oldSch, oldWin := listSchedules, windowStatusFor
	t.Cleanup(func() { listSchedules, windowStatusFor = oldSch, oldWin })
	listSchedules = func() ([]db.Schedule, error) { return []db.Schedule{{ID: 1, Name: "Default"}}, nil }
	windowStatusFor = func([]db.Schedule, []db.Node) patching.Status { return patching.Status{Running: true} }
	rr = httptest.NewRecorder()
	HandleOverview(rr, httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil))
	var ov struct {
		Nodes     []NodeView      `json:"nodes"`
		Stats     map[string]any  `json:"stats"`
		Window    patching.Status `json:"window"`
		Schedules []ScheduleView  `json:"schedules"`
	}
	if err := json.Unmarshal(rr.Body.Bytes(), &ov); err != nil || rr.Code != http.StatusOK {
		t.Fatalf("overview: %d %v", rr.Code, err)
	}
	if len(ov.Nodes) != 6 || ov.Nodes[4].Status != "patching" || ov.Stats["total"] != float64(6) || !ov.Window.Running ||
		len(ov.Schedules) != 1 || ov.Schedules[0].Hosts != 0 {
		t.Errorf("overview: %+v", ov)
	}
	listSchedules = func() ([]db.Schedule, error) { return nil, sql.ErrConnDone }
	rr = httptest.NewRecorder()
	HandleOverview(rr, httptest.NewRequest(http.MethodGet, "/api/v1/overview", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Errorf("overview with failing schedules: %d", rr.Code)
	}
}

func TestHandleNodeAction(t *testing.T) {
	old := dispatch
	t.Cleanup(func() { dispatch = old })
	var gotNode, gotAction string
	dispatch = func(node, action, trigger string) (string, error) {
		gotNode, gotAction = node, action
		switch node {
		case "off":
			return "", patching.ErrOffline
		case "busy":
			return "j0", patching.ErrBusy
		}
		return "j1", nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/nodes/{id}/action", HandleNodeAction)
	do := func(node, body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPost, "/api/v1/nodes/"+node+"/action", strings.NewReader(body)))
		return rr.Code
	}
	if c := do("n1", `{"action":"apply_updates"}`); c != http.StatusAccepted || gotNode != "n1" || gotAction != "apply_updates" {
		t.Errorf("patch: %d %s %s", c, gotNode, gotAction)
	}
	if c := do("n1", `{"action":"bogus"}`); c != http.StatusBadRequest {
		t.Errorf("unknown action must be rejected, got %d", c)
	}
	if c := do("n1", `{"action":"self_destruct"}`); c != http.StatusAccepted || gotAction != "self_destruct" {
		t.Errorf("uninstall: %d", c)
	}
	if c := do("off", `{"action":"reboot"}`); c != http.StatusConflict {
		t.Errorf("offline: %d", c)
	}
	if c := do("busy", `{"action":"reboot"}`); c != http.StatusConflict {
		t.Errorf("busy: %d", c)
	}
}

func TestHandleNodePolicy(t *testing.T) {
	old, oldGet := patchNode, getSchedule
	t.Cleanup(func() { patchNode, getSchedule = old, oldGet })
	getSchedule = func(int) (db.Schedule, error) { return db.Schedule{}, sql.ErrNoRows }
	var got db.NodePatch
	patchNode = func(id string, p db.NodePatch) error {
		if id == "missing" {
			return sql.ErrNoRows
		}
		got = p
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", HandleNodePolicy)
	do := func(id, body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/nodes/"+id+"/policy", strings.NewReader(body)))
		return rr.Code
	}
	if c := do("n1", `{"auto_reboot":false,"excluded":true,"slot":999}`); c != http.StatusNoContent || *got.AutoReboot || !*got.Excluded || *got.Slot != 999 {
		t.Errorf("save: %d %+v", c, got)
	}
	// Only the named fields change.
	if c := do("n1", `{"excluded":false}`); c != http.StatusNoContent || got.AutoReboot != nil || got.Slot != nil || *got.Excluded {
		t.Errorf("partial: %d %+v", c, got)
	}
	if c := do("n1", `{"slot":-1}`); c != http.StatusBadRequest {
		t.Errorf("negative slot: %d", c)
	}
	if c := do("missing", `{"slot":1}`); c != http.StatusNotFound {
		t.Errorf("unknown node: %d", c)
	}
}

func TestHandleJobsAndJob(t *testing.T) {
	oldList, oldGet := listJobs, getJob
	t.Cleanup(func() { listJobs, getJob = oldList, oldGet })
	var gotNode string
	var gotLimit int
	listJobs = func(node string, limit int) ([]db.Job, error) { gotNode, gotLimit = node, limit; return nil, nil }
	getJob = func(id string) (db.Job, error) {
		if id == "j1" {
			return db.Job{ID: "j1", Output: "apt output"}, nil
		}
		return db.Job{}, sql.ErrNoRows
	}
	rr := httptest.NewRecorder()
	HandleJobs(rr, httptest.NewRequest(http.MethodGet, "/api/v1/jobs?node=n1&limit=9999", nil))
	if rr.Body.String() != "[]\n" || gotNode != "n1" || gotLimit != 100 {
		t.Errorf("jobs: %q node=%s limit=%d", rr.Body.String(), gotNode, gotLimit)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/jobs/{id}", HandleJob)
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/j1", nil))
	if !strings.Contains(rr.Body.String(), "apt output") {
		t.Errorf("job: %s", rr.Body.String())
	}
	rr = httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/nope", nil))
	if rr.Code != http.StatusNotFound {
		t.Errorf("missing job: %d", rr.Code)
	}
	// A running job answers ?offset= with the output added since then.
	getJob = func(string) (db.Job, error) { return db.Job{ID: "j1", State: "sent", Output: "aä-new"}, nil }
	for query, want := range map[string]string{
		"?offset=3":  `"output":"-new","reboot_needed":null,"containers_updated":0`,
		"?offset=2":  `"output":"aä-new"`, // inside a character: everything
		"?offset=99": `"output":"aä-new"`,
		"":           `"output_from":0,"output_offset":7`,
	} {
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/j1"+query, nil))
		if !strings.Contains(rr.Body.String(), want) {
			t.Errorf("job%s: %s", query, rr.Body.String())
		}
	}
}

func TestWindowStatusAndRun(t *testing.T) {
	rr := httptest.NewRecorder()
	HandleWindowStatus(rr, httptest.NewRequest(http.MethodGet, "/api/v1/window", nil))
	if !strings.Contains(rr.Body.String(), `"running":false`) {
		t.Errorf("window: %s", rr.Body.String())
	}
	rr = httptest.NewRecorder()
	HandleWindowRun(rr, httptest.NewRequest(http.MethodPost, "/api/v1/window/run", nil))
	first := rr.Code
	rr = httptest.NewRecorder()
	HandleWindowRun(rr, httptest.NewRequest(http.MethodPost, "/api/v1/window/run", nil))
	if first != http.StatusAccepted || rr.Code != http.StatusConflict {
		t.Errorf("run now: %d then %d (the same window is queued once)", first, rr.Code)
	}
	if q := windowStatus().Queue; len(q) != 1 || q[0].Name != "all hosts" {
		t.Errorf("queue %+v", q)
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/v1/window/queue/{n}", HandleWindowCancel)
	for _, want := range []int{http.StatusNoContent, http.StatusNotFound} {
		rr = httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/v1/window/queue/0", nil))
		if rr.Code != want {
			t.Errorf("cancel: %d want %d", rr.Code, want)
		}
	}
}

func TestHandleAgentDownload(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(dir+"/rpatch-agent-linux-amd64.manifest.sig", []byte("sig"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(dir+"/rpatch-agent-linux-amd64", []byte("ELF"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("AGENT_DIR", dir)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /download/{file}", HandleAgentDownload)
	for path, want := range map[string]int{
		"/download/rpatch-agent-linux-amd64":              http.StatusOK,
		"/download/rpatch-agent-linux-arm64":              http.StatusNotFound, // not built
		"/download/agent.manifest":                        http.StatusNotFound,
		"/download/rpatch-agent-linux-amd64.manifest.sig": http.StatusOK,
		"/download/..%2Fsecret":                           http.StatusNotFound,
	} {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, path, nil))
		if rr.Code != want {
			t.Errorf("%s: %d want %d", path, rr.Code, want)
		}
	}
}

func TestHandleNodePolicyDisplayName(t *testing.T) {
	old := patchNode
	t.Cleanup(func() { patchNode = old })
	var name *string
	var last db.NodePatch
	patchNode = func(_ string, p db.NodePatch) error { name, last = p.DisplayName, p; return nil }
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", HandleNodePolicy)
	do := func(body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/nodes/n1/policy", strings.NewReader(body)))
		return rr.Code
	}
	if c := do(`{"slot":1}`); c != http.StatusNoContent || name != nil {
		t.Fatalf("policy without name changed the name: %d %v", c, name)
	}
	if c := do(`{"slot":1,"display_name":"  Mail server  "}`); c != http.StatusNoContent || name == nil || *name != "Mail server" {
		t.Fatalf("name: %d %v", c, name)
	}
	if c := do(`{"display_name":"Renamed"}`); c != http.StatusNoContent || *name != "Renamed" || last.Slot != nil || last.AutoReboot != nil || last.Excluded != nil {
		t.Fatalf("a rename changed the policy: %d %+v", c, last)
	}
	if c := do(`{"slot":1,"display_name":"bad\u0007"}`); c != http.StatusBadRequest {
		t.Fatalf("control character accepted: %d", c)
	}
	if c := do(`{"slot":1,"display_name":"` + strings.Repeat("x", 101) + `"}`); c != http.StatusBadRequest {
		t.Fatalf("long name accepted: %d", c)
	}
}

func TestHandleWindowPause(t *testing.T) {
	old := setPaused
	t.Cleanup(func() { setPaused = old })
	var got []bool
	setPaused = func(p bool) error { got = append(got, p); return nil }
	for body, want := range map[string]int{`{"paused":true}`: http.StatusNoContent, `{"paused":false}`: http.StatusNoContent, `{}`: http.StatusBadRequest, `x`: http.StatusBadRequest} {
		rr := httptest.NewRecorder()
		HandleWindowPause(rr, httptest.NewRequest(http.MethodPost, "/api/v1/window/pause", strings.NewReader(body)))
		if rr.Code != want {
			t.Errorf("%s: %d want %d", body, rr.Code, want)
		}
	}
	if len(got) != 2 {
		t.Fatalf("pause calls: %v", got)
	}
}

func TestHandleAgentUpdate(t *testing.T) {
	old := startRollout
	t.Cleanup(func() { startRollout = old })
	busy := false
	startRollout = func(context.Context) error {
		if busy {
			return patching.ErrRolloutBusy
		}
		busy = true
		return nil
	}
	for _, want := range []int{http.StatusAccepted, http.StatusConflict} {
		rr := httptest.NewRecorder()
		HandleAgentUpdate(rr, httptest.NewRequest(http.MethodPost, "/api/v1/agents/update", nil))
		if rr.Code != want {
			t.Fatalf("start: %d want %d", rr.Code, want)
		}
	}
	rr := httptest.NewRecorder()
	HandleAgentUpdate(rr, httptest.NewRequest(http.MethodGet, "/api/v1/agents/update", nil))
	var st patching.RolloutStatus
	if rr.Code != http.StatusOK || json.Unmarshal(rr.Body.Bytes(), &st) != nil {
		t.Fatalf("status: %d %s", rr.Code, rr.Body)
	}
}

func TestFleetStatsOutdatedAgents(t *testing.T) {
	oldVer, oldOnline := patching.AgentVersion, isOnline
	t.Cleanup(func() { patching.AgentVersion, isOnline = oldVer, oldOnline })
	isOnline = func(string) bool { return true }
	nodes := []db.Node{
		{ID: "a", AgentVersion: "1.0.0"},
		{ID: "b", AgentVersion: "1.1.0"},
		{ID: "c", AgentVersion: ""},
	}
	patching.AgentVersion = "dev"
	if st := fleetStats(nodes); st.Outdated != 0 {
		t.Fatalf("dev server counted outdated agents: %+v", st)
	}
	patching.AgentVersion = ""
	if st := fleetStats(nodes); st.Outdated != 0 {
		t.Fatalf("empty server version counted outdated agents: %+v", st)
	}
	patching.AgentVersion = "1.1.0"
	if st := fleetStats(nodes); st.Outdated != 1 {
		t.Fatalf("release server outdated=%d want 1", st.Outdated)
	}
}

func TestHandleJobDBError(t *testing.T) {
	oldGet := getJob
	t.Cleanup(func() { getJob = oldGet })
	getJob = func(string) (db.Job, error) { return db.Job{}, sql.ErrConnDone }
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/jobs/{id}", HandleJob)
	rr := httptest.NewRecorder()
	mux.ServeHTTP(rr, httptest.NewRequest(http.MethodGet, "/api/v1/jobs/j1", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("DB error code=%d want 500", rr.Code)
	}
}
