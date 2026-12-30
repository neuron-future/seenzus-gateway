package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"
)

func lanPathSafe(path string, info os.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	if !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer f.Close()
	var st windows.ByHandleFileInformation
	return UpdateHandleSafe(f, true) && windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &st) == nil && (info.IsDir() || st.NumberOfLinks == 1)
}

// The virtual service SID is deterministic (uppercase UTF-16LE service
// name). It is needed before SCM registration, during credential creation.
const GatewayServiceSID = "S-1-5-80-1983451501-2958019235-2304358429-509760071-4074981905"
const GatewayServiceACL = "D:P(A;OICI;FA;;;BA)(A;OICI;FA;;;SY)(A;OICI;FA;;;" + GatewayServiceSID + ")"

func protect(path string) error {
	user, e := windows.GetCurrentProcessToken().GetTokenUser()
	if e != nil {
		return e
	}
	dacl := "D:P(A;OICI;FA;;;" + user.User.Sid.String() + ")(A;OICI;FA;;;SY)"
	// Private writes must preserve access for both the administrator and
	// the virtual account without granting machine access to user installs.
	if base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0); err == nil {
		root := filepath.Join(base, "seenzus-gateway", "data")
		if abs, err := filepath.Abs(path); err == nil && (strings.EqualFold(root, abs) || strings.HasPrefix(strings.ToLower(abs), strings.ToLower(root)+`\`)) {
			dacl = GatewayServiceACL
		}
	}
	sd, e := windows.SecurityDescriptorFromString(dacl)
	if e != nil {
		return e
	}
	acl, _, e := sd.DACL()
	if e != nil {
		return e
	}
	return windows.SetNamedSecurityInfo(path, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
