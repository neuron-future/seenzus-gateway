package desktop

import (
	"errors"
	"time"

	"github.com/neuron-future/seenzus-gateway/internal/config"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

var steps = map[string]string{
	"prepare":   "检查安装目录和用户权限。",
	"lock":      "检查安装锁和目录权限。",
	"selection": "核对已有运行环境、原安装包和续装记录。",
	"recovery":  "恢复中断的安装失败，请保留原安装目录并使用原包续装。",
	"docker":    "检查原 Docker 环境、Compose 和固定镜像。",
	"receipt":   "核对安装收据和待完成的更新。",
	"install":   "检查已安装版本是否与此包一致，以及安装目录是否可写。",
	"binary":    "关闭占用网关程序的应用并检查写入权限。",
	"data":      "检查网关数据目录和配置文件权限。",
	"start":     "网关启动失败，请检查登录任务和运行环境。",
	"doctor":    "网关自检未通过，请检查本机端口占用和运行环境。",
	"path":      "无法更新用户 PATH，请检查用户环境变量权限。",
	"browser":   "请在本机浏览器打开网关。",
	"preflight": "运行环境检测失败，请检查虚拟化支持和系统功能。Windows 请检查 WSL 2 状态。",
	"artifact":  "运行包读取或校验失败，请检查 runtime.bin、磁盘空间和下载网络。",
	"resume":    "登录续装登记失败，请检查当前用户的启动项权限。",
	"enable":    "WSL 2 启用未完成，请检查 Windows 授权和系统安装结果。",
	"trial":     "运行环境试启动失败，请检查虚拟化和可用磁盘空间。",
}

var reasons = map[string]string{
	"runtime_wsl_probe":           "无法确认 WSL 2 专属发行版的互操作隔离状态，已停止安装。请检查 WSL 配置和来宾工具，勿放宽隔离设置。",
	"runtime_wsl_mount_cancelled": "WSL 2 隔离检查已取消。",
	"runtime_wsl_policy":          "WSL 2 隔离检查未通过，请核对专属发行版的互操作、自动挂载、GPU 和共享目录设置。",
	"failed":                      "操作失败。", "timeout": "操作超时。", "missing_file": "找不到所需文件。", "permission": "访问被拒绝。",
	"integrity": "文件校验未通过。", "download": "引擎下载失败。", "installer_options": "安装条件不匹配。",
	"install_busy": "安装目录被占用或无法加锁。", "startup_pending": "本机网关尚未就绪。", "docker_unavailable": "Docker 不可用。",
}

// Keep just the last failure. Only fixed identifiers and UTC may reach disk.
func failureAdvice(err error, dir string) string {
	var f *installer.StepError
	errors.As(installer.StepFailure("prepare", err), &f)
	step, reason := f.Step, f.Reason
	if steps[step] == "" {
		step = "prepare"
	}
	if reasons[reason] == "" {
		reason = "failed"
	}
	message := "安装未完成（" + step + "/" + reason + "）。" + reasons[reason] + steps[step] + "请勿清空网关数据。"
	if dir != "" && config.RestrictDir(dir) == nil && config.WritePrivate(dir, "last-install.json", map[string]string{"utc": time.Now().UTC().Format(time.RFC3339), "step": step, "reason": reason}) == nil {
		message += "\n诊断日志位于 %LOCALAPPDATA%\\SeenzusGatewaySetup\\private\\last-install.json"
	}
	return message
}
