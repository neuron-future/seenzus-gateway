package xiaomi

import (
	"bufio"
	"context"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/hostmap"
)

const localName = "homeassistant.local"

func sameName(s string) bool {
	return strings.EqualFold(strings.TrimSuffix(s, "."), localName)
}

// A hosts entry is an explicit, local administrator assignment. Only accept a
// single unambiguous IPv4 mapping to a listener we could actually bind.
func hostAssignment(r io.Reader, lan net.IP) net.IP {
	var selected net.IP
	scanner := bufio.NewScanner(io.LimitReader(r, 1<<20+1))
	first := true
	for scanner.Scan() {
		line, _, _ := strings.Cut(scanner.Text(), "#")
		if first {
			line = strings.TrimPrefix(line, "\ufeff")
			first = false
		}
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		for _, name := range fields[1:] {
			if !sameName(name) {
				continue
			}
			ip := net.ParseIP(fields[0]).To4()
			if ip == nil || !ip.Equal(net.IPv4(127, 0, 0, 1)) && !ip.Equal(lan) || selected != nil && !ip.Equal(selected) {
				return nil
			}
			selected = ip
		}
	}
	if scanner.Err() != nil {
		return nil
	}
	return selected
}

func configuredAddress(lan net.IP) net.IP {
	if root := os.Getenv("SEENZUS_GATEWAY_INSTALL_SANDBOX"); root != "" {
		if !hostmap.Sandbox(root) || filepath.Join(root, "data") != os.Getenv("SEENZUS_GATEWAY_HOME") {
			return nil
		}
		// Isolated installs exercise the same parser with loopback only.
		return assignmentFile(filepath.Join(root, "hosts"), nil)
	}
	path := "/etc/hosts"
	if runtime.GOOS == "windows" {
		system := os.Getenv("SystemRoot")
		if !filepath.IsAbs(system) {
			return nil
		}
		path = filepath.Join(system, "System32", "drivers", "etc", "hosts")
	}
	return assignmentFile(path, lan)
}
func assignmentFile(path string, lan net.IP) net.IP {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Size() > 1<<20 {
		return nil
	}
	return hostAssignment(f, lan)
}

func machineOwnsName(ctx context.Context) bool {
	name, err := os.Hostname()
	if runtime.GOOS == "darwin" {
		// Bonjour's LocalHostName is separate from the Unix host name.
		probe, stop := context.WithTimeout(ctx, time.Second)
		defer stop()
		raw, e := exec.CommandContext(probe, "/usr/sbin/scutil", "--get", "LocalHostName").Output()
		if e != nil {
			return false
		}
		name, err = strings.TrimSpace(string(raw)), nil
	}
	return err == nil && (strings.EqualFold(name, "homeassistant") || sameName(name))
}

func callbackAddress(ctx context.Context) net.IP {
	lan := privateLAN()
	if ip := configuredAddress(lan); ip != nil {
		return ip
	}
	if os.Getenv("SEENZUS_GATEWAY_INSTALL_SANDBOX") != "" {
		return nil
	}
	if machineOwnsName(ctx) {
		return lan
	}
	return nil
}

func matchesOwnAddresses(answers []net.IPAddr, expected net.IP) bool {
	if len(answers) == 0 {
		return false
	}
	for _, answer := range answers {
		// A benchmark-range address can be a proxy's synthetic answer. It is
		// neither evidence of an owner nor a usable route to this listener.
		if !answer.IP.Equal(expected) {
			return false
		}
	}
	return true
}

func resolveCallback(ctx context.Context) []net.IPAddr {
	probe, stop := context.WithTimeout(ctx, 2*time.Second)
	defer stop()
	answers, err := net.DefaultResolver.LookupIPAddr(probe, localName+".")
	if err != nil {
		return nil
	}
	return answers
}

func proxyAddress(ip net.IP) bool {
	v4 := ip.To4()
	return v4 != nil && v4[0] == 198 && (v4[1] == 18 || v4[1] == 19)
}

func foreignRoute(answers []net.IPAddr, expected net.IP) bool {
	for _, answer := range answers {
		if !answer.IP.Equal(expected) && !proxyAddress(answer.IP) {
			return true
		}
	}
	return false
}

func watchAssignment(ctx context.Context, ip net.IP, matches func(context.Context, net.IP) bool) (<-chan struct{}, bool) {
	if !matches(ctx, ip) {
		return nil, false
	}
	ended := make(chan struct{})
	go func() {
		defer close(ended)
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if !matches(ctx, ip) {
					return
				}
			}
		}
	}()
	return ended, true
}

// A missing local alias says nothing about other responders. Check both the
// resolver and mDNS, even when a proxy synthesizes a benchmark-range address.
func callbackConflict(ctx context.Context) bool {
	if os.Getenv("SEENZUS_GATEWAY_INSTALL_SANDBOX") != "" {
		return false
	}
	addresses, err := net.InterfaceAddrs()
	if err != nil {
		return false
	}
	return probeConflict(ctx, addresses, resolveCallback, hostmap.MulticastConflict)
}

func probeConflict(ctx context.Context, addresses []net.Addr, resolve func(context.Context) []net.IPAddr, multicast func(context.Context, func(net.IP) bool) bool) bool {
	foreign := func(ip net.IP) bool {
		if ip.IsLoopback() || ip.IsUnspecified() || ip.IsMulticast() || proxyAddress(ip) {
			return false
		}
		for _, addr := range addresses {
			if own, ok := addr.(*net.IPNet); ok && own.IP.Equal(ip) {
				return false
			}
		}
		return true
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	results := make(chan bool, 2)
	go func() { results <- multicast(ctx, foreign) }()
	go func() {
		for _, a := range resolve(ctx) {
			if foreign(a.IP) {
				results <- true
				return
			}
		}
		results <- false
	}()
	for range 2 {
		select {
		case hit := <-results:
			if hit {
				return true
			}
		case <-ctx.Done():
			return false
		}
	}
	return false
}
