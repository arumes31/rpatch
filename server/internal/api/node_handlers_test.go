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
	oldSet, oldDispatch := setContainerExcluded, dispatchContainer
	t.Cleanup(func() { setContainerExcluded, dispatchContainer = oldSet, oldDispatch })
	var got string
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
	oldGet, oldOpen, oldRevoke, oldDisc, oldOff, oldDel := getNode, openJob, revokeEnrollment, disconnectNode, markNodeOffline, deleteNode
	t.Cleanup(func() {
		getNode, openJob, revokeEnrollment, disconnectNode, markNodeOffline, deleteNode = oldGet, oldOpen, oldRevoke, oldDisc, oldOff, oldDel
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
	revokeEnrollment = func(string) error { steps = append(steps, "revoke"); return nil }
	disconnectNode = func(string) bool { steps = append(steps, "disconnect"); return true }
	markNodeOffline = func(string) error { return nil }
	deleteNode = func(id string) error {
		steps = append(steps, "delete")
		if id == "race" {
			return db.ErrNodeBusy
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
	if c, _ := do("n1"); c != http.StatusNoContent || strings.Join(steps, ",") != "revoke,disconnect,delete" {
		t.Fatalf("delete: %d %v", c, steps)
	}
	steps = nil
	if c, body := do("busy"); c != http.StatusConflict || !strings.Contains(body, "j9") || steps != nil {
		t.Fatalf("busy host: %d %s %v (nothing may be revoked)", c, body, steps)
	}
	if c, _ := do("missing"); c != http.StatusNotFound {
		t.Fatalf("missing: %d", c)
	}
	if c, _ := do("race"); c != http.StatusConflict {
		t.Fatalf("job opened meanwhile: %d", c)
	}
	revokeEnrollment = func(string) error { return errors.New("down") }
	if c, _ := do("n1"); c != http.StatusInternalServerError {
		t.Fatalf("revoke failure: %d", c)
	}
}
