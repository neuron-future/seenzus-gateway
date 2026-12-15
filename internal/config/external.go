package config

import (
	"context"
	"net"
	"os"
	"runtime"
	"time"
)

// Only the dedicated Linux Compose container uses the external lifecycle.
func ExternalEngine(root string) bool {
	return runtime.GOOS == "linux" && root == "/var/lib/seenzus-gateway" && os.Getenv("SEENZUS_GATEWAY_EXTERNAL_ENGINE") == "1"
}

// SocketDial never falls back to a host TCP listener, including during restart.
func SocketDial(ctx context.Context, network, addr string) (net.Conn, error) {
	return (&net.Dialer{Timeout: 5 * time.Second}).DialContext(ctx, "unix", "/run/seenzus-gateway/engine.sock")
}
