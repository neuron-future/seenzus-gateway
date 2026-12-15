//go:build !windows

package cli

import (
	"os"
	"testing"
)

func testHandoffPermissions(t *testing.T, dir string, files map[string]bool) {
	t.Helper()
	st, e := os.Stat(dir)
	if e != nil || st.Mode().Perm() != 0700 {
		t.Fatal("handoff directory must have mode 0700")
	}
	for f := range files {
		st, e = os.Stat(f)
		if e != nil || st.Mode().Perm() != 0600 {
			t.Fatal("handoff file must have mode 0600")
		}
	}
}
