package seenzus

import (
	"net"
	"os"
	"sync"
	"time"
)

// Paho serializes WebSocket writes, but its publisher sets and clears the
// Gorilla writer's deadline concurrently with keepalive writes. Gorilla also
// reapplies that field to the socket on every fragment. Leave the field alone
// and enforce one absolute net.Conn deadline across pending and future writes.
// A ping neither consumes nor restarts the publisher's budget.
type mqttWebsocket struct {
	net.Conn
	mu       sync.Mutex // never held during I/O or while waiting for Paho's writer
	deadline time.Time
	timer    *time.Timer
	pending  int
	timedOut bool
}

func (c *mqttWebsocket) UnderlyingConn() net.Conn {
	return c.Conn.(interface{ UnderlyingConn() net.Conn }).UnderlyingConn()
}

func (c *mqttWebsocket) SetDeadline(d time.Time) error {
	if err := c.Conn.SetReadDeadline(d); err != nil {
		return err
	}
	return c.SetWriteDeadline(d)
}

func (c *mqttWebsocket) SetWriteDeadline(d time.Time) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.deadline = d
	c.armLocked()
	return nil
}

func (c *mqttWebsocket) armLocked() {
	if c.pending == 0 || c.deadline.IsZero() || c.timedOut {
		if c.timer != nil {
			c.timer.Stop()
		}
		return
	}
	if c.timer == nil {
		c.timer = time.AfterFunc(time.Until(c.deadline), c.expire)
	} else {
		c.timer.Reset(time.Until(c.deadline))
	}
}

func (c *mqttWebsocket) expire() {
	c.mu.Lock()
	// Stop/Reset may race an already scheduled callback.
	if c.pending == 0 || c.deadline.IsZero() || time.Now().Before(c.deadline) || c.timedOut {
		c.mu.Unlock()
		return
	}
	c.timedOut = true
	c.mu.Unlock()
	// A timed-out WebSocket write is terminal. Interrupt even a stalled TLS
	// write without acquiring a writer lock or attempting a close handshake.
	_ = transportSocket(c).Close()
}

func (c *mqttWebsocket) Write(p []byte) (int, error) {
	c.mu.Lock()
	if c.timedOut || !c.deadline.IsZero() && !time.Now().Before(c.deadline) {
		c.mu.Unlock()
		return 0, os.ErrDeadlineExceeded
	}
	c.pending++
	if c.pending == 1 {
		c.armLocked()
	}
	c.mu.Unlock()

	n, err := c.Conn.Write(p)

	c.mu.Lock()
	c.pending--
	if c.pending == 0 && c.timer != nil {
		c.timer.Stop()
	}
	if c.timedOut {
		err = os.ErrDeadlineExceeded
	}
	c.mu.Unlock()
	return n, err
}
