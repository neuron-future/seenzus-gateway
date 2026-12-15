package agentcfg

import (
	"os"
	"path/filepath"
	"syscall"

	"golang.org/x/sys/windows"
)

func userPaths() (string, []string, error) {
	home, err := windows.KnownFolderPath(windows.FOLDERID_Profile, 0)
	if err != nil {
		return "", nil, err
	}
	local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return "", nil, err
	}
	return home, []string{filepath.Join(local, "Programs", "seenzus-gateway", "bin", "seenzus-gateway.exe")}, nil
}

func multipleLinks(f *os.File) bool {
	var info windows.ByHandleFileInformation
	return windows.GetFileInformationByHandle(windows.Handle(f.Fd()), &info) != nil || info.NumberOfLinks != 1
}

func linked(info os.FileInfo) bool {
	attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
	return !ok || attr.FileAttributes&syscall.FILE_ATTRIBUTE_REPARSE_POINT != 0
}

// Apply the ACL to the open file before any config bytes (including external
// client credentials) are written. Protect against inheritance on rename.
func protect(f *os.File) error {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return err
	}
	sd, err := windows.SecurityDescriptorFromString("D:P(A;;FA;;;" + user.User.Sid.String() + ")(A;;FA;;;SY)")
	if err != nil {
		return err
	}
	acl, _, err := sd.DACL()
	if err != nil {
		return err
	}
	reopen := windows.NewLazySystemDLL("kernel32.dll").NewProc("ReOpenFile")
	handle, _, err := reopen.Call(f.Fd(), windows.WRITE_DAC|windows.READ_CONTROL, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE, 0)
	security := windows.Handle(handle)
	if security == windows.InvalidHandle {
		return err
	}
	defer windows.CloseHandle(security)
	return windows.SetSecurityInfo(security, windows.SE_FILE_OBJECT, windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION, nil, nil, acl, nil)
}
