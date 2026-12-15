package panther

import (
	"testing"
	"time"
)

func TestWindowSchedule(t *testing.T) {
	now := time.Now()
	request := now.Add(-3 * time.Minute)
	var windows []time.Time
	var wired int
	available := true
	newSchedule := func() *windowSchedule {
		return &windowSchedule{
			setup: func() (func() bool, Provision) { return func() bool { return available }, nil },
			wired: func(Provision) bool { wired++; return true },
			serve: func(d time.Time, _ func() bool, _ Provision) { windows = append(windows, d) },
		}
	}
	s := newSchedule()
	s.check(now, request)
	s.check(now.Add(time.Second), request)
	s = newSchedule()
	s.check(now.Add(2*time.Minute), request)
	if wired != 0 || len(windows) != 2 || windows[0] != request.Add(duration) || windows[1] != windows[0] {
		t.Fatal("cold start or restart renewed request")
	}
	later := now.Add(time.Minute)
	s.check(request.Add(duration), later)
	if len(windows) != 3 || windows[2] != later.Add(duration) {
		t.Fatal("delayed request renewed")
	}
	available = false
	s.check(now.Add(duration), now.Add(3*time.Minute))
	available = true
	s.check(now.Add(duration), now.Add(3*time.Minute))
	if len(windows) != 3 {
		t.Fatal("replayed blocked request")
	}
	newSchedule().check(now, now.Add(-duration))
	newSchedule().check(now, now.Add(time.Hour))
	if wired != 2 || len(windows) != 3 {
		t.Fatal("invalid marker overrode wired flow")
	}
}
