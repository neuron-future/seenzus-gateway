package panther

import "time"

const duration = 10 * time.Minute

type windowSchedule struct {
	started bool
	last    time.Time
	setup   func() (func() bool, Provision)
	wired   func(Provision) bool
	serve   func(time.Time, func() bool, Provision)
}

// Read requests before trying the wired flow, including ones issued while the
// engine was starting. A request arriving during serve is handled on the next
// check. Neither delayed handling nor restart extends the original deadline.
func (s *windowSchedule) check(now, when time.Time) {
	deadline := when.Add(duration)
	manual := when.After(s.last) && !when.After(now) && deadline.After(now)
	if manual {
		s.last = when
	} else if s.started {
		return
	} else {
		deadline = now.Add(duration)
	}
	s.started = true
	active, provision := s.setup()
	if active() && (manual || !s.wired(provision)) {
		s.serve(deadline, active, provision)
	}
}
