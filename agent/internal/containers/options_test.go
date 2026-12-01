package containers

import (
	"testing"
	"time"
)

func TestParseOptions(t *testing.T) {
	d := ParseOptions(nil, false)
	if !d.Cleanup || !d.IncludeStopped || d.ReviveStopped || d.LabelEnable || d.StopTimeout != 300*time.Second || d.CheckOnly {
		t.Fatalf("defaults: %+v", d)
	}
	o := ParseOptions([]string{"cleanup=false", "revive_stopped=1", "label_enable=true", "stop_timeout=30", "include_stopped=false", "bogus=1", "stop_timeout=99999", "noequals"}, true)
	if o.Cleanup || !o.ReviveStopped || !o.LabelEnable || o.IncludeStopped || o.StopTimeout != 30*time.Second || !o.CheckOnly {
		t.Fatalf("parsed: %+v", o)
	}
}
