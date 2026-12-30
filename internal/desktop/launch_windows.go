package desktop

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/gofrs/flock"
	"github.com/neuron-future/seenzus-gateway/internal/cli"
	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
)

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`
const runValue = "SeenzusGatewayDesktopResume"

type userLogin struct{}

func (userLogin) read() (string, error) {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	defer key.Close()
	value, kind, err := key.GetStringValue(runValue)
	if errors.Is(err, registry.ErrNotExist) {
		return "", nil
	}
	if err != nil || kind != registry.SZ || value == "" {
		return "", errConflict
	}
	return value, nil
}
func (userLogin) put(cmd string) error {
	key, _, err := registry.CreateKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.SetStringValue(runValue, cmd)
}
func (userLogin) remove() error {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer key.Close()
	return key.DeleteValue(runValue)
}

func show(message string, confirm bool) bool {
	flags := uint32(windows.MB_ICONINFORMATION | windows.MB_SETFOREGROUND)
	if confirm {
		flags |= windows.MB_YESNO | windows.MB_DEFBUTTON2
	}
	result, err := windows.MessageBox(0, windows.StringToUTF16Ptr(message), windows.StringToUTF16Ptr("seenzus Gateway"), flags)
	return err == nil && result == 6 // IDYES
}

func launch(ctx context.Context, opts installer.Options, exe string, args []string) int {
	opts.ResumeOnly = slices.Equal(args, []string{"--resume"})
	if len(args) > 0 && (!opts.ResumeOnly || engine.ReleaseRuntime == "") {
		return 1
	}
	if windows.GetCurrentProcessToken().IsElevated() {
		show("请以普通用户打开安装包。仅在 Windows 单独请求系统功能授权时确认提权。", false)
		return 1
	}
	prompt := "将创建当前用户的登录任务并更新用户 PATH。安装器不修改 hosts，也不安装系统服务。"
	var dir string
	if local, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0); err == nil {
		dir = filepath.Join(local, "SeenzusGatewaySetup")
	}
	if engine.ReleaseRuntime == "" {
		return installLogged(ctx, opts, prompt, show, cli.InstallPackage, dir)
	}
	prompt += "\n首次启用 WSL 2 需单独确认 UAC。若需要重启，将临时登记当前用户的登录续装项。"
	return installLogged(ctx, opts, prompt, show, func(c context.Context, o installer.Options, desktop bool) (any, error) {
		return installManaged(c, o, exe)
	}, dir)
}

// Do not create a private directory, take a lock or access startup entries
// until the operator has accepted the installation or an owned resume fires.
func installManaged(ctx context.Context, opts installer.Options, exe string) (any, error) {
	dir, err := windows.KnownFolderPath(windows.FOLDERID_LocalAppData, 0)
	if err != nil {
		return nil, err
	}
	dir = filepath.Join(dir, "SeenzusGatewaySetup")
	if err := config.RestrictDir(dir); err != nil {
		return nil, err
	}
	lock, err := setupLock(dir)
	if err != nil {
		return nil, err
	}
	defer lock.Unlock()
	image, err := os.ReadFile(exe)
	if err != nil {
		return nil, err
	}
	hook, err := newResume(dir, image, userLogin{})
	if err != nil {
		return nil, err
	}
	if opts.ResumeOnly && (!strings.EqualFold(exe, hook.path) || hook.check() != nil) {
		return nil, errConflict
	}
	opts.Gateway.Resume = windowsResume{hook, show}
	// Only the core holding the installation lock can disarm this entry.
	return cli.InstallPackage(ctx, opts, true)
}

func setupLock(dir string) (*flock.Flock, error) {
	lock := flock.New(filepath.Join(dir, "setup.lock"))
	ok, err := lock.TryLock()
	if err != nil {
		return nil, installer.StepFailure("lock", err)
	}
	if !ok {
		return nil, errConflict
	}
	return lock, nil
}
