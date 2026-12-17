package patching

import (
	"testing"
	"time"
)

func TestAutoUpdateDue(t *testing.T) {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		name string
		st   RolloutStatus
		want bool
	}{
		{"never ran", RolloutStatus{}, true},
		{"running", RolloutStatus{Running: true}, false},
		{"succeeded a moment ago", RolloutStatus{failedAt: t0}, true},
		{"failed a moment ago", RolloutStatus{Failed: "h1: timeout", failedAt: t0.Add(-time.Hour)}, false},
		{"failed long ago", RolloutStatus{Failed: "h1: timeout", failedAt: t0.Add(-autoUpdateRetry)}, true},
	} {
		if got := autoUpdateDue(c.st, t0); got != c.want {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}
