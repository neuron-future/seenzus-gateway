package xiaomi

import (
	"bufio"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"time"
)

func privateLAN() net.IP {
	ifaces, err := net.Interfaces()
	if err != nil {
		return nil
	}
	var selected net.IP
	candidates := 0
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		candidates++
		if candidates > 1 {
			return nil
		}
		addrs, err := iface.Addrs()
		if err != nil {
			return nil
		}
		for _, addr := range addrs {
			ip, _, e := net.ParseCIDR(addr.String())
			if e != nil || ip.To4() == nil || !ip.IsPrivate() {
				continue
			}
			if selected != nil {
				return nil
			}
			selected = ip.To4()
		}
	}
	return selected
}

// The first cancellation cause is shared by the startup and runtime paths.
// Record a verified cause before stopping a publisher or closing its channel.
type aliasPublisher func(context.Context, net.IP, context.CancelCauseFunc) (<-chan struct{}, bool)

var (
	errLANConflict = errors.New("conflicting callback name")
	errNoAlias     = errors.New("local callback name unavailable")
)

func aliasReason(ctx context.Context) string {
	switch context.Cause(ctx) {
	case errLANConflict:
		return "lan_conflict"
	case errNoAlias:
		return "no_local_alias"
	default:
		return "listener_failed"
	}
}

func publishAlias(ctx context.Context, ip net.IP, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
	// An explicit loopback assignment does not require LAN publication.
	if ip.IsLoopback() {
		return watchAssignment(ctx, ip, func(_ context.Context, expected net.IP) bool {
			if !configuredAddress(privateLAN()).Equal(expected) {
				fail(errNoAlias)
				return false
			}
			return true
		})
	}
	assigned := func() bool {
		lan := privateLAN()
		return ip.Equal(lan) && (machineOwnsName(ctx) || configuredAddress(lan).Equal(ip))
	}
	return publishAssigned(ctx, ip, fail, assigned, resolveCallback)
}

type aliasCheck struct {
	ip       net.IP
	assigned func() bool
	resolve  func(context.Context) []net.IPAddr
	fail     context.CancelCauseFunc
}

func (a aliasCheck) verify(ctx context.Context) ([]net.IPAddr, bool) {
	if !a.assigned() {
		a.fail(errNoAlias)
		return nil, false
	}
	answers := a.resolve(ctx)
	if foreignRoute(answers, a.ip) {
		a.fail(errLANConflict)
		return nil, false
	}
	return answers, ctx.Err() == nil
}

func publishAssigned(ctx context.Context, ip net.IP, fail context.CancelCauseFunc, assigned func() bool, resolve func(context.Context) []net.IPAddr) (<-chan struct{}, bool) {
	check := aliasCheck{ip, assigned, resolve, fail}
	answers, ok := check.verify(ctx)
	if !ok {
		return nil, false
	}
	if program := bonjourProgram(); program != "" {
		stillOwned := func() bool { _, ok := check.verify(ctx); return ok }
		return registerBonjour(ctx, ip, interfaceIndex(ip), program, exec.CommandContext, stillOwned, fail)
	}
	if machineOwnsName(ctx) && matchesOwnAddresses(answers, ip) {
		return watchAssignment(ctx, ip, func(ctx context.Context, expected net.IP) bool {
			answers, ok := check.verify(ctx)
			if ok && !matchesOwnAddresses(answers, expected) {
				fail(errNoAlias)
				return false
			}
			return ok
		})
	}
	// Host identity and both address-family probes must precede registration.
	if runtime.GOOS != "linux" {
		fail(errNoAlias)
		return nil, false
	}
	if _, err := exec.LookPath("avahi-publish-address"); err != nil {
		fail(errNoAlias)
		return nil, false
	}
	life, stop := context.WithCancel(ctx)
	ended, ok := publishWith(life, ip, exec.CommandContext, fail)
	if !ok {
		stop()
		return nil, false
	}
	go check.monitor(life, stop, ended)
	return ended, true
}

func (check aliasCheck) monitor(life context.Context, stop context.CancelFunc, ended <-chan struct{}) {
	defer stop()
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ended:
			return
		case <-life.Done():
			return
		case <-ticker.C:
			if _, ok := check.verify(life); !ok {
				return
			}
		}
	}
}

// LC_ALL=C: Avahi reports a conflict directly, or after an operation prefix
// such as "Failed to add address:". Do not classify arbitrary process errors.
var avahiNameConflict = regexp.MustCompile(`(?i)(?:^|:\s*)(?:host name conflict|(?:local )?name collision)(?:$|[.,:!]| (?:for|on|with)\b)`)

func publishWith(ctx context.Context, ip net.IP, command func(context.Context, string, ...string) *exec.Cmd, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
	// An existing identical record can coalesce without a collision. Refuse a
	// name that already resolves, even when it happens to resolve to our IP.
	for _, family := range []string{"-4", "-6"} {
		probe, end := context.WithTimeout(ctx, 7*time.Second)
		query := command(probe, "avahi-resolve-host-name", family, "homeassistant.local")
		query.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
		out, err := query.CombinedOutput()
		timedOut := probe.Err() != nil
		end()
		if !timedOut && err == nil {
			// Refuse all successful lookups. Only a positive, parsed foreign
			// address for the exact callback name establishes a conflict.
			for _, line := range strings.Split(string(out), "\n") {
				fields := strings.Fields(line)
				if len(fields) != 2 || !sameName(fields[0]) {
					continue
				}
				addr, e := netip.ParseAddr(fields[1])
				if e == nil && foreignRoute([]net.IPAddr{{IP: net.IP(addr.AsSlice())}}, ip) {
					fail(errLANConflict)
					break
				}
			}
		}
		if timedOut || err == nil || !strings.Contains(string(out), "Timeout reached") {
			return nil, false
		}
	}
	life, cancel := context.WithCancel(ctx)
	cmd := command(life, "avahi-publish-address", "--no-reverse", "homeassistant.local", ip.String())
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANG=C")
	stderr, e := cmd.StderrPipe()
	if e != nil {
		cancel()
		return nil, false
	}
	if e = cmd.Start(); e != nil {
		cancel()
		return nil, false
	}
	ready := make(chan bool, 1)
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		defer cancel()
		scanner := bufio.NewScanner(stderr)
		established := false
		for scanner.Scan() {
			line := scanner.Text()
			if !established && line == "Established under name 'homeassistant.local'" {
				established = true
				ready <- true
				continue
			}
			// Publish the cause before cancellation or closing ended can wake
			// either the startup waiter or the active listener.
			if avahiNameConflict.MatchString(strings.TrimSpace(line)) {
				fail(errLANConflict)
			}
			// Any error, collision / renaming, or daemon disconnect revokes the alias.
			cancel()
			break
		}
		_ = cmd.Wait()
	}()
	select {
	case <-ready:
		return ended, true
	case <-ended:
		cancel()
		return nil, false
	case <-ctx.Done():
		cancel()
		return nil, false
	case <-time.After(5 * time.Second):
		cancel()
		return nil, false
	}
}
