package engine

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"unsafe"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"golang.org/x/sys/windows"
)

func secureDocker() bool {
	t := windows.GetCurrentProcessToken()
	u, err := t.GetTokenUser()
	return err != nil || t.IsElevated() || u.User.Sid.String() == config.GatewayServiceSID || u.User.Sid.IsWellKnown(windows.WinLocalSystemSid)
}

func trustedOwner(sid *windows.SID) bool {
	switch sid.String() {
	case "S-1-5-18", "S-1-5-32-544", "S-1-5-80-956008885-3418522649-1831038044-1853292631-2271478464":
		return true
	}
	return false
}

func protectedDockerACL(sd *windows.SECURITY_DESCRIPTOR, volume bool) bool {
	owner, _, e := sd.Owner()
	if e != nil || owner == nil || !trustedOwner(owner) {
		return false
	}
	acl, _, e := sd.DACL()
	if e != nil || acl == nil {
		return false
	}
	// Generic write/all, DELETE, WRITE_OWNER, WRITE_DAC, DELETE_CHILD and
	// write/append data, extended attributes and attributes. Creating siblings
	// at the volume root cannot replace the protected Program Files directory.
	mask := windows.ACCESS_MASK(0x500d0156)
	if volume {
		mask = 0x500d0040
	}
	for i := uint32(0); i < uint32(acl.AceCount); i++ {
		var ace *windows.ACCESS_ALLOWED_ACE
		if windows.GetAce(acl, i, &ace) != nil {
			return false
		}
		if ace.Header.AceFlags&windows.INHERIT_ONLY_ACE != 0 || ace.Header.AceType == windows.ACCESS_DENIED_ACE_TYPE {
			continue
		}
		if ace.Header.AceType != windows.ACCESS_ALLOWED_ACE_TYPE || (ace.Mask&mask != 0 && !trustedOwner((*windows.SID)(unsafe.Pointer(&ace.SidStart)))) {
			return false
		}
	}
	return true
}

// CheckAdminExecutable verifies a fixed local file and each ancestor before a
// privileged process or the service manager is allowed to execute that path.
func CheckAdminExecutable(path string) error {
	if !filepath.IsAbs(path) || filepath.Clean(path) != path || len(filepath.VolumeName(path)) != 2 {
		return errors.New("expected an absolute local executable path")
	}
	for current := path; ; current = filepath.Dir(current) {
		volume := current == filepath.Dir(current)
		info, err := os.Lstat(current)
		if err != nil {
			return err
		}
		attr, ok := info.Sys().(*syscall.Win32FileAttributeData)
		if !ok || attr.FileAttributes&windows.FILE_ATTRIBUTE_REPARSE_POINT != 0 || (current == path && !info.Mode().IsRegular()) || (current != path && !info.IsDir()) {
			return errors.New("unsafe executable path")
		}
		sd, err := windows.GetNamedSecurityInfo(current, windows.SE_FILE_OBJECT, windows.OWNER_SECURITY_INFORMATION|windows.DACL_SECURITY_INFORMATION)
		if err != nil || !protectedDockerACL(sd, volume) {
			return errors.New("executable path is not administrator-protected")
		}
		if volume {
			return nil
		}
	}
}

func trustedDocker(compose bool) (string, error) {
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return "", err
	}
	paths := []string{"docker.exe", `Docker\resources\bin\docker.exe`}
	if compose {
		paths = []string{`cli-plugins\docker-compose.exe`, "docker-compose.exe", `Docker\resources\cli-plugins\docker-compose.exe`, `Docker\resources\bin\docker-compose.exe`}
	}
	for _, name := range paths {
		candidate := filepath.Join(base, "Docker", name)
		if _, err = os.Lstat(candidate); errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err = CheckAdminExecutable(candidate); err != nil {
			return "", err
		}
		return candidate, nil
	}
	return "", errors.New("install Docker and Docker Compose under the protected Program Files Docker directory")
}

// DockerCommand never dispatches an elevated Compose call through Docker's
// per-user CLI plugin search. Neither user config nor environment is inherited.
func DockerCommand(ctx context.Context, bin string, args ...string) (*exec.Cmd, error) {
	if !secureDocker() {
		cmd := exec.CommandContext(ctx, bin, args...)
		cmd.Env = os.Environ()
		return cmd, nil
	}
	compose := len(args) > 0 && args[0] == "compose"
	trusted, err := trustedDocker(compose)
	if err != nil {
		return nil, err
	}
	if compose {
		args = args[1:]
	}
	sys, err := windows.GetSystemDirectory()
	if err != nil {
		return nil, err
	}
	base, err := windows.KnownFolderPath(windows.FOLDERID_ProgramFiles, 0)
	if err != nil {
		return nil, err
	}
	empty := filepath.Join(base, "seenzus-gateway-Docker-Empty")
	if _, err = os.Lstat(empty); !errors.Is(err, os.ErrNotExist) {
		return nil, errors.New("reserved empty Docker configuration path is occupied")
	}
	cmd := exec.CommandContext(ctx, trusted, args...)
	cmd.Dir = filepath.Dir(trusted)
	cmd.Env = []string{"SYSTEMROOT=" + filepath.Dir(sys), "WINDIR=" + filepath.Dir(sys), "PATH=" + sys + ";" + cmd.Dir, "ProgramFiles=" + base, "ProgramData=" + empty, "DOCKER_CONFIG=" + empty, "USERPROFILE=" + empty, "HOME=" + empty, "COMPOSE_DISABLE_ENV_FILE=1", "DOCKER_HOST=npipe:////./pipe/docker_engine"}
	return cmd, nil
}
