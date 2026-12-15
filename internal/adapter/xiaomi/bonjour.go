package xiaomi

import (
	"bufio"
	"context"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
)

func bonjourProgram() string {
	switch runtime.GOOS {
	case "darwin":
		return "/usr/bin/dns-sd"
	case "windows":
		// Bonjour for Windows is optional. Restrict discovery to its installed
		// program directories; never execute a tool from the current directory.
		for _, base := range []string{os.Getenv("ProgramFiles"), os.Getenv("ProgramFiles(x86)")} {
			if !filepath.IsAbs(base) {
				continue
			}
			for _, sub := range []string{"Bonjour", filepath.Join("Bonjour SDK", "bin")} {
				path := filepath.Join(base, sub, "dns-sd.exe")
				if info, e := os.Stat(path); e == nil && info.Mode().IsRegular() {
					return path
				}
			}
		}
	}
	return ""
}

func interfaceIndex(ip net.IP) int {
	ifaces, err := net.Interfaces()
	if err != nil {
		return 0
	}
	found := 0
	for _, iface := range ifaces {
		if iface.Flags&net.FlagUp == 0 || iface.Flags&net.FlagMulticast == 0 || iface.Flags&net.FlagLoopback != 0 {
			continue
		}
		addrs, e := iface.Addrs()
		if e != nil {
			return 0
		}
		for _, addr := range addrs {
			a, _, e := net.ParseCIDR(addr.String())
			if e == nil && a.Equal(ip) {
				if found != 0 {
					return 0
				}
				found = iface.Index
			}
		}
	}
	return found
}

// The host name must already be assigned to this machine by its OS or its
// administrator. Apple's dns-sd registers a unique A record through the system
// responder and reports record and service registration separately. The service
// registration alone is insufficient. All arguments are fixed or local metadata.
func registerBonjour(ctx context.Context, ip net.IP, index int, program string, command func(context.Context, string, ...string) *exec.Cmd, owned func() bool, fail context.CancelCauseFunc) (<-chan struct{}, bool) {
	if index <= 0 || ip.To4() == nil || program == "" || !owned() {
		return nil, false
	}
	life, stop := context.WithCancel(ctx)
	cmd := command(life, program, "-i", strconv.Itoa(index), "-P", "seenzus-gateway", "_seenzus-gateway._tcp", "local.", "8123", localName+".", ip.String())
	config.HideWindow(cmd)
	stdout, e := cmd.StdoutPipe()
	if e != nil {
		stop()
		return nil, false
	}
	cmd.Stderr = cmd.Stdout
	if e = cmd.Start(); e != nil {
		stop()
		return nil, false
	}
	ended := make(chan struct{})
	ready := make(chan struct{})
	go func() {
		defer close(ended)
		defer stop()
		scan := bufio.NewScanner(stdout)
		record, service := false, false
		for scan.Scan() {
			line := scan.Text()
			switch {
			case strings.HasSuffix(line, "Got a reply for record "+localName+".: Name now registered and active"):
				record = true
			case strings.HasSuffix(line, "Got a reply for service seenzus-gateway._seenzus-gateway._tcp.local.: Name now registered and active"):
				service = true
			case strings.Contains(line, "Got a reply for record "+localName+".: Name in use"):
				fail(errLANConflict)
				stop()
			case strings.Contains(line, "Got a reply") || strings.Contains(line, "Error") || strings.Contains(line, "error"):
				stop()
			}
			if life.Err() != nil {
				break
			}
			if record && service {
				select {
				case <-ready:
				default:
					close(ready)
				}
			}
		}
		stop()
		_ = cmd.Wait()
	}()
	select {
	case <-ready:
		if life.Err() == nil && owned() {
			go func() {
				tick := time.NewTicker(time.Second)
				defer tick.Stop()
				for {
					select {
					case <-life.Done():
						return
					case <-tick.C:
						if !owned() {
							stop()
							return
						}
					}
				}
			}()
			return ended, true
		}
	case <-ended:
	case <-ctx.Done():
	case <-time.After(5 * time.Second):
	}
	stop()
	return nil, false
}
