package hostmap

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"fmt"
	"net"
	"sort"
	"strings"
	"time"
)

// UAC can leave the initial observation stale. The elevated helper knows
// only the digest, never the approval value. A different local listener
// cannot authorize a write if the parent exits. No caller data is executed.
type recheck struct {
	listener *net.TCPListener
	key      [32]byte
	snapshot string
	expires  time.Time
}

func interfaces() (string, error) {
	links, err := net.Interfaces()
	if err != nil {
		return "", err
	}
	var entries []string
	for _, link := range links {
		if link.Flags&net.FlagUp == 0 || link.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, err := link.Addrs()
		if err != nil {
			return "", err
		}
		for _, a := range addrs {
			entries = append(entries, fmt.Sprint(link.Index, "/", link.HardwareAddr, "/", link.Flags, "/", a))
		}
	}
	sort.Strings(entries)
	if len(entries) == 0 {
		return "", errors.New("no active network")
	}
	return strings.Join(entries, "\n"), nil
}

func newRecheck() (*recheck, error) {
	s, err := interfaces()
	if err != nil {
		return nil, err
	}
	l, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
	if err != nil {
		return nil, err
	}
	r := &recheck{listener: l, snapshot: s, expires: time.Now().Add(90 * time.Second)}
	rand.Read(r.key[:])
	return r, nil
}

func (r *recheck) directive() string {
	return fmt.Sprintf("$port=%d;$proof='%x';\n", r.listener.Addr().(*net.TCPAddr).Port, sha256.Sum256(r.key[:]))
}

// Called only after ShellExecuteExW returns with the approved child.
func (r *recheck) confirm(ctx context.Context, snapshot func() (string, error), probe func(context.Context) bool) {
	defer r.listener.Close()
	if r.listener.SetDeadline(time.Now().Add(8*time.Second)) != nil {
		return
	}
	conn, err := r.listener.AcceptTCP()
	if err != nil {
		return
	}
	defer conn.Close()
	same := func() bool {
		current, e := snapshot()
		return e == nil && current == r.snapshot && time.Now().Before(r.expires) && ctx.Err() == nil
	}
	if !same() || !probe(ctx) || !same() {
		return
	}
	if conn.SetWriteDeadline(time.Now().Add(time.Second)) == nil {
		_, _ = conn.Write(r.key[:])
	}
}
