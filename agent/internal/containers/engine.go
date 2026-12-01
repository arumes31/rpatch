package containers

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
	"reflect"
	"sort"
	"strconv"
	"strings"
	"time"
)

// Options mirror Watchtower's flags.
type Options struct {
	Cleanup        bool          // remove the old image after an update
	IncludeStopped bool          // also update stopped containers (they stay stopped)
	ReviveStopped  bool          // start stopped containers after their update
	LabelEnable    bool          // only containers labelled enable=true
	StopTimeout    time.Duration // graceful stop before the daemon kills
	CheckOnly      bool          // pull and report, change nothing
}

// Watchtower's labels, so existing opt-outs keep working.
const (
	labelEnable     = "com.centurylinklabs.watchtower.enable"
	labelStopSignal = "com.centurylinklabs.watchtower.stop-signal"
	labelSwarm      = "com.docker.swarm.service.id"
	oldSuffix       = "-rpatch-old"
)

// Report is the outcome of a run.
type Report struct {
	Scanned int // containers considered
	Stale   int // containers with a newer image
	Updated int
	Failed  int
	lines   []string
}

func (r *Report) logf(format string, a ...any) { r.lines = append(r.lines, fmt.Sprintf(format, a...)) }

// String is the job output: a summary line and one line per event.
func (r *Report) String() string {
	head := fmt.Sprintf("Containers: %d scanned, %d with updates, %d updated, %d failed", r.Scanned, r.Stale, r.Updated, r.Failed)
	return strings.Join(append([]string{head}, r.lines...), "\n")
}

// Test seams: how long a recreated container must run (or become healthy)
// before the update counts as done.
var (
	verifyTimeout = 90 * time.Second
	minRunTime    = 5 * time.Second
	pollEvery     = 2 * time.Second
)

// Run updates (or with CheckOnly, checks) the containers of the local daemon.
func Run(ctx context.Context, o Options) (*Report, error) {
	return run(ctx, newSocketClient(), o)
}

func skipReason(ct container, o Options) string {
	l := ct.labels()
	ref := ct.ref()
	switch {
	case strings.EqualFold(l[labelEnable], "false"):
		return "opted out (" + labelEnable + "=false)"
	case o.LabelEnable && !strings.EqualFold(l[labelEnable], "true"):
		return "not opted in"
	case l[labelSwarm] != "":
		return "swarm service task"
	case ct.HostConfig["AutoRemove"] == true:
		return "auto-remove container (stopping it would delete it)"
	case strings.HasSuffix(ct.name(), oldSuffix):
		return "left over from an interrupted update; remove it by hand"
	case ref == "" || strings.HasPrefix(ref, "sha256:") || strings.Contains(ref, "@"):
		return "image pinned by ID or digest"
	case !validRef.MatchString(ref):
		return "unsupported image reference"
	case ct.State.Status == "restarting" || ct.State.Status == "dead" || ct.State.Status == "removing":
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
	for _, it := range list {
		ct, err := c.inspect(ctx, it.ID)
		if err != nil {
			rep.logf("inspect %.12s failed: %v", it.ID, err)
			continue
		}
		all = append(all, ct)
		if reason := skipReason(ct, o); reason != "" {
			if reason != "stopped" {
				rep.logf("skip %s: %s", ct.name(), reason)
			}
			continue
		}
		cands = append(cands, ct)
	}
	rep.Scanned = len(cands)

	// Pull every image once and note its new ID.
	latest := map[string]string{}
	for _, ct := range cands {
		ref := ct.ref()
		if _, done := latest[ref]; done {
			continue
		}
		latest[ref] = ""
		if cur, err := c.inspectImage(ctx, ct.Image); err == nil && len(cur.RepoDigests) == 0 {
			rep.logf("skip %s: image built locally (no registry digest)", ref)
			continue
		}
		if err := c.pull(ctx, withTag(ref)); err != nil {
			rep.Failed++
			rep.logf("pull %s failed: %v", ref, err)
			continue
		}
		im, err := c.inspectImage(ctx, withTag(ref))
		if err != nil {
			rep.Failed++
			rep.logf("inspect %s failed: %v", ref, err)
			continue
		}
		latest[ref] = im.ID
	}

	var stale []container
	for _, ct := range cands {
		if id := latest[ct.ref()]; id != "" && id != ct.Image {
			stale = append(stale, ct)
		}
	}
	rep.Stale = len(stale)
	if o.CheckOnly {
		for _, ct := range stale {
			rep.logf("update available: %s (%s)", ct.name(), ct.ref())
		}
		return rep, ctx.Err()
	}

	// Containers that share another container's network namespace are
	// recreated after it, pointed at the new container.
	sort.SliceStable(stale, func(i, j int) bool {
		return !strings.HasPrefix(stale[i].networkMode(), "container:") && strings.HasPrefix(stale[j].networkMode(), "container:")
	})
	pending := map[string]bool{}
	for _, ct := range stale {
		pending[ct.ID] = true
	}
	parentOf := map[string]string{} // child ID -> new network mode
	var oldImages []string
	for _, ct := range stale {
		if ctx.Err() != nil {
			return rep, ctx.Err()
		}
		newID, err := c.recreate(ctx, ct, o, parentOf[ct.ID])
		if err != nil {
			rep.Failed++
			rep.logf("update %s failed: %v", ct.name(), err)
			continue
		}
		rep.Updated++
		rep.logf("updated %s (%s)", ct.name(), ct.ref())
		oldImages = append(oldImages, ct.Image)
		for _, child := range all {
			if m := child.networkMode(); m != "container:"+ct.ID && m != "container:"+ct.name() {
				continue
			}
			if pending[child.ID] {
				parentOf[child.ID] = "container:" + newID
				continue
			}
			if _, err := c.recreate(ctx, child, o, "container:"+newID); err != nil {
				rep.Failed++
				rep.logf("reattach %s to %s failed: %v", child.name(), ct.name(), err)
			} else {
				rep.logf("reattached %s to the new %s", child.name(), ct.name())
			}
		}
	}
	if o.Cleanup {
		for _, id := range oldImages {
			// 409: still used by another container; that is fine.
			if err := c.do(ctx, http.MethodDelete, "/images/"+id, nil, nil); err == nil {
				rep.logf("removed old image %.19s", id)
			} else if !isStatus(err, http.StatusConflict) && !isStatus(err, http.StatusNotFound) {
				rep.logf("removing old image %.19s failed: %v", id, err)
			}
		}
	}
	return rep, nil
}

// recreate replaces ct with a container from its image reference, keeping
// its configuration, networks and volumes. The old container is renamed and
// kept until the new one runs; any failure restores it.
func (c *client) recreate(ctx context.Context, ct container, o Options, networkMode string) (string, error) {
	cfg := createConfig(ct, c.imageConfig(ctx, ct.Image))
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
	first, rest := endpoints(ct, mode)
	if first != "" {
		cfg["NetworkingConfig"] = map[string]any{"EndpointsConfig": map[string]any{first: cleanEndpoint(ct.NetworkSettings.Networks[first], ct.ID)}}
	}
	cfg["HostConfig"] = hc

	wasRunning := ct.State.Running
	if wasRunning {
		q := "?t=" + strconv.Itoa(int(o.StopTimeout.Seconds()))
		if sig := ct.labels()[labelStopSignal]; sig != "" {
			q += "&signal=" + url.QueryEscape(sig)
		}
		if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/stop"+q, nil, nil); err != nil {
			return "", fmt.Errorf("stop: %w", err)
		}
	}
	restore := func() {
		// Background context: a cancelled job must still put the old container back.
		bg, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_ = c.do(bg, http.MethodPost, "/containers/"+ct.ID+"/rename?name="+url.QueryEscape(ct.name()), nil, nil)
		if wasRunning {
			_ = c.do(bg, http.MethodPost, "/containers/"+ct.ID+"/start", nil, nil)
		}
	}
	if err := c.do(ctx, http.MethodPost, "/containers/"+ct.ID+"/rename?name="+url.QueryEscape(ct.name()+oldSuffix), nil, nil); err != nil {
		if wasRunning {
			_ = c.do(context.Background(), http.MethodPost, "/containers/"+ct.ID+"/start", nil, nil)
		}
		return "", fmt.Errorf("rename: %w", err)
	}
	var created struct {
		ID string `json:"Id"`
	}
	if err := c.do(ctx, http.MethodPost, "/containers/create?name="+url.QueryEscape(ct.name()), cfg, &created); err != nil {
		restore()
		return "", fmt.Errorf("create: %w", err)
	}
	discard := func(err error) (string, error) {
		bg, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		_ = c.do(bg, http.MethodDelete, "/containers/"+created.ID+"?force=1", nil, nil)
		restore()
		return "", err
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
		if err := c.verify(ctx, created.ID); err != nil {
			return discard(fmt.Errorf("%w; restored the old container", err))
		}
	}
	if err := c.do(ctx, http.MethodDelete, "/containers/"+ct.ID+"?force=1", nil, nil); err != nil {
		return created.ID, fmt.Errorf("updated, but removing the old container failed: %w", err)
	}
	return created.ID, nil
}

// verify waits until a started container is healthy, or still running after
// minRunTime when it has no health check.
func (c *client) verify(ctx context.Context, id string) error {
	start := time.Now()
	for {
		ct, err := c.inspect(ctx, id)
		if err != nil {
			return fmt.Errorf("inspect new container: %w", err)
		}
		if !ct.State.Running {
			return fmt.Errorf("new container stopped (exit code %d)", ct.State.ExitCode)
		}
		elapsed := time.Since(start)
		switch {
		case ct.State.Health == nil && elapsed >= minRunTime:
			return nil
		case ct.State.Health != nil && ct.State.Health.Status == "healthy":
			return nil
		case ct.State.Health != nil && ct.State.Health.Status == "unhealthy":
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
	if h, _ := cfg["Hostname"].(string); h != "" && strings.HasPrefix(ct.ID, h) {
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
func cleanEndpoint(ep map[string]any, oldID string) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"IPAMConfig", "Links", "DriverOpts", "MacAddress"} {
		if v, ok := ep[k]; ok && v != nil && v != "" {
			out[k] = v
		}
	}
	if aliases, ok := ep["Aliases"].([]any); ok {
		var keep []any
		for _, a := range aliases {
			if s, _ := a.(string); s != "" && !strings.HasPrefix(oldID, s) {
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
