package containers

import (
	"testing"
	"time"
)

func TestParseOptions(t *testing.T) {
	d := ParseOptions(nil, false)
	if d.Keep != 1 || !d.IncludeStopped || d.ReviveStopped || d.LabelEnable || d.StopTimeout != 300*time.Second || d.CheckOnly || d.Only != "" || d.Exclude != nil {
		t.Fatalf("defaults: %+v", d)
	}
	o := ParseOptions([]string{"cleanup=false", "revive_stopped=1", "label_enable=true", "stop_timeout=30", "include_stopped=false", "bogus=1", "stop_timeout=99999", "noequals",
		"only=web", "exclude=db", "exclude=cache.1", "exclude=../x"}, true)
	if o.Keep != -1 || !o.ReviveStopped || !o.LabelEnable || o.IncludeStopped || o.StopTimeout != 30*time.Second || !o.CheckOnly ||
		o.Only != "web" || len(o.Exclude) != 2 || !o.Exclude["db"] || !o.Exclude["cache.1"] {
		t.Fatalf("parsed: %+v", o)
	}
	// keep= wins over cleanup=, in any order (old controllers send only cleanup=).
	for _, opts := range [][]string{{"keep=3", "cleanup=true"}, {"cleanup=true", "keep=3"}} {
		if o := ParseOptions(opts, false); o.Keep != 3 {
			t.Fatalf("%v: keep %d", opts, o.Keep)
		}
	}
	if o := ParseOptions([]string{"cleanup=true"}, false); o.Keep != 0 {
		t.Fatalf("cleanup=true: keep %d", o.Keep)
	}
	if o := ParseOptions([]string{"keep=9"}, false); o.Keep != 1 {
		t.Fatalf("keep out of range: %d", o.Keep)
	}
}

func TestParseOptionsBadOnly(t *testing.T) {
	if o := ParseOptions([]string{"only=a b"}, false); o.Only == "" || ValidName.MatchString(o.Only) {
		t.Fatalf("a bad only= must not select all containers or a real name: %q", o.Only)
	}
}
