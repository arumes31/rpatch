package patching

import (
	"testing"
	"time"
)

func TestAutoUpdateDue(t *testing.T) {
	for _, c := range []struct {
		name  string
		st    RolloutStatus
		since time.Duration
		want  bool
	}{
		{"never ran", RolloutStatus{}, time.Minute, true},
		{"running", RolloutStatus{Running: true}, 24 * time.Hour, false},
		{"succeeded a moment ago", RolloutStatus{}, time.Second, true},
		{"failed a moment ago", RolloutStatus{Failed: "h1: timeout"}, time.Hour, false},
		{"failed long ago", RolloutStatus{Failed: "h1: timeout"}, autoUpdateRetry, true},
	} {
		if got := autoUpdateDue(c.st, c.since); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
