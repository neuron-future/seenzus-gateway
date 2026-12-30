// Package desktop runs only in the graphical package, never in the daemon,
// CLI or MCP server. All deployment changes belong to installer.Run.
package desktop

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"

	"github.com/neuron-future/seenzus-gateway/internal/cli"
	"github.com/neuron-future/seenzus-gateway/internal/engine"
	"github.com/neuron-future/seenzus-gateway/internal/installer"
)

const intro = "安装 seenzus Gateway 到当前用户，登录时自动启动。自检通过后将打开本机网页。\n\n无需注册 seenzus。可直接添加第三方集成，厂商登录由你完成，也可选择配对 seenzus。已有配置和授权会保留。"
const retry = "安装未完成。请检查运行环境、网络和已有安装版本，再打开同一安装包继续。请勿清空网关数据。"

type manifest struct {
	Target  string `json:"target"`
	Gateway string `json:"gateway"`
	Runtime *struct {
		Backend string   `json:"backend"`
		Digest  string   `json:"sha256"`
		Size    int64    `json:"size"`
		Sources []string `json:"sources"`
		Offline bool     `json:"offline"`
	} `json:"runtime"`
}

func options(raw, gateway []byte, target, dir string) (installer.Options, error) {
	var m manifest
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if dec.Decode(&m) != nil || dec.Decode(new(any)) != io.EOF || m.Target != target || m.Gateway == "" {
		return installer.Options{}, installer.ErrIntegrity
	}
	opts := installer.Options{Yes: true, NoHosts: true, Scope: "user", Gateway: &installer.EmbeddedGateway{Bytes: gateway, SHA256: m.Gateway}}
	if target == "windows-amd64" {
		opts.Mode = "task"
	} else if target != "darwin-arm64" {
		return installer.Options{}, errors.ErrUnsupported
	}
	// The manifest cannot select an adapter or supply an unlinked URL.
	// The common installer selects the backend under its installation lock.
	if (m.Runtime == nil) != (engine.ReleaseRuntime == "") {
		return installer.Options{}, installer.ErrIntegrity
	}
	if r := m.Runtime; r != nil {
		if r.Offline {
			if target == "darwin-arm64" {
				dir = filepath.Join(filepath.Dir(dir), "Resources")
			}
			opts.Gateway.OfflinePath = filepath.Join(dir, "runtime.bin")
		}
		a, err := installer.LinkedArtifact(opts.Gateway.OfflinePath)
		system, _, _ := strings.Cut(target, "-")
		if err != nil || r.Backend != engine.NativeBackend(system) || r.Digest != a.SHA256 ||
			r.Size != a.Size || !slices.Equal(r.Sources, a.Sources) {
			return installer.Options{}, installer.ErrIntegrity
		}
	}
	return opts, nil
}

type dialog func(message string, confirm bool) bool
type apply func(context.Context, installer.Options, bool) (any, error)

func install(ctx context.Context, opts installer.Options, prompt string, show dialog, run apply) int {
	return installLogged(ctx, opts, prompt, show, run, "")
}

func installLogged(ctx context.Context, opts installer.Options, prompt string, show dialog, run apply, dir string) int {
	if !opts.ResumeOnly {
		if engine.ReleaseRuntime == "" {
			prompt += "\n此兼容包使用已有运行环境。首次安装需先启动 Docker 和 Compose。"
			if engine.ReleaseEngine != "" {
				prompt += "\n确认后，如缺少引擎，将用当前 Docker 配置联网拉取并校验 linux/" + runtime.GOARCH + " 镜像：\n" + engine.ReleaseEngine
			}
		}
		if !show(intro+"\n\n"+prompt+"\n\n继续安装吗？", true) {
			return 0
		}
	}
	if opts.Gateway != nil {
		g := *opts.Gateway
		g.ConfirmDocker = func() bool {
			return show("检测到已有 Docker 数据。继续原 Docker 环境可能启动 Docker 并联网拉取镜像。不会迁移或清空数据。选择“否”取消安装。\n继续原 Docker 环境吗？", true)
		}
		opts.Gateway = &g
	}
	report, err := run(ctx, opts, true)
	var pull *engine.InstallPullError
	switch {
	case err == nil, errors.Is(err, installer.ErrDockerDeclined):
		return 0
	case errors.As(err, &pull):
		message := "固定引擎下载失败，请检查 Docker 和 GHCR 网络连接。"
		if pull.Verification {
			message = "引擎校验失败，请核对 Docker 上下文、镜像摘要、平台和 Compose 配置。请保留已有镜像。"
		}
		for _, arch := range []string{"amd64", "arm64"} {
			if pull.Command == "docker pull --platform linux/"+arch+" "+engine.ReleaseEngine && engine.ReleaseEngine != "" {
				message += "\n请在原 Docker 上下文手动执行以下命令，再打开同一安装包。\n" + pull.Command
			}
		}
		show(message+"\n"+failureAdvice(err, dir), false)
	case errors.Is(err, errConflict):
		if !opts.ResumeOnly {
			show("另一个安装或登录续装项正在使用此目录。请先完成原安装。", false)
		}
		return 1
	case errors.Is(err, installer.ErrRestartRequired):
		show("请保存工作并手动重启 Windows。下次登录同一用户后将自动续装，自检通过后打开本机网页。", false)
		return 0
	case errors.Is(err, installer.ErrIntegrity):
		show("请重新获取完整安装包，并核对 SHA-256。\n"+failureAdvice(err, dir), false)
	case errors.Is(err, installer.ErrEnableDeclined):
		show("已取消系统功能授权。可重新打开同一安装包继续。", false)
	case report != nil:
		message := "网关已就绪，但无法自动打开浏览器。"
		if r, ok := report.(map[string]any); ok {
			if url, ok := r["local_web_url"].(string); ok {
				message += "\n请在本机浏览器中打开 " + url
			}
		}
		show(message, false)
	default:
		show(failureAdvice(err, dir), false)
	}
	return 1
}

// Run receives only go:embed content from the packaging build.
func Run(raw, gateway []byte) int {
	args := os.Args[1:]
	// Windows task rollback uses the core's existing self-exec down command.
	if runtime.GOOS == "windows" && slices.Equal(args, []string{"down", "--target", "local", "--json"}) {
		return cli.Run(context.Background(), args, os.Stdin, os.Stdout, os.Stderr)
	}
	exe, err := os.Executable()
	if err != nil {
		return 1
	}
	opts, err := options(raw, gateway, runtime.GOOS+"-"+runtime.GOARCH, filepath.Dir(exe))
	if err != nil {
		show("该安装包不完整，或不支持此系统或运行环境。请核对安装包。", false)
		return 1
	}
	return launch(context.Background(), opts, exe, args)
}
