package hostmap

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestManagedHosts(t *testing.T) {
	for _, raw := range []string{"", "\xef\xbb\xbf# windows\r\n127.0.0.1 localhost", "::1 localhost\n", "# " + line + "\r\n"} {
		added, status := rewrite([]byte(raw), false)
		same, _ := rewrite(added, false)
		restored, _ := rewrite(added, true)
		if status != "added" || string(restored) != raw || string(same) != string(added) {
			t.Fatal("non reversible hosts change")
		}
	}
	for _, raw := range []string{"::1 HomeAssistant.Local.", "127.0.0.1 localhost homeassistant.local", "192.168.1.8 homeassistant.local # managed by seenzus-gateway"} {
		if got, s := rewrite([]byte(raw), false); !strings.HasPrefix(s, "skipped") || string(got) != raw {
			t.Fatal("unmanaged conflict")
		}
		got, _ := rewrite([]byte(line+"\n"+raw), true)
		if string(got) != raw {
			t.Fatal("removed unmanaged entry")
		}
	}
}
func TestUnsafeHosts(t *testing.T) {
	p := filepath.Join(t.TempDir(), "hosts")
	if err := os.WriteFile(p, []byte("original"), 0600); err != nil {
		t.Fatal(err)
	}
	if s, e := edit(t.Context(), p, false, func(context.Context) bool { return false }, os.Rename, nil); e != nil || !strings.HasPrefix(s, "skipped") {
		t.Fatal("ignored conflict")
	}
	if conflict(net.ParseIP("198.19.1.1")) || !conflict(net.ParseIP("198.20.1.1")) || !conflict(net.ParseIP("fe80::1")) {
		t.Fatal("proxy filter")
	}
	if err := os.Symlink(p, p+".link"); err != nil {
		t.Skip("symlink privilege unavailable")
	}
	if _, e := edit(t.Context(), p+".link", true, nil, os.Rename, nil); e == nil {
		t.Fatal("accepted linked hosts")
	}
}
