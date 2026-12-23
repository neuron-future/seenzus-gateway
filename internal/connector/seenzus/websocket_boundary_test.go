package seenzus

import (
	"errors"
	"io"
	"net"
	"os"
	"testing"
	"testing/synctest"
	"time"
)

// Model the two boundaries outside the socket. Gorilla reapplies its own
// deadline before every fragment. Hold the writer there, or hold its result
// after the final socket call while the reader reports a close.
type boundaryFrames struct {
	*websocketSocket
	pauseAt       int
	before, after chan struct{}
	readErr       error
}

func (c *boundaryFrames) Read(p []byte) (int, error) {
	if c.readErr != nil {
		err := c.readErr
		c.readErr = nil
		return 0, err
	}
	return c.websocketSocket.Read(p)
}

func (c *boundaryFrames) SetWriteDeadline(d time.Time) error { return c.setMQTTDeadline(d) }

func (c *boundaryFrames) SetDeadline(d time.Time) error {
	if err := c.SetReadDeadline(d); err != nil {
		return err
	}
	return c.SetWriteDeadline(d)
}

func (c *boundaryFrames) Write(p []byte) (int, error) {
	if c.after != nil {
		defer func() { <-c.after }()
	}
	for i := range p {
		if c.before != nil && i == c.pauseAt {
			<-c.before
		}
		_ = c.websocketSocket.SetWriteDeadline(time.Time{})
		if _, err := c.websocketSocket.Write(p[i : i+1]); err != nil {
			return i, err
		}
	}
	return len(p), nil
}

type boundarySocket struct {
	net.Conn
	allowClose chan struct{}
}

func (s *boundarySocket) Close() error {
	if s.allowClose != nil {
		<-s.allowClose
	}
	return s.Conn.Close()
}

func boundaryClient(t *testing.T, raw net.Conn, frames *boundaryFrames) (net.Conn, *mqttAttempt) {
	t.Helper()
	f := &transportFence{attempt: newAttempt(Binding{})}
	frames.websocketSocket = &websocketSocket{Conn: raw, attempt: f.attempt}
	return &fencedConn{Conn: frames, owner: f}, f.attempt
}

func TestMQTTWebsocketBoundaryLateWrite(t *testing.T) {
	for _, tc := range []struct {
		name  string
		pause int
	}{{"queued", 0}, {"fragment", 1}} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				raw := &boundarySocket{Conn: a, allowClose: make(chan struct{})}
				frames := &boundaryFrames{before: make(chan struct{}), pauseAt: tc.pause}
				c, _ := boundaryClient(t, raw, frames)
				if err := c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				received := make(chan int, 1)
				go func() { n, _ := io.Copy(io.Discard, b); received <- int(n) }()
				result := make(chan error, 1)
				go func() { _, err := c.Write(make([]byte, 2)); result <- err }()
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				// Let the next fragment through while the physical close is still held.
				close(frames.before)
				synctest.Wait()
				close(raw.allowClose)
				err := <-result
				_ = a.Close()
				if n := <-received; n != tc.pause || !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Fatalf("expected %d bytes before expiry, observed %d, timeout=%t", tc.pause, n, errors.Is(err, os.ErrDeadlineExceeded))
				}
			})
		})
	}
}

func TestMQTTWebsocketBoundaryCause(t *testing.T) {
	for _, first := range []string{"local", "peer"} {
		t.Run(first, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				frames := &boundaryFrames{after: make(chan struct{})}
				c, attempt := boundaryClient(t, a, frames)
				if first == "peer" {
					frames.readErr = io.ErrUnexpectedEOF
					if _, err := c.Read(make([]byte, 1)); !errors.Is(err, io.ErrUnexpectedEOF) {
						t.Fatal("missing peer error")
					}
				}
				if err := c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
					t.Fatal(err)
				}
				read, write := make(chan error, 1), make(chan error, 1)
				go func() { _, err := c.Read(make([]byte, 1)); read <- err }()
				go func() { _, err := c.Write(make([]byte, 1)); write <- err }()
				synctest.Wait()
				time.Sleep(time.Second)
				synctest.Wait()
				select {
				case err := <-read:
					if err == nil {
						t.Error("reader unexpectedly succeeded")
					}
				default:
					t.Error("reader not interrupted")
				}
				close(frames.after)
				if !errors.Is(<-write, os.ErrDeadlineExceeded) {
					t.Error("expected write timeout")
				}
				synctest.Wait()
				op, class := "write", "timeout"
				if first == "peer" {
					op, class = "read", "unexpected_eof"
				}
				if r := attempt.row; r.IO != op || r.Class != class {
					t.Fatalf("want %s/%s, got %s/%s", op, class, r.IO, r.Class)
				}
			})
		})
	}
}

// A control frame may impose an earlier deadline than the publisher.
// Clearing either source must not clear a simultaneous limit from the other.
func TestMQTTWebsocketBoundaryControl(t *testing.T) {
	for _, source := range []string{"control", "publish"} {
		t.Run(source, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				a, b := net.Pipe()
				defer a.Close()
				defer b.Close()
				s := &websocketSocket{Conn: a}
				earlier, later := s.SetWriteDeadline, s.setMQTTDeadline
				if source == "publish" {
					earlier, later = later, earlier
				}
				start := time.Now()
				if earlier(start.Add(time.Second)) != nil || later(start.Add(2*time.Second)) != nil {
					t.Fatal("set")
				}
				result := make(chan error, 1)
				go func() { _, err := s.Write(make([]byte, 1)); result <- err }()
				synctest.Wait()
				if later(time.Time{}) != nil {
					t.Fatal("clear")
				}
				select {
				case err := <-result:
					if !errors.Is(err, os.ErrDeadlineExceeded) || time.Since(start) != time.Second {
						t.Fatal("wrong deadline")
					}
				case <-time.After(3 * time.Second):
					t.Fatal("other deadline was lost")
				}
			})
		})
	}
}

func TestMQTTWebsocketBoundaryCompleted(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a, b := net.Pipe()
		defer a.Close()
		defer b.Close()
		frames := &boundaryFrames{after: make(chan struct{})}
		c, attempt := boundaryClient(t, a, frames)
		if err := c.SetWriteDeadline(time.Now().Add(time.Second)); err != nil {
			t.Fatal(err)
		}
		result := make(chan bool, 1)
		go func() { n, err := c.Write(make([]byte, 1)); result <- n == 1 && err == nil }()
		if _, err := io.ReadFull(b, make([]byte, 1)); err != nil {
			t.Fatal("missing byte")
		}
		synctest.Wait()
		time.Sleep(2 * time.Second)
		close(frames.after)
		if !<-result || attempt.row.IO != "none" {
			t.Fatal("completed write retroactively failed")
		}
	})
}
