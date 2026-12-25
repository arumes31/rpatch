package containers

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// fakeDocker is an in-memory Docker Engine with the endpoints the engine uses.
type fakeDocker struct {
	mu         sync.Mutex
	containers map[string]*container // by ID
	images     map[string]image      // by ID
	tags       map[string]string     // ref -> image ID
	remote     map[string]string     // ref -> image ID a pull yields
	failStart  map[string]bool       // image IDs whose containers exit at once
	loop       map[string]bool       // image IDs whose containers crash-loop
	created    []map[string]any      // create bodies
	calls      []string
	next       int
}

func newFake() *fakeDocker {
	return &fakeDocker{containers: map[string]*container{}, images: map[string]image{}, tags: map[string]string{},
		remote: map[string]string{}, failStart: map[string]bool{}, loop: map[string]bool{}}
}

func (f *fakeDocker) addImage(id, ref string, cfg map[string]any, registry bool) {
	im := image{ID: id, Config: cfg}
	if registry {
		im.RepoDigests = []string{strings.Split(ref, ":")[0] + "@sha256:" + strings.Repeat("a", 64)}
	}
	f.images[id] = im
	if ref != "" {
		f.tags[ref] = id
	}
}

func (f *fakeDocker) addContainer(id, name, ref string, running bool, cfg, hc map[string]any, nets map[string]map[string]any) *container {
	ct := &container{ID: id, Name: "/" + name, Image: f.tags[ref], Config: cfg, HostConfig: hc}
	ct.Config["Image"] = ref
	ct.State.Running = running
	ct.State.Status = map[bool]string{true: "running", false: "exited"}[running]
	ct.NetworkSettings.Networks = nets
	f.containers[id] = ct
	return ct
}

func (f *fakeDocker) byName(name string) *container {
	for _, c := range f.containers {
		if c.name() == name {
			return c
		}
	}
	return nil
}

func (f *fakeDocker) find(idOrName string) *container {
	if c, ok := f.containers[idOrName]; ok {
		return c
	}
	return f.byName(idOrName)
}

func (f *fakeDocker) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	defer f.mu.Unlock()
	p := r.URL.Path
	call := r.Method + " " + p
	if r.URL.RawQuery != "" {
		call += "?" + r.URL.RawQuery
	}
	f.calls = append(f.calls, call)
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": msg})
	}
	seg := strings.Split(strings.Trim(p, "/"), "/")
	switch {
	case r.Method == "GET" && p == "/containers/json":
		var out []map[string]any
		for id, c := range f.containers {
			labels, _ := c.Config["Labels"].(map[string]any)
			out = append(out, map[string]any{"Id": id, "Names": []string{c.Name}, "Image": c.ref(), "ImageID": c.Image,
				"State": map[bool]string{true: "running", false: "exited"}[c.State.Running], "Labels": labels})
		}
		_ = json.NewEncoder(w).Encode(out)
	case r.Method == "GET" && seg[0] == "containers" && len(seg) == 3 && seg[2] == "json":
		c := f.find(seg[1])
		if c == nil {
			fail(404, "no such container")
			return
		}
		_ = json.NewEncoder(w).Encode(c)
	case r.Method == "POST" && p == "/images/create":
		ref := r.URL.Query().Get("fromImage")
		id, ok := f.remote[ref]
		if !ok {
			if strings.HasPrefix(ref, "local") {
				fail(404, "pull access denied for local, repository does not exist")
				return
			}
			_, _ = fmt.Fprintln(w, `{"error":"pull access denied"}`)
			return
		}
		if _, ok := f.images[id]; !ok {
			f.addImage(id, ref, map[string]any{"Cmd": []any{"new"}}, true)
		}
		f.tags[ref] = id
		_, _ = fmt.Fprintln(w, `{"status":"Downloaded newer image"}`)
	case r.Method == "GET" && seg[0] == "images" && seg[len(seg)-1] == "json":
		ref := strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")
		id := ref
		if t, ok := f.tags[ref]; ok {
			id = t
		}
		im, ok := f.images[id]
		if !ok {
			fail(404, "no such image")
			return
		}
		_ = json.NewEncoder(w).Encode(im)
	case r.Method == "DELETE" && seg[0] == "images":
		id := strings.TrimPrefix(p, "/images/")
		for _, c := range f.containers {
			if c.Image == id {
				fail(409, "image is in use")
				return
			}
		}
		delete(f.images, id)
		w.WriteHeader(200)
	case r.Method == "POST" && seg[0] == "containers" && len(seg) == 3 && seg[2] == "stop":
		f.find(seg[1]).State.Running = false
		w.WriteHeader(204)
	case r.Method == "POST" && seg[0] == "containers" && len(seg) == 3 && seg[2] == "start":
		c := f.find(seg[1])
		c.State.Running = !f.failStart[c.Image]
		if !c.State.Running {
			c.State.ExitCode = 1
		}
		if f.loop[c.Image] {
			c.State.Status, c.RestartCount = "restarting", 2
		}
		w.WriteHeader(204)
	case r.Method == "POST" && seg[0] == "containers" && len(seg) == 3 && seg[2] == "rename":
		name := r.URL.Query().Get("name")
		if f.byName(name) != nil {
			fail(409, "name in use")
			return
		}
		f.find(seg[1]).Name = "/" + name
		w.WriteHeader(204)
	case r.Method == "POST" && p == "/containers/create":
		name := r.URL.Query().Get("name")
		if f.byName(name) != nil {
			fail(409, "name in use")
			return
		}
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.created = append(f.created, body)
		f.next++
		id := fmt.Sprintf("%064d", f.next)
		hc, _ := body["HostConfig"].(map[string]any)
		ct := &container{ID: id, Name: "/" + name, Image: f.tags[withTag(body["Image"].(string))], Config: body, HostConfig: hc}
		if ct.Image == "" {
			ct.Image = f.tags[body["Image"].(string)]
		}
		if _, ok := f.images[body["Image"].(string)]; ok {
			ct.Image = body["Image"].(string) // created from an image ID
		}
		ct.NetworkSettings.Networks = map[string]map[string]any{}
		if nc, ok := body["NetworkingConfig"].(map[string]any); ok {
			for n := range nc["EndpointsConfig"].(map[string]any) {
				ct.NetworkSettings.Networks[n] = map[string]any{}
			}
		}
		f.containers[id] = ct
		_ = json.NewEncoder(w).Encode(map[string]string{"Id": id})
	case r.Method == "POST" && seg[0] == "networks" && len(seg) == 3 && seg[2] == "connect":
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		name, _ := url.PathUnescape(seg[1])
		f.containers[body["Container"].(string)].NetworkSettings.Networks[name] = map[string]any{}
		w.WriteHeader(200)
	case r.Method == "DELETE" && seg[0] == "containers":
		delete(f.containers, f.find(seg[1]).ID)
		w.WriteHeader(204)
	default:
		fail(500, "unexpected "+r.Method+" "+p)
	}
}

func testClient(t *testing.T, f *fakeDocker) *client {
	t.Helper()
	srv := httptest.NewServer(f)
	t.Cleanup(srv.Close)
	oldVerify, oldMin, oldPoll := verifyTimeout, minRunTime, pollEvery
	t.Cleanup(func() { verifyTimeout, minRunTime, pollEvery = oldVerify, oldMin, oldPoll })
	verifyTimeout, minRunTime, pollEvery = 50*time.Millisecond, 0, 5*time.Millisecond
	oldFile := ImagesFile
	ImagesFile = filepath.Join(t.TempDir(), "replaced-images.json")
	t.Cleanup(func() { ImagesFile = oldFile })
	availMu.Lock()
	avail = map[string]string{}
	availMu.Unlock()
	return &client{http: srv.Client(), base: srv.URL}
}

var hexID = func(c byte) string { return strings.Repeat(string(c), 64) }

func TestUpdateRecreatesStaleContainers(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{"Cmd": []any{"nginx"}, "Env": []any{"PATH=/bin"}, "Labels": map[string]any{"maintainer": "x"}}, true)
	f.addImage("sha256:same", "redis:7", map[string]any{}, true)
	f.addImage("sha256:local", "myapp:dev", map[string]any{}, false)
	f.remote["nginx:1"] = "sha256:new"
	f.remote["redis:7"] = "sha256:same"
	web := f.addContainer(hexID('a'), "web", "nginx:1", true,
		map[string]any{"Hostname": hexID('a')[:12], "Cmd": []any{"nginx"}, "Env": []any{"PATH=/bin", "MODE=prod"},
			"Labels": map[string]any{"maintainer": "x", "com.docker.compose.project": "site"}},
		map[string]any{"NetworkMode": "site_default", "Binds": []any{"/srv/www:/usr/share/nginx/html:ro"}},
		map[string]map[string]any{"site_default": {"Aliases": []any{"web", hexID('a')[:12]}, "IPAddress": "172.20.0.5"}, "proxy": {}})
	web.Mounts = append(web.Mounts, struct {
		Type        string `json:"Type"`
		Name        string `json:"Name"`
		Destination string `json:"Destination"`
	}{"volume", hexID('9'), "/var/cache/nginx"})
	f.addContainer(hexID('b'), "cache", "redis:7", true, map[string]any{}, map[string]any{}, nil)
	f.addContainer(hexID('c'), "app", "myapp:dev", true, map[string]any{}, map[string]any{}, nil)
	f.addContainer(hexID('d'), "db", "nginx:1", true, map[string]any{"Labels": map[string]any{labelEnable: "false"}}, map[string]any{}, nil)
	f.addContainer(hexID('e'), "oneshot", "nginx:1", true, map[string]any{}, map[string]any{"AutoRemove": true}, nil)

	rep, err := run(context.Background(), testClient(t, f), Options{StopTimeout: 300 * time.Second})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Scanned != 3 || rep.Stale != 1 || rep.Updated != 1 || rep.Failed != 0 {
		t.Fatalf("report: %s", rep)
	}
	nw := f.byName("web")
	if nw == nil || nw.ID == hexID('a') || nw.Image != "sha256:new" || !nw.State.Running || f.containers[hexID('a')] != nil {
		t.Fatalf("web not replaced: %+v", nw)
	}
	body := f.created[0]
	if _, ok := body["Cmd"]; ok {
		t.Errorf("image default Cmd was frozen: %v", body["Cmd"])
	}
	if _, ok := body["Hostname"]; ok {
		t.Errorf("default hostname kept: %v", body["Hostname"])
	}
	if env := fmt.Sprint(body["Env"]); env != "[MODE=prod]" {
		t.Errorf("env: %s", env)
	}
	if l := body["Labels"].(map[string]any); l["maintainer"] != nil || l["com.docker.compose.project"] != "site" {
		t.Errorf("labels: %v", l)
	}
	hcBody := body["HostConfig"].(map[string]any)
	if b, m := fmt.Sprint(hcBody["Binds"]), fmt.Sprint(hcBody["Mounts"]); !strings.Contains(m, "Source:"+hexID('9')) || !strings.Contains(m, "Target:/var/cache/nginx") || !strings.Contains(b, "/srv/www") {
		t.Errorf("volumes not kept: binds %s mounts %s", b, m)
	}
	ep := body["NetworkingConfig"].(map[string]any)["EndpointsConfig"].(map[string]any)["site_default"].(map[string]any)
	if fmt.Sprint(ep["Aliases"]) != "[web]" || ep["IPAddress"] != nil {
		t.Errorf("endpoint: %v", ep)
	}
	if _, ok := nw.NetworkSettings.Networks["proxy"]; !ok {
		t.Error("second network not connected")
	}
	if _, ok := f.images["sha256:old"]; !ok {
		t.Error("cleanup removed an image the opted-out db container still uses")
	}
	if !strings.Contains(rep.String(), "skip db: opted out") || !strings.Contains(rep.String(), "built locally") || !strings.Contains(rep.String(), "skip oneshot: auto-remove") {
		t.Errorf("log: %s", rep)
	}
	if !strings.Contains(strings.Join(f.calls, ","), "/stop") {
		t.Error("old container was not stopped")
	}
}

func TestCheckOnlyChangesNothing(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	f.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	rep, err := run(context.Background(), testClient(t, f), Options{CheckOnly: true})
	if err != nil || rep.Stale != 1 || rep.Updated != 0 || !strings.Contains(rep.String(), "update available: web") {
		t.Fatalf("%v %s", err, rep)
	}
	if len(f.created) != 0 || f.containers[hexID('a')] == nil {
		t.Fatal("check-only changed containers")
	}
}

func TestFailedStartRestoresOldContainer(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	f.addImage("sha256:new", "", map[string]any{}, true)
	f.failStart["sha256:new"] = true
	f.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	if rep.Failed != 1 || rep.Updated != 0 || !strings.Contains(rep.String(), "restored the old container") {
		t.Fatalf("report: %s", rep)
	}
	old := f.containers[hexID('a')]
	if old == nil || old.name() != "web" || !old.State.Running || len(f.containers) != 1 {
		t.Fatalf("old container not restored: %+v (%d containers)", old, len(f.containers))
	}
	if _, ok := f.images["sha256:old"]; !ok {
		t.Fatal("old image removed after a failed update")
	}
}

func TestNetworkNamespaceChildIsReattached(t *testing.T) {
	f := newFake()
	f.addImage("sha256:vpn1", "gluetun:latest", map[string]any{}, true)
	f.addImage("sha256:app", "qbit:latest", map[string]any{}, true)
	f.remote["gluetun:latest"] = "sha256:vpn2"
	f.remote["qbit:latest"] = "sha256:app"
	f.addContainer(hexID('a'), "vpn", "gluetun:latest", true, map[string]any{}, map[string]any{"NetworkMode": "bridge"},
		map[string]map[string]any{"bridge": {}})
	f.addContainer(hexID('b'), "torrent", "qbit:latest", true, map[string]any{"Hostname": "vpnhost", "ExposedPorts": map[string]any{"80/tcp": map[string]any{}}},
		map[string]any{"NetworkMode": "container:" + hexID('a')}, nil)
	rep, err := run(context.Background(), testClient(t, f), Options{})
	if err != nil || rep.Updated != 1 || rep.Failed != 0 || !strings.Contains(rep.String(), "reattached torrent") {
		t.Fatalf("%v %s", err, rep)
	}
	vpn, child := f.byName("vpn"), f.byName("torrent")
	if child == nil || child.ID == hexID('b') || child.networkMode() != "container:"+vpn.ID {
		t.Fatalf("child not pointed at the new vpn container: %+v", child)
	}
	if _, ok := child.Config["Hostname"]; ok {
		t.Error("hostname must be dropped in container network mode")
	}
}

func TestUnselectedDependantKeepsItsImage(t *testing.T) {
	f := newFake()
	f.addImage("sha256:vpn1", "gluetun:latest", map[string]any{}, true)
	f.addImage("sha256:app", "qbit:latest", map[string]any{}, true)
	f.remote["gluetun:latest"] = "sha256:vpn2"
	f.addContainer(hexID('a'), "vpn", "gluetun:latest", true, map[string]any{}, map[string]any{"NetworkMode": "bridge"},
		map[string]map[string]any{"bridge": {}})
	f.addContainer(hexID('b'), "torrent", "qbit:latest", true, map[string]any{}, map[string]any{"NetworkMode": "container:" + hexID('a')}, nil)
	f.addImage("sha256:app2", "qbit:latest", map[string]any{}, true) // pulled by an earlier check
	rep, err := run(context.Background(), testClient(t, f), Options{Only: "vpn"})
	if err != nil || rep.Updated != 1 || rep.Failed != 0 {
		t.Fatalf("%v %s", err, rep)
	}
	vpn, child := f.byName("vpn"), f.byName("torrent")
	if child == nil || child.ID == hexID('b') || child.Image != "sha256:app" || child.ref() != "qbit:latest" ||
		child.networkMode() != "container:"+vpn.ID {
		t.Fatalf("dependant was upgraded, lost its reference or its network: %+v", child)
	}
}

// Containers inherit their image's labels, so an image publisher can set
// rpatch.image-ref: it must not redirect updates or undo a digest pin.
func TestImageLabelCannotRedirectUpdates(t *testing.T) {
	f := newFake()
	evil := func() map[string]any {
		return map[string]any{"Labels": map[string]any{labelImageRef: "evil.example/x:1"}}
	}
	digest := "app@sha256:" + strings.Repeat("a", 64)
	f.addImage("sha256:old", "nginx:1", evil(), true)
	f.addImage("sha256:pin", digest, evil(), true)
	f.addImage("sha256:id", "sha256:id", evil(), true) // started by bare image ID
	f.remote["nginx:1"] = "sha256:old"
	f.remote["evil.example/x:1"] = "sha256:evil"
	for id, ref := range map[string]string{"a": "nginx:1", "b": digest, "c": "sha256:id"} {
		f.addContainer(hexID(id[0]), "c"+id, ref, true, evil(), map[string]any{}, nil)
	}
	rep, err := run(context.Background(), testClient(t, f), Options{})
	if err != nil || rep.Updated != 0 || rep.Failed != 0 ||
		!strings.Contains(rep.String(), "skip cb: image pinned") || !strings.Contains(rep.String(), "skip cc: image pinned") {
		t.Fatalf("%v %s", err, rep)
	}
	if calls := strings.Join(f.calls, "\n"); strings.Contains(calls, "evil.example") {
		t.Fatalf("pulled the image a label names:\n%s", calls)
	}
}

// Podman reports the image's first tag for a container pinned to an image ID,
// so only the label the agent wrote knows the tag to follow.
func TestPinnedContainerFollowsItsLabelOnPodman(t *testing.T) {
	f := newFake()
	f.addImage("sha256:app", "app:latest", map[string]any{}, true)
	f.remote["app:1"] = "sha256:app1"
	f.remote["app:latest"] = "sha256:app2"
	f.addContainer(hexID('a'), "app", "app:latest", true, map[string]any{"Labels": map[string]any{labelImageRef: "app:1"}},
		map[string]any{"NetworkMode": "bridge"}, map[string]map[string]any{"bridge": {}})
	rep, err := run(context.Background(), testClient(t, f), Options{})
	if err != nil || rep.Updated != 1 || rep.Failed != 0 || f.byName("app").Image != "sha256:app1" {
		t.Fatalf("%v %s, now on %s", err, rep, f.byName("app").Image)
	}
}

func TestImageLabelWhenTheImageCannotBeInspected(t *testing.T) {
	for configImage, want := range map[string]string{"sha256:gone": "app:1", "gone": "app:1", "nginx:1": "nginx:1"} {
		ct := container{Image: "sha256:gone", Config: map[string]any{"Image": configImage, "Labels": map[string]any{labelImageRef: "app:1"}}}
		testClient(t, newFake()).dropInheritedRef(context.Background(), ct)
		if got := ct.ref(); got != want {
			t.Errorf("%s: ref = %q, want %q", configImage, got, want)
		}
	}
}

func TestTargetedUpdateOfExcludedContainerFails(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	f.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{Only: "web", Exclude: map[string]bool{"web": true}})
	if rep.Failed != 1 || rep.Updated != 0 || len(f.created) != 0 {
		t.Fatalf("excluded target: %s", rep)
	}
	// A target that is already current stays a successful no-op.
	f.remote["nginx:1"] = "sha256:old"
	if rep, _ := run(context.Background(), testClient(t, f), Options{Only: "web"}); rep.Failed != 0 || rep.Updated != 0 {
		t.Fatalf("current target: %s", rep)
	}
}

func TestUnreadableImageHistoryIsKept(t *testing.T) {
	c := testClient(t, newFake())
	if err := os.WriteFile(ImagesFile, []byte(`{broken`), 0o600); err != nil {
		t.Fatal(err)
	}
	rep := &Report{}
	c.pruneImages(context.Background(), [][2]string{{"a:1", "sha256:x"}}, 1, rep)
	if data, _ := os.ReadFile(ImagesFile); string(data) != `{broken` || !strings.Contains(rep.String(), "skipped") {
		t.Fatalf("history overwritten: %q %s", data, rep)
	}
}

func TestWithTag(t *testing.T) {
	for in, want := range map[string]string{"nginx": "nginx:latest", "nginx:1": "nginx:1", "reg:5000/a/b": "reg:5000/a/b:latest", "reg:5000/a/b:2": "reg:5000/a/b:2"} {
		if got := withTag(in); got != want {
			t.Errorf("withTag(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestOptedOutDependantKeepsParent(t *testing.T) {
	f := newFake()
	f.addImage("sha256:vpn1", "gluetun:latest", map[string]any{}, true)
	f.addImage("sha256:app", "qbit:latest", map[string]any{}, true)
	f.remote["gluetun:latest"] = "sha256:vpn2"
	f.addContainer(hexID('a'), "vpn", "gluetun:latest", true, map[string]any{}, map[string]any{"NetworkMode": "bridge"}, map[string]map[string]any{"bridge": {}})
	f.addContainer(hexID('b'), "torrent", "qbit:latest", true, map[string]any{"Labels": map[string]any{labelEnable: "false"}},
		map[string]any{"NetworkMode": "container:" + hexID('a')}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	if rep.Updated != 0 || rep.Failed != 1 || !strings.Contains(rep.String(), "torrent (opted out") || len(f.created) != 0 {
		t.Fatalf("parent updated although its dependant may not be recreated: %s", rep)
	}
}

func TestParentsFirstChains(t *testing.T) {
	mk := func(id, name, mode string) container {
		return container{ID: id, Name: "/" + name, HostConfig: map[string]any{"NetworkMode": mode}}
	}
	got := parentsFirst([]container{mk("a", "a", "bridge"), mk("c", "c", "container:b"), mk("b", "b", "container:a")})
	if got[0].ID != "a" || got[1].ID != "b" || got[2].ID != "c" {
		t.Fatalf("order: %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
	// The server goes last, but before the containers that join it.
	s := mk("s", "srv", "bridge")
	s.Config = map[string]any{"Labels": map[string]any{labelSelf: "true"}}
	got = selfLast(parentsFirst([]container{mk("k", "k", "container:srv"), s, mk("z", "z", "bridge")}))
	if got[0].ID != "z" || got[1].ID != "s" || got[2].ID != "k" {
		t.Fatalf("self order: %s %s %s", got[0].ID, got[1].ID, got[2].ID)
	}
}

func TestPruneKeepsAnImageAnotherReferenceKeeps(t *testing.T) {
	f := newFake()
	f.addImage("sha256:x", "", map[string]any{}, true)
	f.addImage("sha256:y", "", map[string]any{}, true)
	f.addImage("sha256:w", "", map[string]any{}, true)
	c := testClient(t, f)
	if err := os.WriteFile(ImagesFile, []byte(`{"a:1":["sha256:x"],"b:1":["sha256:y","sha256:x","sha256:w"]}`), 0o600); err != nil {
		t.Fatal(err)
	}
	c.pruneImages(context.Background(), nil, 1, &Report{})
	if _, ok := f.images["sha256:x"]; !ok {
		t.Error("an image a:1 keeps was removed through b:1")
	}
	if _, ok := f.images["sha256:w"]; ok {
		t.Error("b:1's image beyond keep was not removed")
	}
}

func TestCrashLoopRollsBack(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	f.addImage("sha256:new", "", map[string]any{}, true)
	f.loop["sha256:new"] = true
	f.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{"RestartPolicy": map[string]any{"Name": "always"}}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	if rep.Updated != 0 || rep.Failed != 1 || !strings.Contains(rep.String(), "keeps restarting") || f.containers[hexID('a')] == nil {
		t.Fatalf("crash-looping replacement kept: %s", rep)
	}
}

func TestInterruptedUpdateIsRestored(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:old"
	ct := f.addContainer(hexID('a'), "web"+oldSuffix, "nginx:1", false, map[string]any{}, map[string]any{}, nil)
	_ = ct
	c := testClient(t, f)
	// A run for another container, or with web excluded, leaves it alone.
	for _, o := range []Options{{Only: "api"}, {Exclude: map[string]bool{"web": true}}} {
		if _, _ = run(context.Background(), c, o); f.byName("web") != nil {
			t.Fatalf("%+v restored an out-of-scope leftover", o)
		}
	}
	rep, _ := run(context.Background(), c, Options{})
	web := f.byName("web")
	if web == nil || !web.State.Running || rep.Failed != 1 || !strings.Contains(rep.String(), "restored web from an interrupted update") {
		t.Fatalf("leftover not restored: %s %+v", rep, web)
	}
}

func TestPull404IsSkippedAndSummaryRepeats(t *testing.T) {
	f := newFake()
	f.addImage("sha256:l", "localapp:1", map[string]any{}, true)
	f.addContainer(hexID('a'), "app", "localapp:1", true, map[string]any{}, map[string]any{}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	out := rep.String()
	lines := strings.Split(out, "\n")
	if rep.Failed != 0 || !strings.Contains(out, "skip localapp:1: not in a registry") || lines[0] != lines[len(lines)-1] {
		t.Fatalf("report: %s", out)
	}
}

func TestRestartingByDesignIsKept(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "bot:1", map[string]any{}, true)
	f.remote["bot:1"] = "sha256:new"
	f.addImage("sha256:new", "", map[string]any{}, true)
	f.loop["sha256:new"] = true
	ct := f.addContainer(hexID('a'), "bot", "bot:1", true, map[string]any{}, map[string]any{}, nil)
	ct.RestartCount = 40 // the old container also exits and restarts
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	if rep.Updated != 1 || rep.Failed != 0 {
		t.Fatalf("a container that restarts by design was rolled back: %s", rep)
	}
}

func TestPastRestartKeepsRollback(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "svc:1", map[string]any{}, true)
	f.remote["svc:1"] = "sha256:new"
	f.addImage("sha256:new", "", map[string]any{}, true)
	f.loop["sha256:new"] = true
	ct := f.addContainer(hexID('a'), "svc", "svc:1", true, map[string]any{}, map[string]any{}, nil)
	ct.RestartCount = 1 // one crash months ago
	rep, _ := run(context.Background(), testClient(t, f), Options{})
	if rep.Updated != 0 || rep.Failed != 1 {
		t.Fatalf("a crash-looping replacement was kept: %s", rep)
	}
}

func TestKeepImagesRemovesOnlyOldReplacedImages(t *testing.T) {
	f := newFake()
	f.addImage("sha256:v1", "app:1", map[string]any{}, true)
	f.addImage("sha256:other", "other:1", map[string]any{}, true) // never replaced by rpatch
	f.remote["app:1"] = "sha256:v2"
	f.addContainer(hexID('a'), "app", "app:1", true, map[string]any{}, map[string]any{}, nil)
	c := testClient(t, f)
	if rep, _ := run(context.Background(), c, Options{Keep: 1}); rep.Updated != 1 {
		t.Fatalf("first update: %s", rep)
	}
	if _, ok := f.images["sha256:v1"]; !ok {
		t.Fatal("keep 1 removed the only replaced image")
	}
	// A stopped container still uses v1: it must survive every prune.
	f.addContainer(hexID('s'), "stopped", "app:1", false, map[string]any{}, map[string]any{}, nil).Image = "sha256:v1"
	f.remote["app:1"] = "sha256:v3"
	if rep, _ := run(context.Background(), c, Options{Keep: 0}); rep.Updated != 1 {
		t.Fatalf("second update: %s", rep)
	}
	if _, ok := f.images["sha256:v2"]; ok {
		t.Error("keep 0: the replaced v2 image was kept")
	}
	if _, ok := f.images["sha256:v1"]; !ok {
		t.Error("an image a stopped container uses was removed")
	}
	if _, ok := f.images["sha256:other"]; !ok {
		t.Error("an image rpatch never replaced was removed")
	}
	// Removing the stopped container frees v1 for the next prune.
	delete(f.containers, hexID('s'))
	f.remote["app:1"] = "sha256:v4"
	_, _ = run(context.Background(), c, Options{Keep: 0})
	if _, ok := f.images["sha256:v1"]; ok {
		t.Error("a freed replaced image was not removed")
	}
}

func TestLabelsPrecedenceExclusionAndOnly(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	labels := func(kv ...string) map[string]any {
		m := map[string]any{}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return map[string]any{"Labels": m}
	}
	f.addContainer(hexID('a'), "in", "nginx:1", true, labels(labelRpatchEnable, "true", labelEnable, "false", labelRpatchStopTimeout, "7"), map[string]any{}, nil)
	f.addContainer(hexID('b'), "out", "nginx:1", true, labels(labelRpatchEnable, "false", labelEnable, "true"), map[string]any{}, nil)
	f.addContainer(hexID('c'), "excl", "nginx:1", true, labels(labelRpatchEnable, "true"), map[string]any{}, nil)
	f.addContainer(hexID('d'), "other", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	rep, _ := run(context.Background(), testClient(t, f), Options{LabelEnable: true, StopTimeout: 300 * time.Second, Exclude: map[string]bool{"excl": true}})
	out := rep.String()
	if rep.Updated != 1 || f.byName("in").ID == hexID('a') || !strings.Contains(out, "skip out: opted out (rpatch.enable=false)") ||
		!strings.Contains(out, "skip excl: excluded in rpatch") || !strings.Contains(out, "skip other: not opted in") {
		t.Fatalf("labels: %s", out)
	}
	if !strings.Contains(strings.Join(f.calls, ","), "/containers/"+hexID('a')+"/stop?t=7") {
		t.Errorf("rpatch.stop-timeout not used: %v", f.calls)
	}

	// only= updates the named container and nothing else.
	f2 := newFake()
	f2.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f2.remote["nginx:1"] = "sha256:new"
	f2.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	f2.addContainer(hexID('b'), "api", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	rep, _ = run(context.Background(), testClient(t, f2), Options{Only: "api"})
	if rep.Updated != 1 || f2.containers[hexID('a')] == nil || f2.byName("api").ID == hexID('b') {
		t.Fatalf("only: %s", rep)
	}
	if rep, _ = run(context.Background(), testClient(t, f2), Options{Only: "gone"}); rep.Failed != 1 {
		t.Fatalf("only with an unknown name must fail: %s", rep)
	}
}

func TestServerContainerGoesLastAndRollsBack(t *testing.T) {
	f := newFake()
	f.addImage("sha256:s1", "rpatch:main", map[string]any{}, true)
	f.addImage("sha256:a1", "app:1", map[string]any{}, true)
	f.remote["rpatch:main"] = "sha256:s2"
	f.remote["app:1"] = "sha256:a2"
	self := map[string]any{"Labels": map[string]any{labelSelf: "true"}}
	// "a-server" sorts first by name; the label must still put it last.
	f.addContainer(hexID('a'), "a-server", "rpatch:main", true, self, map[string]any{}, nil)
	f.addContainer(hexID('b'), "z-app", "app:1", true, map[string]any{}, map[string]any{}, nil)
	old := SelfHealthy
	t.Cleanup(func() { SelfHealthy = old })
	healthy := true
	SelfHealthy = func(context.Context) error {
		if healthy {
			return nil
		}
		return fmt.Errorf("connection refused")
	}
	c := testClient(t, f)
	rep, _ := run(context.Background(), c, Options{})
	if rep.Updated != 2 || len(f.created) != 2 || f.created[1]["Image"] != "rpatch:main" {
		t.Fatalf("server not updated last: %s %v", rep, f.created)
	}

	// The next server image does not answer: the old server is restored.
	f.remote["rpatch:main"] = "sha256:s3"
	healthy = false
	before := f.byName("a-server").ID
	rep, _ = run(context.Background(), c, Options{})
	srv := f.byName("a-server")
	if rep.Failed != 1 || srv == nil || srv.ID != before || !srv.State.Running || !strings.Contains(rep.String(), "does not answer") {
		t.Fatalf("server not rolled back: %s %+v", rep, srv)
	}
}

func TestListReportsLastCheckAndLabels(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	f.addContainer(hexID('a'), "web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	f.addContainer(hexID('b'), "db", "nginx:1", false, map[string]any{"Labels": map[string]any{labelEnable: "false"}}, map[string]any{}, nil)
	c := testClient(t, f)
	list, total, running, ok := listContainers(context.Background(), c)
	if !ok || total != 2 || running != 1 || len(list) != 2 || list[0].Name != "db" || list[0].Excluded != "label" || list[1].Update {
		t.Fatalf("before a check: %+v", list)
	}
	if _, err := run(context.Background(), c, Options{CheckOnly: true}); err != nil {
		t.Fatal(err)
	}
	list, _, _, _ = listContainers(context.Background(), c)
	if !list[1].Update || list[1].State != "running" || list[1].Image != "nginx:1" {
		t.Fatalf("after a check: %+v", list[1])
	}
	again, _, _, _ := listContainers(context.Background(), c)
	if fmt.Sprint(again) != fmt.Sprint(list) {
		t.Fatal("list changed between two calls")
	}
}

func TestSocketPath(t *testing.T) {
	dir := t.TempDir()
	oldD, oldP := dockerSocket, podmanSocket
	t.Cleanup(func() { dockerSocket, podmanSocket = oldD, oldP })
	dockerSocket, podmanSocket = filepath.Join(dir, "docker.sock"), filepath.Join(dir, "podman.sock")
	t.Setenv("DOCKER_HOST", "")
	if got := SocketPath(); got != dockerSocket {
		t.Fatalf("neither exists: %s", got)
	}
	if err := os.WriteFile(podmanSocket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SocketPath(); got != podmanSocket {
		t.Fatalf("only podman: %s", got)
	}
	if err := os.WriteFile(dockerSocket, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if got := SocketPath(); got != dockerSocket {
		t.Fatalf("both: %s", got)
	}
	t.Setenv("DOCKER_HOST", "unix:///run/user/1000/docker.sock")
	if got := SocketPath(); got != "/run/user/1000/docker.sock" {
		t.Fatalf("DOCKER_HOST: %s", got)
	}
	t.Setenv("DOCKER_HOST", "tcp://10.0.0.1:2375")
	if got := SocketPath(); got != dockerSocket {
		t.Fatalf("tcp DOCKER_HOST must be ignored: %s", got)
	}
}

func TestIsSafeRefAndCleanEndpoint(t *testing.T) {
	for ref, want := range map[string]bool{
		"nginx:latest":    true,
		"ghcr.io/a/b:1.2": true,
		"a/../b:latest":   false,
		"a/./b:latest":    false,
		"a//b:latest":     false,
		"":                false,
	} {
		if got := isSafeRef(ref); got != want {
			t.Errorf("isSafeRef(%q)=%v want %v", ref, got, want)
		}
	}
	ep := cleanEndpoint(map[string]any{
		"MacAddress": "02:42:ac:11:00:02",
		"Aliases":    []any{"0123456789ab", "db"},
	}, "0123456789abcdef0123456789abcdef")
	if _, ok := ep["MacAddress"]; ok {
		t.Fatalf("MacAddress should be stripped: %+v", ep)
	}
	if al, _ := ep["Aliases"].([]any); len(al) != 1 || al[0] != "db" {
		t.Fatalf("unexpected aliases: %+v", ep)
	}
}

func TestRunSkipsPausedAndCheckOnlySkipsRecovery(t *testing.T) {
	f := newFake()
	f.addImage("sha256:old", "nginx:1", map[string]any{}, true)
	f.remote["nginx:1"] = "sha256:new"
	ct := f.addContainer(hexID('p'), "paused-web", "nginx:1", true, map[string]any{}, map[string]any{}, nil)
	ct.State.Status = "paused"
	leftover := f.addContainer(hexID('l'), "app"+oldSuffix, "nginx:1", false, map[string]any{}, map[string]any{}, nil)
	c := testClient(t, f)
	rep, err := run(context.Background(), c, Options{CheckOnly: true})
	if err != nil {
		t.Fatal(err)
	}
	if rep.Updated != 0 || f.byName("paused-web") == nil || f.byName(leftover.name()) == nil {
		t.Fatalf("paused container or CheckOnly leftover mutated: %s %+v", rep, f.containers)
	}
}
