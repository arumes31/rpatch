package api

import (
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/db"
)

func scheduleMux() *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /api/v1/schedules", HandleSchedules)
	mux.HandleFunc("PUT /api/v1/schedules/{id}", HandleSchedule)
	mux.HandleFunc("DELETE /api/v1/schedules/{id}", HandleSchedule)
	mux.HandleFunc("PUT /api/v1/schedules/{id}/order", HandleScheduleOrder)
	mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", HandleNodePolicy)
	return mux
}

func TestScheduleHandlers(t *testing.T) {
	oldCreate, oldSave, oldDelete, oldOrder := createSchedule, saveSchedule, deleteSchedule, setScheduleOrder
	t.Cleanup(func() {
		createSchedule, saveSchedule, deleteSchedule, setScheduleOrder = oldCreate, oldSave, oldDelete, oldOrder
	})
	createSchedule = func(s db.Schedule) (int, error) {
		if s.Name == "Taken" {
			return 0, db.ErrDuplicateName
		}
		return 2, nil
	}
	saveSchedule = func(s db.Schedule) error {
		if s.ID == 9 {
			return sql.ErrNoRows
		}
		return nil
	}
	deleted := 0
	deleteSchedule = func(id int) error { deleted = id; return nil }
	var order []string
	setScheduleOrder = func(id int, nodes []string) error {
		if id == 9 {
			return sql.ErrNoRows
		}
		order = nodes
		return nil
	}
	mux := scheduleMux()
	do := func(method, path, body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rr.Code
	}
	win := `"window_start":"20:00","window_end":"21:00","timezone":"UTC","enabled":true`
	for _, tc := range []struct {
		method, path, body string
		want               int
	}{
		{"POST", "/api/v1/schedules", `{"name":"Evening",` + win + `}`, http.StatusCreated},
		{"POST", "/api/v1/schedules", `{"name":"  ",` + win + `}`, http.StatusBadRequest},
		{"POST", "/api/v1/schedules", `{"name":"Taken",` + win + `}`, http.StatusConflict},
		{"POST", "/api/v1/schedules", `{"name":"Bad","window_start":"21:00","window_end":"21:00","timezone":"UTC"}`, http.StatusBadRequest},
		{"POST", "/api/v1/schedules", `{"name":"TooShort","window_start":"03:00","window_end":"03:10","timezone":"UTC"}`, http.StatusBadRequest},
		{"POST", "/api/v1/schedules", `{"name":"LocalTZ","window_start":"03:00","window_end":"04:00","timezone":"Local"}`, http.StatusBadRequest},
		{"PUT", "/api/v1/schedules/2", `{"name":"Renamed",` + win + `}`, http.StatusNoContent},
		{"PUT", "/api/v1/schedules/9", `{` + win + `}`, http.StatusNotFound},
		{"PUT", "/api/v1/schedules/x", `{` + win + `}`, http.StatusNotFound},
		{"DELETE", "/api/v1/schedules/1", ``, http.StatusBadRequest},
		{"DELETE", "/api/v1/schedules/2", ``, http.StatusNoContent},
		{"PUT", "/api/v1/schedules/2/order", `{"nodes":["b","a"]}`, http.StatusNoContent},
		{"PUT", "/api/v1/schedules/2/order", `{"nodes":["a","a"]}`, http.StatusBadRequest},
		{"PUT", "/api/v1/schedules/2/order", `{"nodes":[]}`, http.StatusBadRequest},
		{"PUT", "/api/v1/schedules/9/order", `{"nodes":["a"]}`, http.StatusNotFound},
	} {
		if got := do(tc.method, tc.path, tc.body); got != tc.want {
			t.Errorf("%s %s %s: %d want %d", tc.method, tc.path, tc.body, got, tc.want)
		}
	}
	if deleted != 2 || strings.Join(order, ",") != "b,a" {
		t.Fatalf("deleted %d order %v", deleted, order)
	}
}

func TestNodePolicyScheduleOnly(t *testing.T) {
	oldPatch, oldGet := patchNode, getSchedule
	t.Cleanup(func() { patchNode, getSchedule = oldPatch, oldGet })
	getSchedule = func(id int) (db.Schedule, error) {
		if id != 2 {
			return db.Schedule{}, sql.ErrNoRows
		}
		return db.Schedule{ID: 2, Kind: db.KindHosts}, nil
	}
	moved, policyCalls := 0, 0
	patchNode = func(_ string, p db.NodePatch) error {
		if p.ScheduleID == nil {
			policyCalls++
			return nil
		}
		if *p.ScheduleID != 2 {
			return sql.ErrNoRows
		}
		if p.AutoReboot != nil || p.Slot != nil || p.Excluded != nil {
			policyCalls++
		}
		moved = *p.ScheduleID
		return nil
	}
	mux := scheduleMux()
	do := func(body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, "/api/v1/nodes/n1/policy", strings.NewReader(body)))
		return rr.Code
	}
	if c := do(`{"schedule_id":2}`); c != http.StatusNoContent || moved != 2 || policyCalls != 0 {
		t.Fatalf("schedule only: %d moved %d policy calls %d", c, moved, policyCalls)
	}
	if c := do(`{"schedule_id":5}`); c != http.StatusBadRequest {
		t.Fatalf("unknown schedule: %d", c)
	}
	moved = 0
	if c := do(`{"auto_reboot":true,"slot":3}`); c != http.StatusNoContent || moved != 0 || policyCalls != 1 {
		t.Fatalf("policy without schedule moved the host: %d %d", c, moved)
	}
}

func TestContainerSettingsAndPolicy(t *testing.T) {
	oldSave, oldPatch, oldGet := saveContainerSettings, patchNode, getSchedule
	t.Cleanup(func() { saveContainerSettings, patchNode, getSchedule = oldSave, oldPatch, oldGet })
	getSchedule = func(id int) (db.Schedule, error) {
		switch id {
		case 4:
			return db.Schedule{ID: 4, Kind: db.KindContainers}, nil
		case 5:
			return db.Schedule{ID: 5, Kind: db.KindHosts}, nil
		}
		return db.Schedule{}, sql.ErrNoRows
	}
	var saved *db.ContainerSettings
	saveContainerSettings = func(c db.ContainerSettings) error { saved = &c; return nil }
	policyCalls := 0
	var mode string
	var sched *int
	patchNode = func(_ string, p db.NodePatch) error {
		if p.AutoReboot != nil || p.Slot != nil || p.Excluded != nil || p.ContainerMode == nil {
			policyCalls++
		}
		if p.ContainerScheduleID != nil && *p.ContainerScheduleID != 4 {
			return sql.ErrNoRows // unknown, or a host schedule
		}
		mode, sched = *p.ContainerMode, p.ContainerScheduleID
		return nil
	}
	put := func(h http.HandlerFunc, path, body string) int {
		rr := httptest.NewRecorder()
		mux := http.NewServeMux()
		mux.HandleFunc("PUT /api/v1/nodes/{id}/policy", HandleNodePolicy)
		mux.HandleFunc("PUT /api/v1/containers/settings", h)
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodPut, path, strings.NewReader(body)))
		return rr.Code
	}
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"cleanup":true,"include_stopped":false,"stop_timeout":120}`); c != http.StatusNoContent || saved == nil || saved.StopTimeout != 120 || saved.IncludeStopped || saved.KeepImages != 1 {
		t.Fatalf("settings: %d %+v", c, saved)
	}
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"stop_timeout":0}`); c != http.StatusBadRequest {
		t.Fatalf("zero stop timeout: %d", c)
	}
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"keep_images":3,"stop_timeout":60}`); c != http.StatusNoContent || saved.KeepImages != 3 {
		t.Fatalf("keep 3: %d %+v", c, saved)
	}
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"keep_images":6,"stop_timeout":60}`); c != http.StatusBadRequest {
		t.Fatalf("keep 6: %d", c)
	}
	for _, tc := range []struct {
		body string
		want int
	}{
		{`{"container_mode":"check"}`, http.StatusNoContent},
		{`{"container_mode":"schedule"}`, http.StatusBadRequest},
		{`{"container_mode":"bogus"}`, http.StatusBadRequest},
		{`{"container_schedule_id":4}`, http.StatusBadRequest},
		{`{"container_mode":"schedule","container_schedule_id":9}`, http.StatusBadRequest},
		{`{"container_mode":"schedule","container_schedule_id":5}`, http.StatusBadRequest}, // a host schedule
		{`{"container_mode":"schedule","container_schedule_id":4}`, http.StatusNoContent},  // last: the asserted state
	} {
		if c := put(HandleContainerSettings, "/api/v1/nodes/n1/policy", tc.body); c != tc.want {
			t.Errorf("%s: %d want %d", tc.body, c, tc.want)
		}
	}
	if policyCalls != 0 {
		t.Fatalf("a container-only body changed the host policy %d times", policyCalls)
	}
	if mode != "schedule" || sched == nil || *sched != 4 {
		t.Fatalf("container policy: %s %v", mode, sched)
	}
}

func TestHandleSchedulesListAndSettingsGet(t *testing.T) {
	oldList, oldNodes, oldGetCS, oldGet := listSchedules, listNodes, getContainerSettings, getSchedule
	t.Cleanup(func() {
		listSchedules, listNodes, getContainerSettings, getSchedule = oldList, oldNodes, oldGetCS, oldGet
	})
	listSchedules = func() ([]db.Schedule, error) {
		return []db.Schedule{
			{ID: 1, Name: "Default", Kind: db.KindHosts, WindowStart: "03:00", WindowEnd: "05:30", Timezone: "UTC", Enabled: true},
			{ID: 2, Name: "C", Kind: db.KindContainers, WindowStart: "04:00", WindowEnd: "05:00", Timezone: "UTC"},
		}, nil
	}
	two := 2
	listNodes = func() ([]db.Node, error) {
		return []db.Node{{ID: "a", ScheduleID: 1}, {ID: "b", ScheduleID: 1, ContainerMode: "schedule", ContainerScheduleID: &two}}, nil
	}
	rr := httptest.NewRecorder()
	HandleSchedules(rr, httptest.NewRequest(http.MethodGet, "/api/v1/schedules", nil))
	var got []ScheduleView
	if err := json.NewDecoder(rr.Body).Decode(&got); err != nil || len(got) != 2 || got[0].Hosts != 2 || got[1].Hosts != 1 || got[0].NextRun == "" || got[1].NextRun != "" {
		t.Fatalf("list: %d %+v %v", rr.Code, got, err)
	}
	listSchedules = func() ([]db.Schedule, error) { return nil, errors.New("down") }
	rr = httptest.NewRecorder()
	HandleSchedules(rr, httptest.NewRequest(http.MethodGet, "/api/v1/schedules", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("list error: %d", rr.Code)
	}

	getContainerSettings = func() (db.ContainerSettings, error) {
		return db.ContainerSettings{KeepImages: 1, StopTimeout: 300}, nil
	}
	rr = httptest.NewRecorder()
	HandleContainerSettings(rr, httptest.NewRequest(http.MethodGet, "/api/v1/containers/settings", nil))
	if rr.Code != http.StatusOK || !strings.Contains(rr.Body.String(), `"stop_timeout":300`) {
		t.Fatalf("settings get: %d %s", rr.Code, rr.Body)
	}
	getContainerSettings = func() (db.ContainerSettings, error) { return db.ContainerSettings{}, errors.New("down") }
	rr = httptest.NewRecorder()
	HandleContainerSettings(rr, httptest.NewRequest(http.MethodGet, "/api/v1/containers/settings", nil))
	if rr.Code != http.StatusInternalServerError {
		t.Fatalf("settings get error: %d", rr.Code)
	}

	getSchedule = func(id int) (db.Schedule, error) {
		if id == 2 {
			return db.Schedule{ID: 2}, nil
		}
		return db.Schedule{}, sql.ErrNoRows
	}
	for q, want := range map[string]int{"?schedule=x": http.StatusBadRequest, "?schedule=9": http.StatusNotFound} {
		rr = httptest.NewRecorder()
		HandleWindowRun(rr, httptest.NewRequest(http.MethodPost, "/api/v1/window/run"+q, nil))
		if rr.Code != want {
			t.Errorf("window run %s: %d want %d", q, rr.Code, want)
		}
	}
}

func TestCheckRing(t *testing.T) {
	old := listSchedules
	t.Cleanup(func() { listSchedules = old })
	one, two, three := 1, 2, 3
	listSchedules = func() ([]db.Schedule, error) {
		return []db.Schedule{{ID: 1, Kind: db.KindHosts}, {ID: 2, Kind: db.KindHosts, AfterScheduleID: &one},
			{ID: 3, Kind: db.KindContainers}}, nil
	}
	for _, tc := range []struct {
		id    int
		s     db.Schedule
		valid bool
	}{
		{0, db.Schedule{Kind: db.KindHosts}, true},
		{0, db.Schedule{Kind: db.KindHosts, AfterScheduleID: &two}, true},
		{1, db.Schedule{Kind: db.KindHosts, AfterScheduleID: &two}, false},      // 1 -> 2 -> 1
		{2, db.Schedule{Kind: db.KindHosts, AfterScheduleID: &two}, false},      // itself
		{0, db.Schedule{Kind: db.KindHosts, AfterScheduleID: &three}, false},    // container predecessor
		{0, db.Schedule{Kind: db.KindContainers, AfterScheduleID: &one}, false}, // container schedule
	} {
		if got, err := checkRing(tc.id, tc.s); err != nil || (got == "") != tc.valid {
			t.Errorf("checkRing(%d, %+v) = %q %v", tc.id, tc.s, got, err)
		}
	}
}

func TestHandleDailyCheck(t *testing.T) {
	oldGet, oldSave := getDailyCheck, saveDailyCheck
	t.Cleanup(func() { getDailyCheck, saveDailyCheck = oldGet, oldSave })
	var saved db.DailyCheck
	getDailyCheck = func() (db.DailyCheck, error) { return db.DailyCheck{Enabled: true, Time: "12:00"}, nil }
	saveDailyCheck = func(d db.DailyCheck) error { saved = d; return nil }
	rr := httptest.NewRecorder()
	HandleDailyCheck(rr, httptest.NewRequest(http.MethodGet, "/api/v1/daily-check", nil))
	if !strings.Contains(rr.Body.String(), `"time":"12:00"`) {
		t.Fatalf("get: %s", rr.Body)
	}
	for body, want := range map[string]int{`{"enabled":false,"time":"06:30"}`: http.StatusNoContent, `{"time":"25:00"}`: http.StatusBadRequest} {
		rr = httptest.NewRecorder()
		HandleDailyCheck(rr, httptest.NewRequest(http.MethodPut, "/api/v1/daily-check", strings.NewReader(body)))
		if rr.Code != want {
			t.Errorf("%s: %d", body, rr.Code)
		}
	}
	if saved.Time != "06:30" || saved.Enabled {
		t.Fatalf("saved %+v", saved)
	}
}
