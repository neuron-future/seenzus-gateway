package engine

import (
	"golang.org/x/sys/windows"
	"testing"
)

func TestDockerACL(t *testing.T) {
	for _, tc := range []struct {
		sddl          string
		volume, allow bool
	}{
		{"O:BAD:P(A;;FA;;;BA)(A;;FA;;;SY)(A;;FRFX;;;BU)", false, true},
		{"O:BUD:P(A;;FA;;;BA)", false, false},
		{"O:BAD:P(A;;FW;;;BU)", false, false},
		{"O:BAD:P(A;;WD;;;BU)", false, false},
		{"O:BAD:P(A;;0x40;;;AU)", true, false},
		{"O:BAD:P(A;;0x4;;;AU)", true, true},
		{"O:BAD:P(A;OICIIO;FA;;;CO)", false, true},
		{"O:BAD:P(A;;GA;;;WD)", false, false},
	} {
		sd, err := windows.SecurityDescriptorFromString(tc.sddl)
		if err != nil {
			t.Fatal(tc.sddl, err)
		}
		if protectedDockerACL(sd, tc.volume) != tc.allow {
			t.Errorf("unexpected trust result for %s", tc.sddl)
		}
	}
}
