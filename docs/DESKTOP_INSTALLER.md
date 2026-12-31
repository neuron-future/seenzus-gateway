# 桌面安装、下载校验与构建

## v0.4.1 首次安装

从[正式发行仓](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest)选择与电脑架构相符的附件。源码仓的 [v0.3.2](https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.3.2) 仅作历史记录。以下说明适用于发布说明明确列出的包。原生包与 Docker 兼容包可能使用相同文件名，请先核对运行方式。

1. 下载以 `windows-amd64-setup.zip` 或 `darwin-arm64-setup.zip` 结尾的文件和同名 `.zip.sha256`。先按下节检查，再完整解压。离线包中如有 `runtime.bin`，请保留原目录结构。
2. Windows x64 打开 `SeenzusGatewaySetup.exe`。原生包需要 WSL 2，按系统提示确认启用。如需重启，请保存工作，手动重启并登录同一账号继续。Apple 芯片 Mac 打开 `seenzus Gateway Installer.app`，原生包使用 Lima VZ。两种原生包都无需安装 Docker。已有 Docker 数据时先核对原运行方式，安装器不会自动迁移。
3. 等待健康检查，浏览器没有打开时使用安装器显示的本机地址。失败时保留步骤和原因，Windows 如提示已保存 `last-install.json`，可在本机查看最近一次失败的时间、步骤和原因。不要清空数据重试。
4. 按需在这台电脑的交互终端运行 `seenzus-gateway owner-code`，刷新管理页并输入 26 位 Base32 确认码。现场码 5 分钟内有效。管理员账号区分大小写，1–32 个字符，英文字母开头，后续可用英文字母、数字、点、下划线和连字符。密码去掉首尾空白后至少 12 个字符，原文不超过 512 个 UTF-8 字节。

   macOS 个人安装后若找不到命令，请用 `~/.local/bin/seenzus-gateway owner-code`，其他命令也用同一路径。若图形客户端找不到程序，将 MCP 配置的 `command` 改为 `~/.local/bin/seenzus-gateway` 展开后的绝对路径（运行 `echo "$HOME/.local/bin/seenzus-gateway"` 查看）。Windows 更新 PATH 后，请完全退出并重新打开终端和 AI 客户端。

5. [连接助手和设备](../README.zh-CN.md#3-连接助手和设备)。本机 MCP 默认允许配置和控制，监测用途选 `--read-only`。可独立使用，也可让助手直接生成云端配对链接。接入米家前请核对[许可范围](../README.zh-CN.md#3-连接助手和设备)，用户确认不能扩大上游授权。写权限按设备服务统一检查，没有额外的 AI 限制。

## First installation (v0.4.1)

Check the [official releases page](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest) for the version, platform and runtime. The source repository’s v0.3.2 is historical. Verify the ZIP before extracting it. Keep any bundled runtime beside the installer in its original location.

Open `SeenzusGatewaySetup.exe` on Windows x64 or `seenzus Gateway Installer.app` on Apple silicon. Native packages use WSL 2 or Lima VZ without Docker. If Windows requires a restart, save your work, restart and sign back into the same account. Docker-compatible packages require Docker and Compose. Existing Docker installations retain their runtime.

Wait for the health check and use the local dashboard address shown by the installer. Follow [Connect your first device](../README.en.md#connect-your-first-device) for the optional local administrator, the 26-character setup code, local MCP permissions, direct cloud pairing and Xiaomi Home license review. Write-enabled assistants use the same device controls as other callers.

If the command is missing after a personal macOS installation, run `~/.local/bin/seenzus-gateway owner-code` and use the same path for other commands. If the desktop client cannot find the executable, set the MCP `command` to the absolute path printed by `echo "$HOME/.local/bin/seenzus-gateway"`. On Windows, fully quit and reopen both the terminal and the AI client after PATH changes.

## Offline verification

**文件完整性 / File integrity.** 在下载目录执行适用的一行，将 `FILE.zip` 换成实际文件名。Run the command for your system in the download directory with the actual filename.

| 平台 / Platform | 命令 / Command |
|---|---|
| Windows PowerShell | `Get-FileHash -Algorithm SHA256 .\FILE.zip` |
| macOS | `shasum -a 256 FILE.zip` |
| Linux | `sha256sum FILE.zip` |

桌面包对比单独发布的 `.zip.sha256`，CLI 包对比同版外部 `SHA256SUMS.txt`。CLI 包内的同名文件只校验程序。Compare all 64 hex digits against the matching desktop sidecar or the external CLI checksum list. Stop on a missing entry or mismatch. The checksum inside a CLI archive covers the executable only.

**分发签名 / Signed distribution.** `distribution/v1` 绑定版本、引擎镜像摘要引用、OTA 清单、四个 CLI ZIP 的摘要表及 Debian 对应源码摘要表。单独发布的桌面 setup ZIP 不在四包清单中。The signature authenticates these references and lists. Verify the downloaded files against the signed lists separately. Standalone setup ZIPs are outside the four CLI entries.

1. 取得经独立确认的发布公钥，保存为 `trusted-public.hex`（32 字节公钥的 64 位十六进制文本）。Use a release key verified through an independent trusted channel. A key downloaded alongside the files alone cannot establish trust.
2. 在受信源码目录下建立本地 `proof` 目录。从发行仓的**同一版本标签**取 `ota/stable/ota-manifest.json`、`ota/stable/engine-debian-packages.tsv`，以及 `ota/stable/v0.4.1/` 下的 `distribution-v1.sig`、`installer-SHA256SUMS.txt` 和 `engine-debian-sources.SHA256SUMS.txt`。将这五个文件与公钥放在 `proof` 下。Use the matching release tag for all five files, preserve the exact bytes and place them directly in `proof` with the trusted public key. Do not substitute a later stable manifest.
3. 从对应的受信源码根目录用 Python 3.11+ 和 `cryptography` 运行以下代码。以实际标签替换示例，任何错误均应停止。Run the following Python code offline from the corresponding trusted source tree. Set the expected tag explicitly and stop on any error.

```python
from pathlib import Path
import sys

sys.path.insert(0, "scripts")
import distribution

def load(name):
    return (Path("proof") / name).read_bytes()

distribution.verify(
    "v0.4.1",
    load("ota-manifest.json"),
    load("engine-debian-packages.tsv"),
    {name: load(name) for name in distribution.PROOFS},
    load("trusted-public.hex").strip(),
)
print("Distribution signature verified")
```

4. 逐字节核对外部 `SHA256SUMS.txt` 与已验签的 `installer-SHA256SUMS.txt`，再校验所选 CLI ZIP。引擎按清单中的完整镜像摘要核对，对应源码从 `engine-sources-v0.4.1` 获取。Match the external CLI list to the verified installer list byte for byte, then check the ZIP. Compare the engine image by digest and verify the Debian inventory and source archive or parts against the verified source list.

**系统信任 / Platform trust**

CLI ZIP 要核对外部 `SHA256SUMS.txt` 并用独立确认的公钥离线验证 `distribution/v1`。另发的桌面 setup ZIP 不在四包签名清单内，请核对同名 `.zip.sha256`，并验证 Windows 代码签名或 macOS Developer ID 签名与公证。如 macOS Gatekeeper 或 Windows SmartScreen 提示无法验证开发者，请暂停，通过独立可信渠道核实发布者身份或签名证明。仅凭下载来源和摘要一致不能放行。

For CLI ZIPs, check the external `SHA256SUMS.txt` and verify `distribution/v1` offline with an independently trusted key. Separate desktop setup ZIPs are outside the four signed CLI entries. Check the matching `.zip.sha256` and verify Windows code signing or macOS Developer ID signing and notarization. If macOS Gatekeeper or Windows SmartScreen cannot verify the developer, stop and independently verify the publisher or signature through a trusted channel. The download location and a matching checksum alone are insufficient.

## 开发与验收

本分支提供 Windows x64 图形 EXE 和 Apple Silicon macOS 应用的构建入口。原生包使用 Windows WSL2 或 macOS Lima VZ 来宾中的 rootless Podman。省略运行包输入时构建 Docker 兼容包。正式分发前，构建方须提供并独立验签对应的运行包、核准引擎镜像和清单摘要，并完成 #61 实机验收。脚本不会发布、签名、改动系统启动项或运行安装程序。

## 本地或 CI 构建

使用仓库指定的 Go 工具链、Python 3.11 或以上，以及已提交的 `web/dist`。从仓库根运行，输出目录中不能已有同名 ZIP 或校验文件。

```sh
python scripts/check_compliance.py --source-only
python scripts/build_desktop.py --target darwin-arm64 --out output/desktop --engine-image "$ENGINE_IMAGE"
python scripts/build_desktop.py --target windows-amd64 --out output/desktop --engine-image "$ENGINE_IMAGE"
python -m unittest discover -s scripts -p test_build_desktop.py
go test ./internal/desktop ./internal/installer ./internal/cli
```

脚本先用普通控制台参数编译 `cmd/seenzus-gateway`，再将原始程序和固定清单编入图形入口。Windows 只对外层程序应用 GUI 子系统。macOS 的 ZIP 保留 `.app/Contents/Info.plist` 和 `MacOS/SeenzusGatewaySetup` 的执行权限。脚本检查架构、内嵌程序和清单，逐项回读归档并生成独立的 `.zip.sha256`。版本跟随仓库的 BuildVersion。

构建参数 `--engine-image` 只接受 `ghcr.io/neuron-future/seenzus-gateway-engine@sha256:` 加 64 位小写十六进制摘要。仅网关 0.3.4 与引擎 2026.12.2 的组合默认采用内部候选包的双架构索引。换版时须提供经核验的新摘要。脚本为安装器及内嵌网关分别注入并回读 ReleaseEngine。

分发前须独立验证来源。摘要只用于检错，随包附带的摘要不能证明发布者身份。正式构建需另走授权的 Windows 代码签名或 macOS Developer ID 签名与公证流程，并在最终封装后重新生成和核对摘要。不要绕过系统信任提示。

## Docker 兼容包首次安装

先启动支持 Linux 容器的 Docker 和 Compose。图形确认框会列出目标平台、完整镜像引用及联网行为。直接运行个人版 CLI 时，先用 `install --dry-run` 检查，`install --yes` 同意安装并在需要时拉取。两者都允许直接使用二进制内的固定摘要。包装脚本提供的非空选择必须与该值相同。预览（即使同时传入 `--yes`）、未确认、沙箱、系统服务、保留旧镜像的替换流程和原生包均不触发此自动拉取。原有手动预览流程仍可用。

确认个人安装后，安装器从当前 Docker 上下文解析一次本地连接地址。缺失检查、拉取和复验共用该地址。下载前和应用时都检查启动登记。没有安装收据却残留计划任务或已加载的 LaunchAgent 时，先用原安装包处理，安装器不会为此下载镜像。

无论镜像已缓存还是本次拉取，安装器都会将本地连接地址和守护进程 ID 的组合摘要写入网关配置。启动进程按自己的 Docker 上下文重新解析并核对摘要，Compose 预检和执行使用同一个固定地址。切换上下文或更换守护进程导致摘要不符时，网关会停止相关操作。请恢复原上下文并重试。仅支持本机 Windows 命名管道或 Unix 套接字。远程连接或无法确认地址时仍可预览，手动拉取不能替代首启身份校验。

安装器仅在同一健康守护进程两次准确报告缺少固定镜像、本地标签为空且 Compose 解析检查通过后执行一次 `docker pull --platform linux/<架构> <完整固定引用>`，最长 30 分钟。拉取前会在安装锁内检查待处理更新、收据、安装文件和安装包身份。发现冲突即停止。拉取后重新运行完整预检，确认平台、RepoDigests 精确匹配、守护进程身份和 Compose 配置。Compose 保持 `pull_policy: never`。

自动和手动拉取都可能使用当前用户保存的仓库凭据或凭据助手。若要求匿名访问，请先使用没有凭据和凭据助手的 Docker 配置，并确认仍指向原守护进程。安装器不执行登录、改标签、删除或构建。

网络失败或复验失败时安装停止。按提示检查原 Docker 上下文、网络和包来源，保留现有数据及镜像，在原上下文执行提示中的完整命令，再运行预览或重新打开安装包。权限错误、摘要冲突、平台不符和无法判断的缺失都不能靠自动拉取覆盖。

## 图形入口

解压后双击 `SeenzusGatewaySetup.exe` 或 `seenzus Gateway Installer.app`。确认后安装到当前用户。Windows 使用个人登录任务和用户 PATH，macOS 使用 LaunchAgent。两端均在用户登录后自启，未承诺登录前可用。安装包不修改 hosts、注册 Agent、签发管理员确认码或重置云端绑定。需要本地 OAuth 回调映射的集成仍按其独立授权流程处理。

安装器调用 `cli.InstallPackage`，公共核心验证内嵌程序、保留原收据和数据、处理安装锁及恢复，等待本机只读 doctor 就绪。浏览器只访问实际监听端口对应的回环根地址，不携带口令、票据、远程目标或强制认领参数。网页沿用原有本地登录和首次访问判断。可直接添加第三方集成，也可按需配对 seenzus，独立使用无需注册。关闭网页不会停止后台网关。浏览器启动失败时按对话框显示的本机地址手动打开，已就绪的安装不回退。

不同版本、未完成的更新或归属不匹配时，先通过原安装包或既有更新流程解决。不要删除网关目录或清空身份文件来重试。

## 组装自带引擎的原生运行包

从已核准的二进制输入离线组装，使用固定版本的 Python 3.11+、`cryptography` 与同一提交。两个目标各有独立输入目录，目录内的 `inputs.json` 必须且仅含以下四项。不要从待验目录自行生成批准摘要或取信公钥。

| 字段 | 要求 |
| --- | --- |
| `schema` | `desktop-inputs-v1` |
| `target` | `darwin-arm64` 或 `windows-amd64` |
| `engine` | 已核准的完整 GHCR 双架构索引引用，与命令行一致 |
| `files` | 下列所有输入文件名到完整文件 SHA-256（64 位小写十六进制）的对象 |

两个目标均须有 `engine.oci.tar`、`engine-debian-packages.tsv`、`platform.json` 和 `notices.txt`。前两项沿用仓库双架构 OCI 发行格式及软件包清单。`platform.json` 是此索引所指向本目标 Linux 平台的原始 manifest blob，不能重新格式化。组装器复查索引、两个平台、配置、入口、层摘要、解压层 DiffID 和目标 manifest。上游来源、许可证、来宾预置和验收要求见[平台契约](PLATFORM_RUNTIMES.md#桌面原生包的外部输入)。

- macOS 另需 `base.img` 和 `lima.tar`。提供已预置 rootless Podman 的 arm64 VZ 系统盘和展开链接后的 Lima 文件。组装器核对磁盘整体摘要，不挂载磁盘或执行来宾程序。
- Windows 另需 `rootfs.tar`。提供已预置 Podman、普通用户和 ID 映射工具的 amd64 根文件系统。组装器补齐缺失的固定 WSL 策略和空挂载点，拒绝已有冲突。

下例对两个目标分别执行，`TARGET` 取上述目标之一。使用全新输出目录。组装器只读本地输入，不运行第三方程序。归档按路径排序、时间戳归零、去除用户名和组名，保留 Linux 数字属主和权限。相同输入、提交和工具链应得到逐字节相同的 `runtime.bin` 和 `runtime-bundle.json`。输出清单写完才算完成。

```sh
python scripts/desktop_runtime.py --target "$TARGET" --engine-image "$ENGINE_IMAGE" \
  --inputs "$INPUTS/inputs.json" --inputs-sha256 "$APPROVED_INPUT_SHA256" --out "$BUNDLE"
python -m unittest discover -s scripts -p test_desktop_runtime.py
```

独立复核输入来源、运行包内容和两次构建摘要后，由外部离线签名方用专用 Ed25519 密钥签署 ASCII 域 `seenzus-gateway/desktop-runtime/v1`、一个 LF 和清单原始完整字节的拼接。签名文件为原始 64 字节。批准的清单 SHA-256 只计算原文件，公钥为独立确认的 32 字节原始公钥的小写十六进制。脚本不读取私钥。新格式的签名、清单摘要、平台、引擎引用、离线文件大小和摘要全部必需。

```sh
python scripts/build_desktop.py --target "$TARGET" --out "$DESKTOP" \
  --engine-image "$ENGINE_IMAGE" --runtime-bundle "$BUNDLE/runtime-bundle.json" \
  --runtime-manifest-sha256 "$APPROVED_BUNDLE_SHA256" \
  --runtime-public-key "$APPROVED_PUBLIC_HEX" --runtime-signature "$SIGNATURE" \
  --offline "$BUNDLE/runtime.bin"
```

新格式会将 OCI 归档摘要同时写入启动器和网关并回读。引擎缺失时只从包内导入，不回退到在线拉取或 Docker。第三方登录、操作系统组件的安装仍可能需要网络。旧格式的适用范围如下。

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
