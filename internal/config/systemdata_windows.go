package config

import (
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

func servicePrincipal(sid *windows.SID) bool {
	return sid != nil && (sid.IsWellKnown(windows.WinLocalSystemSid) || sid.IsWellKnown(windows.WinBuiltinAdministratorsSid) || sid.String() == GatewayServiceSID)
}

// Check every grant, including inherited and inherit-only ACEs. Directory
// protection cannot remove explicit grants from a pre-existing child.
func serviceDescriptor(sd *windows.SECURITY_DESCRIPTOR, trusted func(*windows.SID) bool) bool {
	return validDescriptor(sd, trusted, true)
}

func validDescriptor(sd *windows.SECURITY_DESCRIPTOR, trusted func(*windows.SID) bool, private bool) bool {
	owner, _, err := sd.Owner()
	if err != nil || owner == nil || owner.String() == ownerRightsSID || !trusted(owner) {
		return false
	}
	acl, _, err := sd.DACL()
	if err != nil || acl == nil {
		return false
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE {
			return false
		}
		if !private {
			// Ancestors can be read by ordinary accounts. Reject generic
			// write/all, DELETE, WRITE_DAC, WRITE_OWNER, create, append,
			// DELETE_CHILD, write attributes and write extended attributes.
			const writeMask = 0x500d0156
			if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Mask&writeMask == 0 {
				continue
			}
		}
		if !trusted((*windows.SID)(unsafe.Pointer(&ace.SidStart))) {
			return false
		}
	}
	return true
}

func validateServiceTree(root *os.Root, trusted func(*windows.SID) bool, controlOnly bool) error {
	unsafeData := errors.New("unsafe Windows service data: migrate offline into a new protected directory and verify owners, permissions and links")
	return fs.WalkDir(root.FS(), ".", func(path string, d fs.DirEntry, err error) error {
		// The optional provider validates its own directory before use. Never
		// follow a junction or skip a sibling when the entry isn't a directory.
		if controlOnly && strings.EqualFold(path, lanIdentityDir) {
			if d != nil && d.IsDir() {
				return fs.SkipDir
			}
			return nil
		}
		if err != nil {
			return unsafeData
		}
		info, err := d.Info()
		if err != nil || !info.IsDir() && !info.Mode().IsRegular() {
			return unsafeData
		}
		attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
			return unsafeData
		}
		f, err := root.Open(path)
		if err != nil {
			return unsafeData
		}
		defer f.Close()
		if verifyHandle(f, trusted, true) != nil {
			return unsafeData
		}
		return nil
	})
}

var serviceBase = sync.OnceValues(func() (string, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	return filepath.Join(dir, "seenzus-gateway"), err
})

func systemPrincipal(s *windows.SID) bool {
	const trustedInstaller = "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464"
	return s.IsWellKnown(windows.WinLocalSystemSid) || s.IsWellKnown(windows.WinBuiltinAdministratorsSid) || s.String() == trustedInstaller
}

var errServicePath = errors.New("unsafe Windows service path: verify ownership, permissions and links before offline migration")

// Inspect the handle used for access, including the volume root. A missing
// component is allowed during installation only after its parent passed.
func verifyHandle(f *os.File, trusted func(*windows.SID) bool, private bool) error {
	h := windows.Handle(f.Fd())
	var info windows.ByHandleFileInformation
	if windows.GetFileInformationByHandle(h, &info) != nil || info.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return errServicePath
	}
	sd, err := windows.GetSecurityInfo(h, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
	if err != nil || !validDescriptor(sd, trusted, private) {
		return errServicePath
	}
	return nil
}

func checkedDirectory(anchor, path, data string, trusted func(*windows.SID) bool) (*os.Root, error) {
	rel, err := filepath.Rel(anchor, path)
	if err != nil || !filepath.IsLocal(rel) {
		return nil, errServicePath
	}
	dir, err := os.OpenRoot(anchor)
	if err != nil {
		return nil, err
	}
	current := anchor
	for _, part := range strings.Split("."+string(os.PathSeparator)+rel, string(os.PathSeparator)) {
		if part != "." {
			st, e := dir.Lstat(part)
			if e != nil {
				dir.Close()
				return nil, e
			}
			attr, ok := st.Sys().(*syscall.Win32FileAttributeData)
			if !ok || !st.IsDir() || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
				dir.Close()
				return nil, errServicePath
			}
			next, e := dir.OpenRoot(part)
			dir.Close()
			if e != nil {
				return nil, e
			}
			dir = next
			current = filepath.Join(current, part)
		}
		private := strings.EqualFold(current, data) || strings.HasPrefix(strings.ToLower(current), strings.ToLower(data)+string(os.PathSeparator))
		allow := trusted
		if private {
			allow = servicePrincipal
		}
		f, e := dir.Open(".")
		if e != nil {
			dir.Close()
			return nil, e
		}
		e = verifyHandle(f, allow, private)
		f.Close()
		if e != nil {
			dir.Close()
			return nil, e
		}
	}
	return dir, nil
}

func volumeRoot(path string) string { return filepath.VolumeName(path) + string(os.PathSeparator) }

func ValidateSystemData(root string) error {
	return validateWindowsData(root, false)
}

func ValidateControlData(root string) error {
	return validateWindowsData(root, true)
}

func validateWindowsData(root string, controlOnly bool) error {
	base, err := serviceBase()
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	data := filepath.Join(base, "data")
	if !strings.EqualFold(abs, data) {
		return nil
	}
	for _, path := range []string{filepath.Join(base, "bin"), data} {
		dir, e := checkedDirectory(volumeRoot(base), path, data, systemPrincipal)
		if errors.Is(e, os.ErrNotExist) {
			continue
		}
		if e != nil {
			return e
		}
		if path == data {
			e = validateServiceTree(dir, servicePrincipal, controlOnly)
		}
		dir.Close()
		if e != nil {
			return e
		}
	}
	return nil
}

// ReadManagedFile confines service receipts and configuration to a fresh
// verified chain. Ordinary per-user installations keep their normal paths.
func ReadManagedFile(path string) ([]byte, error) {
	base, err := serviceBase()
	if err != nil {
		return nil, err
	}
	abs, err := filepath.Abs(path)
	if err != nil {
		return nil, err
	}
	rel, e := filepath.Rel(base, abs)
	if e != nil || !filepath.IsLocal(rel) {
		return os.ReadFile(path)
	}
	top, _, _ := strings.Cut(rel, string(os.PathSeparator))
	private := strings.EqualFold(top, "data")
	if !private && !strings.EqualFold(top, "bin") {
		return os.ReadFile(path)
	}
	dir, err := checkedDirectory(volumeRoot(base), filepath.Dir(abs), filepath.Join(base, "data"), systemPrincipal)
	if err != nil {
		return nil, err
	}
	defer dir.Close()
	name := filepath.Base(abs)
	st, err := dir.Lstat(name)
	if err != nil {
		return nil, err
	}
	attr, ok := st.Sys().(*syscall.Win32FileAttributeData)
	if !ok || !st.Mode().IsRegular() || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 {
		return nil, errServicePath
	}
	f, err := dir.Open(name)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	allow := systemPrincipal
	if private {
		allow = servicePrincipal
	}
	if err = verifyHandle(f, allow, private); err != nil {
		return nil, err
	}
	return io.ReadAll(f)
}

// OWNER RIGHTS is an ACE placeholder for the object owner. It cannot be
// accepted as the owner itself, which must independently pass the SID check.
const ownerRightsSID = "S-1-3-4"

// UpdateHandleSafe validates a handle before using it for an update.
func UpdateHandleSafe(f *os.File, private bool) bool {
	user, err := windows.GetCurrentProcessToken().GetTokenUser()
	if err != nil {
		return false
	}
	base, err := serviceBase()
	serviceData := err == nil && strings.HasPrefix(strings.ToLower(filepath.Clean(f.Name()))+string(os.PathSeparator), strings.ToLower(filepath.Join(base, "data"))+string(os.PathSeparator))
	return verifyHandle(f, func(sid *windows.SID) bool {
		if serviceData {
			return servicePrincipal(sid)
		}
		return systemPrincipal(sid) || sid.Equals(user.User.Sid) || sid.String() == ownerRightsSID
	}, private) == nil
}

// ServiceInstallation also covers a local operator running the installed
// service binary with a per-user default data directory.
func ServiceInstallation(root, exe string) bool {
	base, err := serviceBase()
	return err == nil && (strings.EqualFold(filepath.Clean(root), filepath.Join(base, "data")) ||
		strings.EqualFold(filepath.Clean(exe), filepath.Join(base, "bin", "seenzus-gateway.exe")))
}
