package panther

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"syscall"
	"time"

	"github.com/godbus/dbus/v5"
)

func privateFile(name string) (*os.File, time.Time, error) {
	f, e := os.OpenFile(name, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if e != nil {
		return nil, time.Time{}, errDenied
	}
	st, e := f.Stat()
	if e != nil || !st.Mode().IsRegular() || st.Mode().Perm() != 0600 || st.Sys().(*syscall.Stat_t).Uid != 0 || st.Sys().(*syscall.Stat_t).Nlink != 1 || st.Size() > 512 {
		f.Close()
		return nil, time.Time{}, errDenied
	}
	return f, st.ModTime(), nil
}

func factory() (label, error) {
	f, _, e := privateFile("/etc/seenzus-gateway-panther.json")
	if e != nil {
		return label{}, e
	}
	defer f.Close()
	raw, e := io.ReadAll(io.LimitReader(f, 513))
	defer clear(raw)
	var l label
	if e != nil || len(raw) > 512 || json.Unmarshal(raw, &l) != nil || !l.valid() {
		return label{}, errDenied
	}
	return l, nil
}

func wired(parent context.Context, l label, provision Provision) bool {
	ctx, cancel := context.WithTimeout(parent, 10*time.Second)
	defer cancel()
	bus, err := dbus.ConnectSystemBus(dbus.WithContext(ctx))
	if err != nil {
		return false
	}
	defer bus.Close()
	n, err := managerClient(ctx, bus)
	if err != nil {
		return false
	}
	state, _ := n.property(ctx, manager, nm, "State").(uint32)
	if state < 60 {
		return false
	}
	_, err = provision(ctx, l.Environment, hex.EncodeToString(l.derive("claim")), func() error { return nil })
	return err == nil
}

func runWindow(ctx context.Context, l label, deadline time.Time, active func() bool, provision Provision) {
	// Daemon startup can precede BlueZ or NetworkManager. Retry transient
	// registration failures within this window only.
	for ctx.Err() == nil && time.Now().Before(deadline) && active() {
		if advertise(ctx, l, deadline, active, provision) == nil {
			return
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(5 * time.Second):
		}
	}
}

// Run is opt-in via the protected factory label. A fresh administrator
// request opens a new bounded window without restarting the daemon.
func Run(ctx context.Context, setup func() (func() bool, Provision)) {
	if os.Geteuid() != 0 {
		return
	}
	l, err := factory()
	if err != nil {
		return
	}
	schedule := windowSchedule{
		setup: setup,
		wired: func(p Provision) bool { return wired(ctx, l, p) },
		serve: func(deadline time.Time, active func() bool, p Provision) { runWindow(ctx, l, deadline, active, p) },
	}
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for ctx.Err() == nil {
		f, when, err := privateFile("/run/seenzus-gateway-panther-open")
		if err == nil {
			f.Close()
		}
		schedule.check(time.Now(), when)
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}
