# 桌面安装包开发与验收

本分支提供 Windows x64 图形 EXE 和 Apple Silicon macOS 应用的构建入口。原生包使用 Windows WSL2 或 macOS Lima VZ 来宾中的 rootless Podman。省略运行包输入时构建 Docker 兼容包。正式分发前，构建方须提供并独立验签对应的运行包、核准引擎镜像和清单摘要，并完成 #61 实机验收。脚本不会发布、签名、改动系统启动项或运行安装程序。

## 本地或 CI 构建

使用仓库指定的 Go 工具链、Python 3.11 或以上，以及已提交的 `web/dist`。从仓库根运行，输出目录中不能已有同名 ZIP 或校验文件。

```sh
python scripts/check_compliance.py --source-only
python scripts/build_desktop.py --target darwin-arm64 --out output/desktop
python scripts/build_desktop.py --target windows-amd64 --out output/desktop
python -m unittest discover -s scripts -p test_build_desktop.py
go test ./internal/desktop ./internal/installer ./internal/cli
```

脚本先用普通控制台参数编译 `cmd/seenzus-gateway`，再将原始程序和固定清单编入图形入口。Windows 只对外层程序应用 GUI 子系统。macOS 的 ZIP 保留 `.app/Contents/Info.plist` 和 `MacOS/SeenzusGatewaySetup` 的执行权限。脚本检查架构、内嵌程序和清单，逐项回读归档并生成独立的 `.zip.sha256`。版本跟随仓库的 BuildVersion。

构建参数 `--engine-image` 只接受 `ghcr.io/neuron-future/seenzus-gateway-engine@sha256:` 加 64 位小写十六进制摘要。仅网关 0.3.4 与引擎 2026.12.2 的组合默认采用内部候选包的双架构索引。换版时须提供经核验的新摘要。脚本为安装器及内嵌网关分别注入并回读 ReleaseEngine。兼容包要求目标 Docker 中已有对应平台的固定镜像，缺少镜像或引用冲突时停止安装。

分发前须独立验证来源。摘要只用于检错，随包附带的摘要不能证明发布者身份。正式构建需另走授权的 Windows 代码签名或 macOS Developer ID 签名与公证流程，并在最终封装后重新生成和核对摘要。不要绕过系统信任提示。

## 图形入口

解压后双击 `SeenzusGatewaySetup.exe` 或 `seenzus Gateway Installer.app`。确认后安装到当前用户。Windows 使用个人登录任务和用户 PATH，macOS 使用 LaunchAgent。两端均在用户登录后自启，未承诺登录前可用。安装包不修改 hosts、注册 Agent、签发管理员确认码或重置云端绑定。需要本地 OAuth 回调映射的集成仍按其独立授权流程处理。

安装器调用 `cli.InstallPackage`，公共核心验证内嵌程序、保留原收据和数据、处理安装锁及恢复，等待本机只读 doctor 就绪。浏览器只访问实际监听端口对应的回环根地址，不携带口令、票据、远程目标或强制认领参数。网页沿用原有本地登录和首次访问判断。可直接添加第三方集成，也可按需配对 seenzus，独立使用无需注册。关闭网页不会停止后台网关。浏览器启动失败时按对话框显示的本机地址手动打开，已就绪的安装不回退。

不同版本、未完成的更新或归属不匹配时，先通过原安装包或既有更新流程解决。不要删除网关目录或清空身份文件来重试。

## 平台对接

原生构建使用 [平台运行时契约](PLATFORM_RUNTIMES.md) 中的四目标清单或原生 ZIP 自带的单目标 `runtime-manifest.json`。构建方须先核验发行签名、运行包与镜像来源。以下示例的变量来自独立批准的构建输入。原生包要求显式传入固定引擎引用，清单摘要按文件完整字节计算。

```sh
python scripts/build_desktop.py --target windows-amd64 --out output/native \
  --engine-image "$ENGINE_IMAGE" --runtime-manifest "$RUNTIME_MANIFEST" \
  --runtime-manifest-sha256 "$APPROVED_SHA256"
python scripts/build_desktop.py --target darwin-arm64 --out output/native \
  --engine-image "$ENGINE_IMAGE" --runtime-manifest "$RUNTIME_MANIFEST" \
  --runtime-manifest-sha256 "$APPROVED_SHA256" --offline "$MAC_RUNTIME_TAR"
```

脚本复用平台清单校验和链接参数，向图形入口与内嵌网关同时写入并回读引擎、运行包摘要、长度和在线镜像地址。离线构建按清单验证本地文件，两层均不写入网络源。图形入口核对内嵌清单与链接值，公共安装器持锁选择原生适配器，负责校验、试运行、同包修复与回退。系统功能或完整性检查失败时停止，不能静默切换到 Docker。既有空后端或 Docker 配置保持原选择，已有安装仍须匹配原收据和程序摘要。

兼容原有单目标输入 `--runtime <可信构建清单.json>`。该输入须由构建方事先鉴别来源，与 `--runtime-manifest` 互斥，只含以下字段。

| 字段 | 约束 |
| --- | --- |
| backend | Windows 对应 `wsl2`，macOS 对应 `lima-vz` |
| sha256 | 运行包的 64 位小写十六进制摘要 |
| size | 精确字节数，最多 32 GiB |
| sources | 顺序固定的 HTTPS 地址数组。国内源可排首位，公共核心直连、不跟随重定向 |

使用 `--runtime` 离线构建时指定 `--offline <运行包>` 和空的 sources 数组。使用平台清单时保留原文件，附加 `--offline` 即可。脚本按可信摘要校验本地文件，流式封入 Windows 同目录或 macOS 应用 Resources 下的 `runtime.bin`。安装时优先重新验证已有缓存，否则校验固定位置的离线文件，失败时不联网。离线范围仅限运行包，引擎镜像获取和第三方登录仍可能需要网络。

离线原生包安装成功后，可用已安装的同一网关执行 `install --yes` 修复。CLI 按固定长度和 SHA-256 重新核验本机缓存，再核对已部署的运行文件。缓存缺失或损坏时停止，请重新打开同一完整离线包。CLI 不会联网寻找替代包，也不会打开网页。

Windows 的桌面适配层接管 ArmResume 和 DisarmResume。需要启用 WSL 2 时，先持久化公共检查点并校验运行包，登记当前用户的登录续装项，再单独提示用户确认。平台 Enable 负责向系统请求有限的 UAC 授权，不得自动重启。若需要重启，用户保存工作并手动重启。登录同一账户时启动 `%LOCALAPPDATA%\SeenzusGatewaySetup\<安装器摘要>.exe --resume`。只消费 `HKCU\Software\Microsoft\Windows\CurrentVersion\Run` 下命令完全匹配的 `SeenzusGatewayDesktopResume`，不覆盖其他值。进程锁和公共安装锁内的待重启检查点阻止重复触发。完成或取消后解除本包登记，缓存的图形程序保留。若登录启动受策略阻止、重启后缓存损坏或续装中断，重新打开同一完整安装包。

登录续装先只读核对 Run 项。桌面入口与 CLI 的 RunOnce 入口不互相接管。公共安装锁忙或试运行失败时保留入口，回退完成后允许同包下次登录重试。就绪检查点提交后才解除登记。临时清理失败仍会打开本机网页，下次登录只重试清理。若在 WSL 功能操作前明确拒绝授权，先保存原有活动部署或空闲状态，再解除登记。系统操作已开始后的中断仍保留原包续装要求。

macOS 的 Finder 入口和后台 Docker 探测保留 PATH 中原有绝对目录的顺序，忽略空项和相对路径，依次补充 Docker Desktop、`/usr/local/bin`、`/opt/homebrew/bin` 和普通用户的 `~/.docker/bin`。仅调整进程环境。macOS 按需提示本地网络授权。桥接网络授权目前仅有说明，未静默申请权限、修改系统网络或启用桥接。实机验收需另核对 Gatekeeper、LaunchAgent、UAC 和 WSL 重启、浏览器打开、已有用户登录、两种接入顺序及设备回读。
