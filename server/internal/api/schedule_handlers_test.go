package api

import (
	"database/sql"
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
		{"POST", "/api/v1/schedules", `{"name":"Bad","window_start":"21:00","window_end":"20:00","timezone":"UTC"}`, http.StatusBadRequest},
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
	oldPolicy, oldGet, oldSet := setNodePolicy, getSchedule, setNodeSchedule
	t.Cleanup(func() { setNodePolicy, getSchedule, setNodeSchedule = oldPolicy, oldGet, oldSet })
	policyCalls := 0
	setNodePolicy = func(string, bool, bool, int) error { policyCalls++; return nil }
	getSchedule = func(id int) (db.Schedule, error) {
		if id != 2 {
			return db.Schedule{}, sql.ErrNoRows
		}
		return db.Schedule{ID: 2}, nil
	}
	moved := 0
	setNodeSchedule = func(_ string, id int) error {
		if id != 2 {
			return sql.ErrNoRows
		}
		moved = id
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
	oldSave, oldPolicy, oldCP, oldGet := saveContainerSettings, setNodePolicy, setContainerPolicy, getSchedule
	t.Cleanup(func() { saveContainerSettings, setNodePolicy, setContainerPolicy, getSchedule = oldSave, oldPolicy, oldCP, oldGet })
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
	setNodePolicy = func(string, bool, bool, int) error { policyCalls++; return nil }
	var mode string
	var sched *int
	setContainerPolicy = func(_ string, m string, s *int) error {
		if s != nil && *s == 9 {
			return sql.ErrNoRows
		}
		mode, sched = m, s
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
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"cleanup":true,"include_stopped":false,"stop_timeout":120}`); c != http.StatusNoContent || saved == nil || saved.StopTimeout != 120 || saved.IncludeStopped {
		t.Fatalf("settings: %d %+v", c, saved)
	}
	if c := put(HandleContainerSettings, "/api/v1/containers/settings", `{"stop_timeout":0}`); c != http.StatusBadRequest {
		t.Fatalf("zero stop timeout: %d", c)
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
		{`{"container_mode":"schedule","container_schedule_id":4}`, http.StatusNoContent}, // last: the asserted state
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
