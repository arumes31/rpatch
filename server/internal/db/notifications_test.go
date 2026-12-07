package db

import "testing"

func TestClipKeepsWholeCharacters(t *testing.T) {
	if got := clip("aéé", 4); got != "aé" { // 'é' is 2 bytes; byte 4 is inside the second one
		t.Fatalf("clip: %q", got)
	}
	if got := clip("abc", 5); got != "abc" {
		t.Fatalf("short: %q", got)
	}
}

func TestWithDefaults(t *testing.T) {
	off := false
	n := Notifications{Events: map[string]EventRule{
		"disk_full":    {On: &off, Threshold: 80},
		"host_offline": {Threshold: -1},
		"unknown":      {Threshold: 3},
	}}.WithDefaults()
	if len(n.Events) != len(ConditionEvents) {
		t.Fatalf("events %+v", n.Events)
	}
	if r := n.Events["disk_full"]; *r.On || r.Threshold != 80 {
		t.Errorf("kept values changed: %+v", r)
	}
	if r := n.Events["host_offline"]; !*r.On || r.Threshold != 24 {
		t.Errorf("defaults not applied: %+v", r)
	}
	if r := n.Events["clock_skew"]; !*r.On || r.Threshold != 5 {
		t.Errorf("missing event: %+v", r)
	}
	if _, ok := n.Events["unknown"]; ok {
		t.Error("unknown event kept")
	}
}
