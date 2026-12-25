package containers

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/arumes31/rpatch/agent/internal/state"
)

// Options mirror Watchtower's flags.
type Options struct {
	Keep           int           // images an update replaced that are kept per image (0-5); -1 keeps all
	IncludeStopped bool          // also update stopped containers (they stay stopped)
	ReviveStopped  bool          // start stopped containers after their update
	LabelEnable    bool          // only containers labelled enable=true
	StopTimeout    time.Duration // graceful stop before the daemon kills
	CheckOnly      bool          // pull and report, change nothing
	Only           string        // only this container ("Update now")
	Exclude        map[string]bool
}

// Watchtower's labels, so existing opt-outs keep working, and rpatch's own,
// which win when a container has both.
const (
	labelEnable            = "com.centurylinklabs.watchtower.enable"
	labelStopSignal        = "com.centurylinklabs.watchtower.stop-signal"
	labelRpatchEnable      = "rpatch.enable"
	labelRpatchStopTimeout = "rpatch.stop-timeout"
	// labelSelf marks the rpatch server container: it is updated last.
	labelSelf  = "rpatch.self"
	labelSwarm = "com.docker.swarm.service.id"
	oldSuffix  = "-rpatch-old"

	// labelImageRef keeps the image reference of a container pinned to an image ID.
	labelImageRef = "rpatch.image-ref"
)

// enableLabel returns the opt-in / opt-out label value and the label's name;
// rpatch.enable wins over Watchtower's label.
func enableLabel(l map[string]string) (value, name string) {
	if v, ok := l[labelRpatchEnable]; ok {
		return v, labelRpatchEnable
	}
	return l[labelEnable], labelEnable
}

// stopTimeout is rpatch.stop-timeout (1-3600 seconds) or the option.
func stopTimeout(ct container, o Options) time.Duration {
	if n, err := strconv.Atoi(ct.labels()[labelRpatchStopTimeout]); err == nil && n >= 1 && n <= 3600 {
		return time.Duration(n) * time.Second
	}
	return o.StopTimeout
}

func isSelf(ct container) bool { return strings.EqualFold(ct.labels()[labelSelf], "true") }

// SelfHealthy, when set, reports whether the rpatch server answers; a
// recreated server container (rpatch.self=true) must pass it within
// verifyTimeout or it is rolled back. The agent sets it to a request to the
// controller's /health.
var SelfHealthy func(ctx context.Context) error

// Report is the outcome of a run.
type Report struct {
	Scanned int // containers considered
	Stale   int // containers with a newer image
	Updated int
	Failed  int
	lines   []string
}

func (r *Report) logf(format string, a ...any) { r.lines = append(r.lines, fmt.Sprintf(format, a...)) }

// String is the job output: a summary line, one line per event and the
// summary again at the end, so it survives when long output is cut from the
// front.
func (r *Report) String() string {
	head := fmt.Sprintf("Containers: %d scanned, %d with updates, %d updated, %d failed", r.Scanned, r.Stale, r.Updated, r.Failed)
	if len(r.lines) == 0 {
		return head
	}
	return strings.Join(append(append([]string{head}, r.lines...), head), "\n")
}

// Test seams: how long a recreated container must run (or become healthy)
// before the update counts as done.
var (
	verifyTimeout = 90 * time.Second
	minRunTime    = 5 * time.Second
	// restartsByDesign: an old container that restarted this often exits by
	// design (a bot run by its restart policy); fewer is a past failure and
	// a restarting replacement is still rolled back.
	restartsByDesign = 5
	pollEvery        = 2 * time.Second
)

// Run updates (or with CheckOnly, checks) the containers of the local daemon.
func Run(ctx context.Context, o Options) (*Report, error) {
	return run(ctx, newSocketClient(), o)
}

func skipReason(ct container, o Options) string {
	l := ct.labels()
	ref := ct.ref()
	enable, label := enableLabel(l)
	switch {
	case o.Exclude[ct.name()]: // wins over every label
		return "excluded in rpatch"
	case strings.EqualFold(enable, "false"):
		return "opted out (" + label + "=false)"
	case o.LabelEnable && !strings.EqualFold(enable, "true"):
		return "not opted in"
	case l[labelSwarm] != "":
		return "swarm service task"
	case ct.HostConfig["AutoRemove"] == true:
		return "auto-remove container (stopping it would delete it)"
	case strings.HasSuffix(ct.name(), oldSuffix):
		return "left over from an interrupted update; remove it by hand"
	case ref == "" || strings.HasPrefix(ref, "sha256:") || strings.Contains(ref, "@"):
		return "image pinned by ID or digest"
	case !isSafeRef(ref):
		return "unsupported image reference"
	case ct.State.Status == "restarting" || ct.State.Status == "dead" || ct.State.Status == "removing" || ct.State.Status == "paused":
		return "state " + ct.State.Status
	case !ct.State.Running && !o.IncludeStopped && !o.ReviveStopped:
		return "stopped"
	}
	return ""
}

// withTag adds ":latest" to a reference without tag, as docker pull does.
func withTag(ref string) string {
	if i := strings.LastIndex(ref, "/"); strings.Contains(ref[i+1:], ":") {
		return ref
	}
	return ref + ":latest"
}

func run(ctx context.Context, c *client, o Options) (*Report, error) {
	rep := &Report{}
	var list []struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodGet, "/containers/json?all=1", nil, &list); err != nil {
		return rep, fmt.Errorf("listing containers: %w", err)
	}
	var all, cands []container
	inspected := map[string]container{}
	for _, it := range list {
		ct, err := c.inspect(ctx, it.ID)
		if err != nil {
			rep.Failed++
			rep.logf("inspect %.12s failed: %v", it.ID, err)
			continue
		}
		c.dropInheritedRef(ctx, ct)
		inspected[ct.name()] = ct
	}
	c.recoverLeftovers(ctx, inspected, o, rep)
	for _, ct := range inspected {
		all = append(all, ct)
		if o.Only != "" && ct.name() != o.Only {
			continue
		}
		if reason := skipReason(ct, o); reason != "" {
			if o.Only != "" {
				rep.Failed++ // the one requested container may not be updated
			}
			if reason != "stopped" || o.Only != "" {
				rep.logf("skip %s: %s", ct.name(), reason)
			}
			continue
		}
		cands = append(cands, ct)
	}
	rep.Scanned = len(cands)
	if o.Only != "" && inspected[o.Only].ID == "" {
		rep.Failed++
		rep.logf("no container named %s", o.Only)
	}

	latest := c.pullImages(ctx, cands, rep)
	var stale []container
	for _, ct := range cands {
		if id := latest[withTag(ct.ref())]; id != "" && id != ct.Image {
			stale = append(stale, ct)
		}
	}
	rep.Stale = len(stale)
	updated := map[string]bool{} // container IDs
	defer func() { remember(cands, latest, updated, inspected, o.Only == "") }()
	if o.CheckOnly {
		for _, ct := range stale {
			rep.logf("update available: %s (%s)", ct.name(), ct.ref())
		}
		return rep, ctx.Err()
	}

	replaced, cancelled := c.updateStale(ctx, stale, all, o, updated, rep)
	if o.Keep >= 0 {
		c.pruneImages(ctx, replaced, o.Keep, rep)
	}
	return rep, cancelled
}

// perPullTimeout caps one registry pull so a stalled registry cannot starve
// the rest of the containers on the host.
var perPullTimeout = 10 * time.Minute

func (c *client) pullImages(ctx context.Context, cands []container, rep *Report) map[string]string {
	latest := map[string]string{}
	for _, ct := range cands {
		ref := ct.ref()
		key := withTag(ref)
		if _, done := latest[key]; done {
			continue
		}
		latest[key] = ""
		if cur, err := c.inspectImage(ctx, ct.Image); err == nil && len(cur.RepoDigests) == 0 {
			rep.logf("skip %s: image built locally (no registry digest)", ref)
			continue
		}
		pctx, cancel := context.WithTimeout(ctx, perPullTimeout)
		err := c.pull(pctx, key)
		cancel()
		if err != nil {
			// 404: a local image whose name looks like a registry reference.
			if isStatus(err, http.StatusNotFound) {
				rep.logf("skip %s: not in a registry (%v)", ref, err)
				continue
			}
			rep.Failed++
			rep.logf("pull %s failed: %v", ref, err)
			continue
		}
		im, err := c.inspectImage(ctx, key)
		if err != nil {
			rep.Failed++
			rep.logf("inspect %s failed: %v", ref, err)
			continue
		}
		latest[key] = im.ID
	}
	return latest
}

func (c *client) updateStale(ctx context.Context, stale, all []container, o Options, updated map[string]bool, rep *Report) ([][2]string, error) {
	// The rpatch server goes last: recreating it restarts the controller,
	// and the agent's result waits in its spool until the new one is up.
	stale = selfLast(parentsFirst(stale))
	pending := map[string]bool{}
	for _, ct := range stale {
		pending[ct.ID] = true
	}
	parentOf := map[string]string{} // child ID -> new network mode
	var replaced [][2]string        // image reference, replaced image ID
	var cancelled error
	for _, ct := range stale {
		if cancelled = ctx.Err(); cancelled != nil {
			break // still record what was replaced so far
		}
		children := allDependants(ct, all)
		// A dependant that may not be recreated (opted out, auto-remove, ...)
		// would be left on the old, removed namespace: keep the parent.
		if blocked := blockedDependant(children, pending, o); blocked != "" {
			rep.Failed++
			rep.logf("update %s skipped: %s shares its network and cannot be recreated", ct.name(), blocked)
			continue
		}
		newID, err := c.recreate(ctx, ct, o, parentOf[ct.ID], "")
		var cleanup *cleanupError
		switch {
		case errors.As(err, &cleanup):
			rep.Failed++
			rep.logf("updated %s (%s), but %v", ct.name(), ct.ref(), err)
		case err != nil:
			rep.Failed++
			rep.logf("update %s failed: %v", ct.name(), err)
			continue
		default:
			rep.logf("updated %s (%s)", ct.name(), ct.ref())
		}
		rep.Updated++
		updated[ct.ID] = true
		replaced = append(replaced, [2]string{ct.ref(), ct.Image})
		// Propagate new IDs across multi-hop chains (A <- B <- C).
		newIDs := map[string]string{ct.ID: newID, ct.name(): newID}
		for _, child := range children {
			target := child.networkMode()
			if mode := parentOf[child.ID]; mode != "" {
				target = mode
			}
			if pID := newIDs[strings.TrimPrefix(target, "container:")]; pID != "" {
				target = "container:" + pID
			}
			if pending[child.ID] {
				parentOf[child.ID] = target
				continue
			}
			// A dependant that is not updated keeps its image and its state.
			ro := o
			ro.ReviveStopped = false
			childNewID, err := c.recreate(ctx, child, ro, target, child.Image)
			if err != nil {
				rep.Failed++
				rep.logf("reattach %s to %s failed: %v", child.name(), ct.name(), err)
				continue
			}
			newIDs[child.ID], newIDs[child.name()] = childNewID, childNewID
			rep.logf("reattached %s to the new %s", child.name(), ct.name())
		}
	}
	return replaced, cancelled
}

// selfLast moves the rpatch server container and the containers that join
// its network namespace (directly or through a chain) to the end, keeping
// their parents-first order.
func selfLast(list []container) []container {
	byRef := map[string]container{}
	for _, ct := range list {
		byRef["container:"+ct.ID] = ct
		byRef["container:"+ct.name()] = ct
	}
	last := map[string]bool{}
	for _, ct := range list {
		seen := map[string]bool{}
		for cur := ct; !seen[cur.ID]; {
			seen[cur.ID] = true
			if isSelf(cur) {
				last[ct.ID] = true
				break
			}
			p, ok := byRef[cur.networkMode()]
			if !ok {
				break
			}
			cur = p
		}
	}
	sort.SliceStable(list, func(a, b int) bool { return !last[list[a].ID] && last[list[b].ID] })
	return list
}

// availability remembers, per container name, the image ID the last check or
// update found a newer image for; heartbeats report it without asking a
// registry.
var (
	availMu sync.Mutex
	avail   = map[string]string{}
)

// remember stores what a run learned about the candidates it pulled and, on
// full runs, prunes removed or opted-out containers from avail.
func remember(cands []container, latest map[string]string, updated map[string]bool, inspected map[string]container, prune bool) {
	availMu.Lock()
	defer availMu.Unlock()
	if prune {
		for name := range avail {
			if _, ok := inspected[name]; !ok {
				delete(avail, name)
			}
		}
	}
	for _, ct := range cands {
		switch id := latest[withTag(ct.ref())]; {
		case id == "": // not pulled: keep what is known
		case id != ct.Image && !updated[ct.ID]:
			avail[ct.name()] = ct.Image
		default:
			delete(avail, ct.name())
		}
	}
}

// ImagesFile lists the images updates replaced, per image reference, newest
// first. Only images listed there are ever removed.
var ImagesFile = "/var/lib/rpatch/replaced-images.json"

// pruneImages records the images this run replaced and removes the listed
// ones beyond the newest keep per reference. An image any container (running
// or stopped) uses is never removed.
func (c *client) pruneImages(ctx context.Context, replaced [][2]string, keep int, rep *Report) {
	hist := map[string][]string{}
	data, err := os.ReadFile(ImagesFile)
	if err == nil {
		err = json.Unmarshal(data, &hist)
	}
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		// Rewriting it would lose the record of what may be removed.
		rep.logf("removing old images skipped: reading %s: %v", ImagesFile, err)
		return
	}
	for _, r := range replaced {
		hist[r[0]] = append([]string{r[1]}, slices.DeleteFunc(hist[r[0]], func(id string) bool { return id == r[1] })...)
	}
	var list []struct {
		ImageID string `json:"ImageID"`
	}
	if err := c.do(ctx, http.MethodGet, "/containers/json?all=1", nil, &list); err != nil {
		rep.logf("removing old images skipped: %v", err)
	} else {
		used := map[string]bool{}
		for _, ct := range list {
			used[ct.ImageID] = true
		}
		// An ID another reference still keeps (the same old image) stays too.
		for _, ids := range hist {
			for _, id := range ids[:min(keep, len(ids))] {
				used[id] = true
			}
		}
		for ref, ids := range hist {
			var kept []string
			for _, id := range ids {
				if used[id] || !isSafeRef(id) {
					kept = append(kept, id)
					continue
				}
				err := c.do(ctx, http.MethodDelete, "/images/"+id, nil, nil)
				switch {
				case err == nil:
					rep.logf("removed old image %.19s of %s", id, ref)
				case isStatus(err, http.StatusNotFound): // already gone
				default:
					rep.logf("removing old image %.19s failed: %v", id, err)
					kept = append(kept, id)
				}
			}
			if len(kept) == 0 {
				delete(hist, ref)
			} else {
				hist[ref] = kept
			}
		}
	}
	if err := writeHistory(hist); err != nil {
		rep.logf("cannot record replaced images: %v", err)
	}
}

// writeHistory replaces ImagesFile atomically with fsync.
func writeHistory(hist map[string][]string) error {
	data, _ := json.Marshal(hist)
	if err := os.MkdirAll(filepath.Dir(ImagesFile), 0o700); err != nil {
		return err
	}
	return state.WriteFileAtomic(ImagesFile, data, 0o600)
}

// recoverLeftovers handles containers an interrupted update left renamed to
// <name>-rpatch-old: when no container holds the original name any more, the
// old container is renamed back and started. Leftovers always count as
// failures, so the job is not reported green while one exists.
func (c *client) recoverLeftovers(ctx context.Context, byName map[string]container, o Options, rep *Report) {
	for name, ct := range byName {
		orig, ok := strings.CutSuffix(name, oldSuffix)
		// A targeted run must not start an unrelated or excluded container.
		if !ok || (o.Only != "" && orig != o.Only) || o.Exclude[orig] {
			continue
		}
		rep.Failed++
		if _, taken := byName[orig]; taken {
			rep.logf("leftover %s from an interrupted update: %s exists; check and remove the leftover by hand", name, orig)
			continue
		}
		if o.CheckOnly {
			rep.logf("leftover %s from an interrupted update (check only: not restored)", name)
			continue
		}
		if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/rename?name="+url.QueryEscape(orig), nil, nil); err != nil {
			rep.logf("leftover %s from an interrupted update could not be restored: %v", name, err)
			continue
		}
		delete(byName, name)
		ct.Name = "/" + orig
		byName[orig] = ct
		if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/start", nil, nil); err != nil {
			rep.logf("leftover %s renamed back to %s, but start failed: %v", name, orig, err)
			continue
		}
		ct.State.Running, ct.State.Status = true, "running"
		byName[orig] = ct
		rep.logf("restored %s from an interrupted update", orig)
	}
}

// allDependants returns every container sharing ct's network namespace
// directly or transitively (A <- B <- C), in parent-first order.
func allDependants(root container, all []container) []container {
	var out []container
	seen := map[string]bool{root.ID: true}
	queue := []container{root}
	for len(queue) > 0 {
		cur := queue[0]
		queue = queue[1:]
		for _, child := range all {
			if seen[child.ID] {
				continue
			}
			if m := child.networkMode(); m == "container:"+cur.ID || m == "container:"+cur.name() {
				seen[child.ID] = true
				out = append(out, child)
				queue = append(queue, child)
			}
		}
	}
	return out
}

// blockedDependant names a dependant that is not itself being updated and
// may not be recreated, or returns "". Digest/ID-pinned images are allowed
// because reattaching pins child.Image without pulling or upgrading it.
func blockedDependant(children []container, pending map[string]bool, o Options) string {
	for _, child := range children {
		if pending[child.ID] {
			continue
		}
		// Stopped containers can be recreated (they stay stopped).
		r := skipReason(child, Options{IncludeStopped: true, LabelEnable: o.LabelEnable, Exclude: o.Exclude})
		if r == "image pinned by ID or digest" {
			continue
		}
		if r != "" {
			return child.name() + " (" + r + ")"
		}
	}
	return ""
}

// parentsFirst orders containers so a network namespace owner comes before
// every container that joins it, also across chains (C joins B joins A).
func parentsFirst(list []container) []container {
	byRef := map[string]int{}
	for i, ct := range list {
		byRef["container:"+ct.ID] = i
		byRef["container:"+ct.name()] = i
	}
	depth := func(i int) int {
		d := 0
		for seen := map[int]bool{i: true}; ; d++ {
			p, ok := byRef[list[i].networkMode()]
			if !ok || seen[p] {
				return d
			}
			seen[p], i = true, p
		}
	}
	d := make([]int, len(list))
	for i := range list {
		d[i] = depth(i)
	}
	idx := make([]int, len(list))
	for i := range idx {
		idx[i] = i
	}
	sort.SliceStable(idx, func(a, b int) bool { return d[idx[a]] < d[idx[b]] })
	out := make([]container, len(list))
	for i, j := range idx {
		out[i] = list[j]
	}
	return out
}

// cleanupError: the replacement runs, only removing the old container failed.
type cleanupError struct{ err error }

func (e *cleanupError) Error() string { return "removing the old container failed: " + e.err.Error() }

// recovery bounds requests that put the old container back, even after the
// job was cancelled.
func recovery() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 2*time.Minute)
}

func (c *client) prepareCreateConfig(ctx context.Context, ct container, networkMode, pin string) map[string]any {
	cfg := createConfig(ct, c.imageConfig(ctx, ct.Image))
	if pin != "" {
		labels, _ := cfg["Labels"].(map[string]any)
		if labels == nil {
			labels = map[string]any{}
		}
		labels[labelImageRef] = ct.ref() // later updates still follow the reference
		cfg["Labels"], cfg["Image"] = labels, pin
	}
	hc := cloneMap(ct.HostConfig)
	if networkMode != "" {
		hc["NetworkMode"] = networkMode
	}
	keepVolumes(hc, ct)
	mode, _ := hc["NetworkMode"].(string)
	if strings.HasPrefix(mode, "container:") {
		// The namespace owner sets these; Docker refuses them here.
		for _, k := range []string{"Hostname", "Domainname", "ExposedPorts"} {
			delete(cfg, k)
		}
	}
	first, _ := endpoints(ct, mode)
	if first != "" {
		cfg["NetworkingConfig"] = map[string]any{"EndpointsConfig": map[string]any{first: cleanEndpoint(ct.NetworkSettings.Networks[first], ct.ID)}}
	}
	cfg["HostConfig"] = hc
	return cfg
}

// recreate replaces ct with a container from its image reference, keeping
// its configuration, networks and volumes. The old container is renamed and
// kept until the new one runs; any failure restores it. A non-empty pin
// creates it from that image ID instead.
func (c *client) recreate(ctx context.Context, ct container, o Options, networkMode, pin string) (string, error) {
	cfg := c.prepareCreateConfig(ctx, ct, networkMode, pin)
	mode, _ := cfg["HostConfig"].(map[string]any)["NetworkMode"].(string)
	_, rest := endpoints(ct, mode)

	wasRunning := ct.State.Running
	startOld := func() error {
		if !wasRunning {
			return nil
		}
		bg, cancel := recovery()
		defer cancel()
		return c.do(bg, http.MethodPost, "/containers/"+ct.ID+"/start", nil, nil)
	}
	// restore renames the old container back and starts it again. If its
	// parent network container was already replaced (404), recreate it pinned
	// to its old image on the new parent networkMode.
	restore := func() error {
		bg, cancel := recovery()
		defer cancel()
		if err := c.do(bg, http.MethodPost, "/containers/"+ct.ID+"/rename?name="+url.QueryEscape(ct.name()), nil, nil); err != nil {
			return fmt.Errorf("renaming the old container back failed: %w", err)
		}
		if err := startOld(); err != nil {
			if networkMode != "" && isStatus(err, http.StatusNotFound) {
				_ = c.do(bg, http.MethodDelete, "/containers/"+ct.ID+"?force=1", nil, nil)
				oldCfg := c.prepareCreateConfig(bg, ct, networkMode, ct.Image)
				var rebuilt struct {
					ID string `json:"Id"`
				}
				if cerr := c.do(bg, http.MethodPost, "/containers/create?name="+url.QueryEscape(ct.name()), oldCfg, &rebuilt); cerr != nil {
					return fmt.Errorf("recreating the old container on %s failed: %w", networkMode, cerr)
				}
				if serr := c.do(bg, http.MethodPost, "/containers/"+rebuilt.ID+"/start", nil, nil); serr != nil {
					return fmt.Errorf("starting the restored container failed: %w", serr)
				}
				return nil
			}
			return fmt.Errorf("restarting the old container failed: %w", err)
		}
		return nil
	}
	if wasRunning {
		q := "?t=" + strconv.Itoa(int(stopTimeout(ct, o).Seconds()))
		if sig := ct.labels()[labelStopSignal]; sig != "" {
			q += "&signal=" + url.QueryEscape(sig)
		}
		if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/stop"+q, nil, nil); err != nil {
			// The stop may have happened although the request failed.
			if rerr := startOld(); rerr != nil {
				return "", fmt.Errorf("stop: %w; restarting it failed: %v", err, rerr)
			}
			return "", fmt.Errorf("stop: %w", err)
		}
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/rename?name="+url.QueryEscape(ct.name()+oldSuffix), nil, nil); err != nil {
		if rerr := startOld(); rerr != nil {
			return "", fmt.Errorf("rename: %w; restarting the old container failed: %v", err, rerr)
		}
		return "", fmt.Errorf("rename: %w", err)
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(ct.name()), cfg, &created); err != nil {
		if rerr := restore(); rerr != nil {
			return "", fmt.Errorf("create: %w; %v", err, rerr)
		}
		return "", fmt.Errorf("create: %w; restored the old container", err)
	}
	discard := func(err error) (string, error) {
		bg, cancel := recovery()
		defer cancel()
		if derr := c.do(bg, http.MethodDelete, "/containers/"+created.ID+"?force=1", nil, nil); derr != nil {
			return "", fmt.Errorf("%w; removing the new container failed: %v; the old one is %s", err, derr, ct.name()+oldSuffix)
		}
		if rerr := restore(); rerr != nil {
			return "", fmt.Errorf("%w; %v", err, rerr)
		}
		return "", fmt.Errorf("%w; restored the old container", err)
	}
	for _, name := range rest {
		body := map[string]any{"Container": created.ID, "EndpointConfig": cleanEndpoint(ct.NetworkSettings.Networks[name], ct.ID)}
		if err := c.do(ctx, http.MethodPost, "/networks/"+url.PathEscape(name)+"/connect", body, nil); err != nil {
			return discard(fmt.Errorf("connect network %s: %w", name, err))
		}
	}
	if wasRunning || o.ReviveStopped {
		if err := c.do(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil); err != nil {
			return discard(fmt.Errorf("start: %w", err))
		}
		if err := c.verify(ctx, created.ID, ct.RestartCount >= restartsByDesign); err != nil {
			return discard(err)
		}
		if isSelf(ct) && SelfHealthy != nil {
			if err := waitHealthy(ctx); err != nil {
				return discard(err)
			}
		}
	}
	bg, cancel := recovery()
	defer cancel()
	if err := c.do(bg, http.MethodDelete, "/containers/"+ct.ID+"?force=1", nil, nil); err != nil {
		return created.ID, &cleanupError{err}
	}
	return created.ID, nil
}

// verify waits until a started container is healthy, or still running after
// minRunTime when it has no health check. restartsOK skips the restart-loop
// check for containers that exit by design (see restartsByDesign).
func (c *client) verify(ctx context.Context, id string, restartsOK bool) error {
	start := time.Now()
	for {
		ct, err := c.inspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspect new container: %w", err)
		}
		if !ct.State.Running {
			return fmt.Errorf("new container stopped (exit code %d)", ct.State.ExitCode)
		}
		// Docker reports a container in its restart backoff as running.
		if !restartsOK && (ct.State.Status == "restarting" || ct.RestartCount > 0) {
			return fmt.Errorf("new container keeps restarting (exit code %d)", ct.State.ExitCode)
		}
		noHealth := ct.State.Health == nil || ct.State.Health.Status == "" || ct.State.Health.Status == "none"
		elapsed := time.Since(start)
		switch {
		case noHealth && elapsed >= minRunTime:
			return nil
		case !noHealth && ct.State.Health.Status == "healthy":
			return nil
		case !noHealth && ct.State.Health.Status == "unhealthy":
			return fmt.Errorf("new container is unhealthy")
		case elapsed >= verifyTimeout:
			return nil // still starting: keep it, Docker keeps checking
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

// waitHealthy waits up to verifyTimeout for SelfHealthy to pass.
func waitHealthy(ctx context.Context) error {
	deadline := time.Now().Add(verifyTimeout)
	for {
		err := SelfHealthy(ctx)
		if err == nil {
			return nil
		}
		if time.Now().After(deadline) {
			return fmt.Errorf("the new rpatch server does not answer: %w", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pollEvery):
		}
	}
}

func (c *client) imageConfig(ctx context.Context, id string) map[string]any {
	im, err := c.inspectImage(ctx, id)
	if err != nil {
		return nil
	}
	return im.Config
}

// createConfig copies the container's config and drops the values its old
// image supplied, so the new image's defaults (command, environment, labels,
// ...) apply instead of being frozen at the old ones.
func createConfig(ct container, imageCfg map[string]any) map[string]any {
	cfg := cloneMap(ct.Config)
	cfg["Image"] = ct.ref()
	if h, _ := cfg["Hostname"].(string); len(h) == 12 && strings.HasPrefix(ct.ID, h) {
		delete(cfg, "Hostname") // the default: the old container's short ID
	}
	if imageCfg == nil {
		return cfg
	}
	for _, k := range []string{"Cmd", "Entrypoint", "WorkingDir", "User", "Healthcheck", "StopSignal"} {
		if reflect.DeepEqual(cfg[k], imageCfg[k]) {
			delete(cfg, k)
		}
	}
	if env, ok := cfg["Env"].([]any); ok {
		base := map[any]bool{}
		if ie, ok := imageCfg["Env"].([]any); ok {
			for _, e := range ie {
				base[e] = true
			}
		}
		var keep []any
		for _, e := range env {
			if !base[e] {
				keep = append(keep, e)
			}
		}
		cfg["Env"] = keep
	}
	for _, k := range []string{"Labels", "ExposedPorts", "Volumes"} {
		m, ok := cfg[k].(map[string]any)
		im, ok2 := imageCfg[k].(map[string]any)
		if !ok || !ok2 {
			continue
		}
		for key, v := range im {
			if reflect.DeepEqual(m[key], v) {
				delete(m, key)
			}
		}
	}
	return cfg
}

// keepVolumes adds volume mounts (anonymous ones in particular) that are not
// in Binds or Mounts, so the new container gets the same data, as
// docker compose does when it recreates a container.
func keepVolumes(hc map[string]any, ct container) {
	covered := map[string]bool{}
	binds, _ := hc["Binds"].([]any)
	for _, b := range binds {
		if s, ok := b.(string); ok {
			if p := strings.Split(s, ":"); len(p) >= 2 {
				covered[p[1]] = true
			}
		}
	}
	mounts, _ := hc["Mounts"].([]any)
	for _, m := range mounts {
		if mm, ok := m.(map[string]any); ok {
			if t, ok := mm["Target"].(string); ok {
				covered[t] = true
			}
		}
	}
	added := false
	for _, m := range ct.Mounts {
		if m.Type == "volume" && m.Name != "" && !covered[m.Destination] {
			// Structured mounts: a bind string breaks on ':' in a path.
			mounts = append(mounts, map[string]any{"Type": "volume", "Source": m.Name, "Target": m.Destination})
			covered[m.Destination] = true
			added = true
		}
	}
	if added {
		hc["Mounts"] = mounts
	}
}

// endpoints returns the network to create the container on and the ones to
// connect afterwards.
func endpoints(ct container, mode string) (string, []string) {
	if mode == "host" || mode == "none" || strings.HasPrefix(mode, "container:") {
		return "", nil
	}
	var names []string
	for n := range ct.NetworkSettings.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	if len(names) == 0 {
		return "", nil
	}
	first := names[0]
	for _, n := range names {
		if n == mode || (mode == "default" && n == "bridge") {
			first = n
		}
	}
	var rest []string
	for _, n := range names {
		if n != first {
			rest = append(rest, n)
		}
	}
	return first, rest
}

// cleanEndpoint keeps the user settings of a network endpoint; addresses
// and IDs the daemon assigned are dropped (static IPs live in IPAMConfig).
// MacAddress is omitted because Docker populates its dynamic IP-derived MAC
// there, which would cause duplicate MACs and break Docker < 25 bridge runs.
func cleanEndpoint(ep map[string]any, oldID string) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"IPAMConfig", "Links", "DriverOpts"} {
		if v, ok := ep[k]; ok && v != nil && v != "" {
			out[k] = v
		}
	}
	if aliases, ok := ep["Aliases"].([]any); ok {
		var keep []any
		for _, a := range aliases {
			if s, _ := a.(string); s != "" && (len(s) != 12 || !strings.HasPrefix(oldID, s)) {
				keep = append(keep, a)
			}
		}
		if len(keep) > 0 {
			out["Aliases"] = keep
		}
	}
	return out
}

func cloneMap(m map[string]any) map[string]any {
	out := make(map[string]any, len(m))
	for k, v := range m {
		switch t := v.(type) {
		case map[string]any:
			out[k] = cloneMap(t)
		case []any:
			out[k] = append([]any(nil), t...)
		default:
			out[k] = v
		}
	}
	return out
}
