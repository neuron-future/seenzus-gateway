//go:build windows

package cli

import (
	"testing"
	"unsafe"

	"golang.org/x/sys/windows"
)

func testHandoffPermissions(t *testing.T, dir string, files map[string]bool) {
	t.Helper()
	who, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	names := []string{dir}
	for file := range files {
		names = append(names, file)
	}
	for _, name := range names {
		sd, err := windows.GetNamedSecurityInfo(name, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil || acl == nil || acl.AceCount == 0 {
			t.Fatal("missing restricted DACL")
		}
		for i := uint16(0); i < acl.AceCount; i++ {
			var ace *windows.ACCESS_ALLOWED_ACE
			if err := windows.GetAce(acl, uint32(i), &ace); err != nil {
				t.Fatal(err)
			}
			sid := (*windows.SID)(unsafe.Pointer(&ace.SidStart))
			if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || !sid.Equals(who.User.Sid) && !sid.IsWellKnown(windows.WinLocalSystemSid) {
				t.Fatal("unexpected principal has access to browser handoff")
			}
		}
	}
}
