package api

import (
	"database/sql"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/arumes31/rpatch/server/internal/db"
	"github.com/arumes31/rpatch/server/internal/patching"
)

func TestContainerExclusionAndUpdate(t *testing.T) {
	oldSet, oldDispatch, oldGet := setContainerExcluded, dispatchContainer, getNode
	t.Cleanup(func() { setContainerExcluded, dispatchContainer, getNode = oldSet, oldDispatch, oldGet })
	var got string
	getNode = func(id string) (db.Node, error) {
		if id == "missing" {
			return db.Node{}, sql.ErrNoRows
		}
		return db.Node{ID: id, Metrics: []byte(`{"docker":{"list":[{"name":"web.1"},{"name":"web"}]}}`)}, nil
	}
	setContainerExcluded = func(node, name string, excluded bool) error {
		if node == "missing" {
			return sql.ErrNoRows
		}
		got = node + "/" + name + "/" + map[bool]string{true: "x", false: "-"}[excluded]
		return nil
	}
	dispatchContainer = func(node, name, trigger string) (string, error) {
		if node == "busy" {
			return "j0", patching.ErrBusy
		}
		got = node + "/" + name + "/" + trigger
		return "j1", nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("PUT /api/v1/nodes/{id}/containers/{name}", HandleContainerExclusion)
	mux.HandleFunc("POST /api/v1/nodes/{id}/containers/{name}/update", HandleContainerUpdate)
	do := func(method, path, body string) int {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rr.Code
	}
	for _, tc := range []struct {
		method, path, body string
		want               int
		got                string
	}{
		{"PUT", "/api/v1/nodes/n1/containers/web.1", `{"excluded":true}`, http.StatusNoContent, "n1/web.1/x"},
		{"PUT", "/api/v1/nodes/n1/containers/web", `{"excluded":false}`, http.StatusNoContent, "n1/web/-"},
		{"PUT", "/api/v1/nodes/n1/containers/web", `{}`, http.StatusBadRequest, ""},
		{"PUT", "/api/v1/nodes/n1/containers/-web", `{"excluded":true}`, http.StatusBadRequest, ""},
		{"PUT", "/api/v1/nodes/n1/containers/a=b", `{"excluded":true}`, http.StatusBadRequest, ""},
		{"PUT", "/api/v1/nodes/missing/containers/web", `{"excluded":true}`, http.StatusNotFound, ""},
		{"PUT", "/api/v1/nodes/n1/containers/unlisted", `{"excluded":true}`, http.StatusConflict, ""},
		{"PUT", "/api/v1/nodes/n1/containers/unlisted", `{"excluded":false}`, http.StatusNoContent, "n1/unlisted/-"},
		{"POST", "/api/v1/nodes/n1/containers/web/update", ``, http.StatusAccepted, "n1/web/manual"},
		{"POST", "/api/v1/nodes/busy/containers/web/update", ``, http.StatusConflict, ""},
		{"POST", "/api/v1/nodes/n1/containers/a%3Db/update", ``, http.StatusBadRequest, ""},
	} {
		got = ""
		if c := do(tc.method, tc.path, tc.body); c != tc.want || got != tc.got {
			t.Errorf("%s %s %s: %d %q, want %d %q", tc.method, tc.path, tc.body, c, got, tc.want, tc.got)
		}
	}
}

func TestHandleDeleteNode(t *testing.T) {
	oldGet, oldOpen, oldDisc, oldDel := getNode, openJob, disconnectNode, deleteNode
	t.Cleanup(func() {
		getNode, openJob, disconnectNode, deleteNode = oldGet, oldOpen, oldDisc, oldDel
	})
	var steps []string
	getNode = func(id string) (db.Node, error) {
		if id == "missing" {
			return db.Node{}, sql.ErrNoRows
		}
		return db.Node{ID: id}, nil
	}
	openJob = func(id string) (string, error) {
		if id == "busy" {
			return "j9", nil
		}
		return "", nil
	}
	disconnectNode = func(string) bool { steps = append(steps, "disconnect"); return true }
	deleteNode = func(id string) error {
		steps = append(steps, "delete")
		switch id {
		case "race":
			return db.ErrNodeBusy
		case "down":
			return errors.New("down")
		}
		return nil
	}
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/v1/nodes/{id}", HandleDeleteNode)
	do := func(id string) (int, string) {
		rr := httptest.NewRecorder()
		mux.ServeHTTP(rr, httptest.NewRequest(http.MethodDelete, "/api/v1/nodes/"+id, nil))
		return rr.Code, rr.Body.String()
	}
	if c, _ := do("n1"); c != http.StatusNoContent || strings.Join(steps, ",") != "delete,disconnect" {
		t.Fatalf("delete: %d %v", c, steps)
	}
	steps = nil
	if c, body := do("busy"); c != http.StatusConflict || !strings.Contains(body, "j9") || steps != nil {
		t.Fatalf("busy host: %d %s %v (nothing may be revoked)", c, body, steps)
	}
	if c, _ := do("missing"); c != http.StatusNotFound {
		t.Fatalf("missing: %d", c)
	}
	steps = nil
	if c, _ := do("race"); c != http.StatusConflict || strings.Join(steps, ",") != "delete" {
		t.Fatalf("job opened meanwhile: %d %v (the agent must stay connected)", c, steps)
	}
	if c, _ := do("down"); c != http.StatusInternalServerError {
		t.Fatalf("delete failure: %d", c)
	}
}
