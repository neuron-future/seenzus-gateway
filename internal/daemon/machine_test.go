package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestNoSystemBootstrap(t *testing.T) {
	s, _ := entryFixture(t)
	s.root = "/var/lib/seenzus-gateway"
	if runtime.GOOS == "windows" {
		s.root = filepath.Join(os.Getenv("ProgramFiles"), "seenzus-gateway", "data")
	}
	r := entryReq(localOrigin, "/api/web/local-bootstrap", map[string]string{}, true)
	if !s.loopbackSocket(r, true) {
		t.Fatal("machine loopback excluded from authenticated admin status")
	}
	if s.localSocket(r) {
		t.Fatal("machine-wide autologin")
	}
	if w := entryResponse(s, r); w.Code != 403 {
		t.Fatal(w.Code)
	}
}
