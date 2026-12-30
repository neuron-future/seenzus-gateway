package seenzus

import (
	"context"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/pool"
)

type localReceipt struct {
	Ticket     string `json:"ticket"`
	Operation  string `json:"operationId"`
	OccurredAt int64  `json:"occurredAt"`
	Outcome    string `json:"outcome"`
}

type localDelivery struct {
	receipt localReceipt
	retry   time.Time
	backoff time.Duration
}

type localAttempt struct {
	entity, state, updated string
	until                  time.Time
	done                   chan struct{}
}

// State events can arrive before the POST response. Only attribute the exact
// observed update to this operation. A failed write cannot mask a manual change.
func (s *localServer) commandState(entity, state, updated string) bool {
	return s.commandStateContext(s.ctx, entity, state, updated)
}

func (s *localServer) commandStateContext(ctx context.Context, entity, state, updated string) bool {
	matched, _ := s.commandStateAbort(ctx, nil, entity, state, updated)
	return matched
}

func (s *localServer) commandStateAbort(ctx context.Context, wake <-chan struct{}, entity, state, updated string) (matched, woke bool) {
	if updated == "" {
		return false, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for id, a := range s.commands {
		domain, _, _ := strings.Cut(entity, ".")
		if a.entity != entity || !pool.PowerStateMatches(domain, a.state, state) || !time.Now().Before(a.until) {
			continue
		}
		s.mu.Unlock()
		select {
		case <-a.done:
		case <-wake:
			s.mu.Lock()
			return false, true
		case <-ctx.Done():
			s.mu.Lock()
			return false, false
		case <-s.ctx.Done():
			s.mu.Lock()
			return false, false
		}
		s.mu.Lock()
		if s.commands[id] == a && a.state == state && a.updated == updated {
			delete(s.commands, id)
			return true, false
		}
	}
	return false, false
}

func (s *localServer) abandon(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.receipts, id)
}

func (s *localServer) record(r localReceipt) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.receipts[r.Operation]; d != nil && s.active() {
		d.receipt = r
		select {
		case s.wake <- struct{}{}:
		default:
		}
	}
}

// A broker PUBACK is not an application acknowledgement. Keep the ticket
// until the server has durably recorded this operation or 24 hours elapse.
func (c *Connector) localAck(ctx context.Context, b Binding, body object) response {
	s := c.local.Load()
	if s == nil || !c.trustedGateway(b) || s.binding != b || !s.active() || ctx.Err() != nil {
		return denied(403, "LAN unavailable")
	}
	id := str(body["operationId"])
	if len(body) != 1 || localHex(id, 16) == nil {
		return denied(400, "Invalid LAN acknowledgement")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d := s.receipts[id]; d != nil && d.backoff > 0 {
		delete(s.receipts, id)
	}
	return response{outcome: outcome{Status: 200, Data: object{"operationId": id}}}
}

// Schedule each delivery independently so one invalidated ticket cannot
// block later operations. Never hold the lock while publishing.
func (s *localServer) nextReceipt(now time.Time) (localReceipt, time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wait := time.Minute
	for id, d := range s.receipts {
		if !now.Before(s.operations[id]) || d.receipt.Operation != "" && now.UnixMilli()-d.receipt.OccurredAt >= 86400000 {
			delete(s.receipts, id)
			continue
		}
		if d.receipt.Operation == "" {
			continue
		}
		if now.Before(d.retry) {
			wait = min(wait, d.retry.Sub(now))
			continue
		}
		d.backoff = min(time.Minute, max(time.Second, 2*d.backoff))
		d.retry = now.Add(d.backoff)
		return d.receipt, 0
	}
	return localReceipt{}, wait
}

func (s *localServer) flush(ctx context.Context, send func(localReceipt) bool) {
	for ctx.Err() == nil && s.active() {
		r, delay := s.nextReceipt(time.Now())
		if delay == 0 {
			if send(r) {
				continue
			}
			delay = time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		case <-time.After(delay):
		}
	}
}
