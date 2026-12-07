package containers

import (
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ValidName matches the container names the controller may send (only=,
// exclude=). The server checks the same pattern; neither "=" nor anything
// else that separates options can appear in a name.
var ValidName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,127}$`)

// ParseOptions reads "key=value" entries the controller sends in the signed
// command (keep, cleanup, include_stopped, revive_stopped, label_enable,
// stop_timeout in seconds, only and exclude with a container name; exclude
// may repeat). Unknown keys and bad values are ignored; absent keys keep the
// defaults, which match the Watchtower setup rpatch replaces. keep= (newer
// controllers) wins over cleanup= (older ones: true removes the replaced
// image at once, false keeps every image).
func ParseOptions(entries []string, checkOnly bool) Options {
	o := Options{Keep: 1, IncludeStopped: true, StopTimeout: 300 * time.Second, CheckOnly: checkOnly}
	keepSet := false
	for _, e := range entries {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		b, berr := strconv.ParseBool(v)
		switch k {
		case "keep":
			if n, err := strconv.Atoi(v); err == nil && n >= 0 && n <= 5 {
				o.Keep, keepSet = n, true
			}
		case "cleanup":
			if berr == nil && !keepSet {
				o.Keep = map[bool]int{true: 0, false: -1}[b]
			}
		case "include_stopped":
			if berr == nil {
				o.IncludeStopped = b
			}
		case "revive_stopped":
			if berr == nil {
				o.ReviveStopped = b
			}
		case "label_enable":
			if berr == nil {
				o.LabelEnable = b
			}
		case "stop_timeout":
			if n, err := strconv.Atoi(v); err == nil && n >= 1 && n <= 3600 {
				o.StopTimeout = time.Duration(n) * time.Second
			}
		case "only":
			// A bad name must match nothing: never fall back to "all containers".
			if o.Only = "?"; ValidName.MatchString(v) {
				o.Only = v
			}
		case "exclude":
			if ValidName.MatchString(v) {
				if o.Exclude == nil {
					o.Exclude = map[string]bool{}
				}
				o.Exclude[v] = true
			}
		}
	}
	return o
}
