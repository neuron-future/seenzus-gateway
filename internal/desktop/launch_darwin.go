package desktop

import (
	"context"
	"os"
	"os/exec"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/cli"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

func show(message string, confirm bool) bool {
	// Pass display text as argv, never as AppleScript source.
	script := `on run argv
 display dialog (item 1 of argv) with title "seenzus Gateway" buttons {"好"} default button "好"
 end run`
	if confirm {
		script = `on run argv
 display dialog (item 1 of argv) with title "seenzus Gateway" buttons {"取消","安装"} default button "安装" cancel button "取消"
 end run`
	}
	return exec.Command("/usr/bin/osascript", "-e", script, message).Run() == nil
}

func launch(ctx context.Context, opts installer.Options, _ string, args []string) int {
	if os.Geteuid() == 0 || len(args) > 0 && !(len(args) == 1 && strings.HasPrefix(args[0], "-psn_")) {
		return 1
	}
	if err := os.Setenv("PATH", engine.MacDockerPathEnv()); err != nil {
		show(retry, false)
		return 1
	}
	return install(ctx, opts, "将使用当前用户的 LaunchAgent。若 macOS 提示本地网络访问，请按需授权。此版本不会自动授权桥接网络或更改系统网络设置。", show, cli.InstallPackage)
}
