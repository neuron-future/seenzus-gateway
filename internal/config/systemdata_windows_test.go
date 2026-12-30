package config

import (
	"os"
	"path/filepath"
	"testing"

	"golang.org/x/sys/windows"
)

func validateFixture(path string, trusted func(*windows.SID) bool) error {
	dir, err := os.OpenRoot(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return validateServiceTree(dir, trusted, true)
}

func TestLANIdentityACL(t *testing.T) {
	root := t.TempDir()
	if err := RestrictDir(root); err != nil {
		t.Fatal(err)
	}
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	trusted := func(s *windows.SID) bool { return servicePrincipal(s) || s.Equals(u.User.Sid) }
	if err := WriteLANIdentity(root, true, struct{}{}); err != nil {
		t.Fatal(err)
	}
	if ok, err := ReadLANIdentity(root, &struct{}{}); !ok || err != nil {
		t.Fatal("restricted identity rejected", err)
	}
	if err = validateFixture(root, trusted); err != nil {
		t.Fatal("unsafe control fixture before ACL change", err)
	}
	// Expose only an empty test record to the local Users group.
	path := filepath.Join(root, "lan-tls", "identity.json")
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;SY)(A;;FA;;;BA)(A;;FR;;;BU)(A;;FA;;;OW)")
	if err != nil {
		t.Fatal(err)
	}
	acl, _, err := sd.DACL()
	if err != nil {
		t.Fatal(err)
	}
	if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
		t.Fatal(err)
	}
	if _, err = ReadLANIdentity(root, &struct{}{}); err == nil {
		t.Fatal("accepted broad file ACL")
	}
	if err = validateFixture(root, trusted); err != nil {
		t.Fatal("optional identity blocked control startup", err)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		t.Fatal(err)
	}
	defer dir.Close()
	if validateServiceTree(dir, trusted, false) == nil {
		t.Fatal("full service validation accepted a broad ACL")
	}
}

func TestServiceDataChildACL(t *testing.T) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := u.User.Sid.String()
	// Only in the temporary fixture let the test account own the files.
	trusted := func(s *windows.SID) bool { return servicePrincipal(s) || s.String() == me }
	for _, tc := range []struct{ path, ace string }{
		{"private/daemon.json", "(A;;FR;;;BU)"},
		{"config.json", "(A;;FW;;;AU)"},
		{"deploy/compose.base.yml", "(A;;FA;;;WD)"},
		{"deploy", "(A;OICIIO;FR;;;BU)"},
	} {
		t.Run(tc.path, func(t *testing.T) {
			root := t.TempDir()
			set := func(path, extra string) {
				sd, e := windows.SecurityDescriptorFromString(GatewayServiceACL + "(A;OICI;FA;;;" + me + ")" + extra)
				if e != nil {
					t.Fatal(e)
				}
				acl, _, e := sd.DACL()
				if e != nil {
					t.Fatal(e)
				}
				if e = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); e != nil {
					t.Fatal(e)
				}
			}
			set(root, "")
			path := filepath.Join(root, tc.path)
			if tc.path == "deploy" {
				err = os.Mkdir(path, 0700)
			} else {
				if err = os.MkdirAll(filepath.Dir(path), 0700); err == nil {
					err = os.WriteFile(path, []byte("fixture"), 0600)
				}
			}
			if err != nil {
				t.Fatal(err)
			}
			if err = validateFixture(root, trusted); err != nil {
				t.Fatal(err)
			}
			set(path, tc.ace)
			if validateFixture(root, trusted) == nil {
				t.Fatal("accepted untrusted child ACE")
			}
		})
	}
}
func TestServiceDataDescriptors(t *testing.T) {
	for _, tc := range []struct {
		s  string
		ok bool
	}{
		{"O:BA" + GatewayServiceACL, true}, {"O:" + GatewayServiceSID + GatewayServiceACL, true},
		{"O:BU" + GatewayServiceACL, false}, {"O:SY" + GatewayServiceACL + "(A;ID;FR;;;AU)", false},
		{"O:BA" + GatewayServiceACL + "(A;;FW;;;BU)", false},
	} {
		sd, err := windows.SecurityDescriptorFromString(tc.s)
		if err != nil {
			t.Fatal(err)
		}
		if serviceDescriptor(sd, servicePrincipal) != tc.ok {
			t.Fatal("incorrect owner or ACL admission")
		}
	}
}

func TestServiceAncestorACL(t *testing.T) {
	u, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		t.Fatal(err)
	}
	me := u.User.Sid.String()
	trusted := func(s *windows.SID) bool { return systemPrincipal(s) || s.String() == me }
	root := t.TempDir()
	parent := filepath.Join(root, "seenzus-gateway")
	child := filepath.Join(parent, "data")
	if err := os.MkdirAll(child, 0700); err != nil {
		t.Fatal(err)
	}
	set := func(path, extra string) {
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + me + ")(A;;FA;;;BA)(A;;FA;;;SY)" + extra)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
	}
	set(root, "(A;;FR;;;BU)")
	set(child, "")
	for _, tc := range []struct {
		ace string
		ok  bool
	}{
		{"(A;;FRFX;;;BU)", true}, {"(A;;0x40;;;BU)", false}, {"(A;;0x4;;;AU)", false}, {"(A;;WD;;;BU)", false}, {"(A;;WO;;;BU)", false},
	} {
		set(parent, tc.ace)
		if err := validateFixture(child, trusted); err != nil {
			t.Fatal("child must be safe", err)
		}
		dir, e := checkedDirectory(root, child, filepath.Join(root, "private"), trusted)
		if dir != nil {
			dir.Close()
		}
		if (e == nil) != tc.ok {
			t.Fatalf("ACE %s: %v", tc.ace, e)
		}
	}
	for _, owner := range []string{"BA", "SY", "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464", "BU"} {
		sd, err := windows.SecurityDescriptorFromString("O:" + owner + "D:P(A;;FR;;;BU)(A;;FA;;;BA)")
		if err != nil || validDescriptor(sd, systemPrincipal, false) != (owner != "BU") {
			t.Fatal(owner, err)
		}
	}
}

func TestUpdateOwnerRights(t *testing.T) {
	// Offline packaging tools may give OWNER RIGHTS full control instead
	// of spelling out the SID of the current (independently checked) owner.
	for _, tc := range []struct {
		ace     string
		allowed bool
	}{
		{"", true}, {"(A;;FW;;;BU)", false}, {"(A;;FA;;;WD)", false},
	} {
		path := filepath.Join(t.TempDir(), "seenzus-gateway.exe")
		if err := os.WriteFile(path, []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
		sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;OW)(A;;FA;;;SY)(A;;FA;;;BA)" + tc.ace)
		if err != nil {
			t.Fatal(err)
		}
		acl, _, err := sd.DACL()
		if err != nil {
			t.Fatal(err)
		}
		if err = windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil); err != nil {
			t.Fatal(err)
		}
		f, err := os.Open(path)
		if err != nil {
			t.Fatal(err)
		}
		allowed := UpdateHandleSafe(f, false)
		f.Close()
		if allowed != tc.allowed {
			t.Errorf("OTA grant %q allowed=%v", tc.ace, allowed)
		}
	}
}
