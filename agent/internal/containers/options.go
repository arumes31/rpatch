package containers

import (
	"strconv"
	"strings"
	"time"
)

// ParseOptions reads "key=value" entries the controller sends in the signed
// command (cleanup, include_stopped, revive_stopped, label_enable,
// stop_timeout in seconds). Unknown keys and bad values are ignored; absent
// keys keep the defaults, which match the Watchtower setup rpatch replaces.
func ParseOptions(entries []string, checkOnly bool) Options {
	o := Options{Cleanup: true, IncludeStopped: true, StopTimeout: 300 * time.Second, CheckOnly: checkOnly}
	for _, e := range entries {
		k, v, ok := strings.Cut(e, "=")
		if !ok {
			continue
		}
		b, berr := strconv.ParseBool(v)
		switch k {
		case "cleanup":
			if berr == nil {
				o.Cleanup = b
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
		}
	}
	return o
}
