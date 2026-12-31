# 安装与更新

黑豹 X2 内部试用用户请向管理员领取配对卡。已部署好的板卡无需在电脑上重复安装网关。配对完成后先核对目标空间和网关在线状态，再授权第三方集成并检查设备数量。

本次提供原生安装与更新，NAS 延期。[返回首页](../README.md) · [Home page (English)](../README.en.md)

## 安装前准备

- 先按发行说明选包。[原生桌面包](https://github.com/neuron-future/seenzus-gateway/blob/main/docs/DESKTOP_INSTALLER.md) 使用 WSL 2 或 Lima VZ，无需 Docker。以下 Docker 兼容包的操作要求已启动 Docker 和 Compose。
- 可用的发布包平台：Windows x64、macOS（Apple 芯片）、Linux x64 和 Linux ARM64。
- 首次安装通常需要联网获取引擎和依赖。Docker 兼容版个人首装在用户确认后可按固定摘要拉取缺失镜像。
- 从[最新正式版](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest)记下跳转后的标签，检查发行说明。下载该标签的平台 ZIP 和对应校验文件，不要选自动生成的源代码压缩包。CLI 外部清单列出四个 ZIP，包内同名文件只校验程序。缺文件或摘要不符时暂停新装。引擎对应源码见该版本的引擎源码发行页。

CLI ZIP 要核对外部 `SHA256SUMS.txt` 并用独立确认的公钥离线验证 `distribution/v1`。另发的桌面 setup ZIP 不在四包签名清单内，请核对同名 `.zip.sha256`，并验证 Windows 代码签名或 macOS Developer ID 签名与公证。参见[离线验签步骤](https://github.com/neuron-future/seenzus-gateway/blob/main/docs/DESKTOP_INSTALLER.md#offline-verification)。如 macOS Gatekeeper 或 Windows SmartScreen 提示无法验证开发者，请暂停，通过独立可信渠道核实发布者身份或签名证明。仅凭下载来源和摘要一致不能放行。

Windows 用 PowerShell 的 `Get-FileHash -Algorithm SHA256 文件名.zip`，macOS 用 `shasum -a 256 文件名.zip`，Linux 用 `sha256sum 文件名.zip`。将结果与同名 ZIP 所在行的 64 位十六进制摘要逐字比较。公开安装包不需要单独下载内部测试镜像。

### 首装遇到问题时

| 现象 | 下一步 |
|---|---|
| 国内无代理，`github.com` 页面或下载超时 | 换用可信网络从同一正式标签下载并传到目标电脑。通过独立可信渠道核对官方清单，再在目标电脑计算 ZIP 摘要。不要用论坛转载的摘要或跳过校验。下载到 ZIP 后还要单独确认镜像和依赖可达。 |
| Docker 未安装、未启动或缺少 Compose | 让本人安装或启动 Docker，启用 Linux 容器。同一普通用户运行 `docker info`、`docker compose version`，两项都成功再预演。 |
| 镜像拉取超时或失败 | 核对 DNS、HTTPS、架构和完整镜像摘要，保留现场。仅在下文固定镜像缺失条件满足且获准时拉取。不要猜标签、关闭证书验证或覆盖现有镜像。 |
| 无权访问 Docker、安装目录或登录服务 | 核对当前用户、Docker 上下文和安装模式，交管理员处理权限。不要直接改成系统安装或放宽目录权限。 |
| 已有程序、收据、服务或数据 | 先核对目标和健康。已安装就绪则直接续接。需升级时见[保留数据换包](#保留数据换包)，不要覆盖安装。 |
| 启动超时或网页已开但引擎未就绪 | 保留安装和数据，先查下方状态和诊断命令，禁止重跑整套安装。就绪后若客户端尚未注册，只补做所选客户端的 `agent install` 预演和确认，沿用只读选项。 |

## 安装会改动什么

| 内容 | Windows（个人） | macOS | Linux（个人） |
|---|---|---|---|
| 网关程序 | `%LOCALAPPDATA%\Programs\seenzus-gateway\bin` | `~/.local/bin/seenzus-gateway` | `~/.local/bin/seenzus-gateway` |
| 自动启动 | 登录任务，加一个启动脚本 | `~/Library/LaunchAgents` 里的登录代理 | `~/.config/systemd/user/seenzus-gateway.service` |
| 数据目录 | `%APPDATA%\seenzus-gateway` | `~/Library/Application Support/seenzus-gateway` | `~/.config/seenzus-gateway` |
| 其他系统设置 | 用户 PATH 加一项；你同意提权后，hosts 加一行，`-NoHosts` 可跳过 | 无 | 无 |

各系统都会有：

- 程序旁边的安装记录 `.install.json` 和一个空的锁文件，卸载时用来核对。
- 一个 Docker 引擎镜像、一个常驻的引擎容器和一个 Docker 网络。首次启动另有一个短暂运行的初始化容器。
- 只在本机开放的端口：网页和接口 9792，引擎 18123（从旧版升级时保留原端口）。
- 选了 AI 客户端时，在它的配置文件里加入 `seenzus-gateway` 一项，原文件备份为 `.bak`，并写入 `~/.agents/skills/seenzus-gateway/SKILL.md`。

以后由你开启的功能会再增加内容：启用伴随服务会拉取对应镜像、运行新的容器，并可能开放局域网端口；连接 seenzus 后，满足条件的机器会在局域网地址上监听 TCP 45827，供 App 直连。网关还会定期联网检查更新，可以关闭。

安装脚本加 `-DryRun` 或 `--dry-run` 可以先预览。系统服务见下文。

## 本地账号与局域网直访 / Local sign-in

无屏新机可在首次启动前从可信安装电脑用 `seenzus-gateway owner-prepare` 生成单机确认文件和一次性码，经离线预置后直接用 HTTPS 认领，全程无需 SSH。For a new headless gateway, follow the offline provisioning steps in [LAN sign-in](LAN_LOGIN.md) before first boot.

本机首次认领时可自定管理员账号。在网关电脑的交互终端运行 `seenzus-gateway owner-code`，刷新仪表盘，输入完整 26 位确认码并设置账号和独立密码。现场码 5 分钟内有效，会立即替代旧码。已离线预置的设备使用首次初始化后 24 小时内有效的预置码，无需重发。已有账号沿用原用户名，未记录用户名的历史账号仍用 `owner` 登录。局域网访问需要单独配置可信 HTTPS。参见[双机访问、首次设密、升级与恢复](LAN_LOGIN.md)。

macOS 个人安装后若找不到命令，请用 `~/.local/bin/seenzus-gateway owner-code`，其他命令也用同一路径。若图形客户端找不到程序，将 MCP 配置的 `command` 改为 `~/.local/bin/seenzus-gateway` 展开后的绝对路径（运行 `echo "$HOME/.local/bin/seenzus-gateway"` 查看）。Windows 更新 PATH 后，请完全退出并重新打开终端和 AI 客户端。

Choose a local administrator username and password on first enrollment. Use the 26-character code from `seenzus-gateway owner-code` within five minutes, or the offline provisioned code within 24 hours of first initialization. Existing accounts keep their usernames. Older records without a username use `owner`. See [LAN dashboard sign-in](LAN_LOGIN.md#english-quick-start-and-recovery).

If the command is missing after a personal macOS installation, run `~/.local/bin/seenzus-gateway owner-code` and use the same path for other commands. If the desktop client cannot find the executable, set the MCP `command` to the absolute path printed by `echo "$HOME/.local/bin/seenzus-gateway"`. On Windows, fully quit and reopen both the terminal and the AI client after PATH changes.

## 让 AI 控制设备之前

**有写权限的 AI 可以执行开锁、打开燃气设备、调节加热器和报警撤防等操作。** 网关对所有调用者统一检查写权限。MCP 不接收设备 PIN。触发桥接器场景时，网关只核验场景实体，不核验桥接器内部的成员。设备命名、类型和同设备的其他实体不提供额外保护。

管理员可在仪表盘的「通过 Agent 添加」或「MCP 接入 → 客户端配置」直接复制 `seenzus-gateway mcp config --client codex --target local`。在网关所在的电脑上运行，生成的本机配置默认允许 Agent 配置网关、接入和控制设备。仅需查看时，在命令末尾追加 `--read-only`，或使用仪表盘签发的只读令牌。只向可信账户授予写权限，同时限制谁能读取本机管理员凭据。详见[设备控制权限](ARCHITECTURE.md#设备控制权限)。

## 从发布包安装

先核验同版 ZIP 和清单并完整解压。正式包的 `engine-image.txt` 必须是 `ghcr.io/neuron-future/seenzus-gateway-engine@sha256:` 加 64 位小写摘要。Windows x64、Linux x64 选择 `linux/amd64`，Apple 芯片、Linux ARM64 选择 `linux/arm64`。

**首装只确认一次。** 先让用户选择客户端和可配置或只读权限。Orca、Cursor、Claude 等支持单选或多选卡片时，客户端、权限、独立或连云、国内或国际、设备和空间都用可点击选项，自动识别标准路径。纯文本终端才退回编号。先带齐选项预演。

首次安装或已按下文完成身份核验、没有保留旧本地标签的正式版换包时，仅当已核验的目标包预演明确提示固定引擎镜像缺失（error.message 完整值为 “The pinned engine image is missing from this Docker daemon.”），且同一用户的 Docker 正常、未登录镜像仓库时，先核对提示里的平台及完整引用与本机和包内 engine-image.txt 一致。只有符合这一条件，才可把匿名拉取列入计划。其他错误请停止安装，保留原安装和镜像并报告原因。获准后的拉取示例为 `docker pull --platform linux/amd64 <完整引用>`，ARM64 改用 `linux/arm64`。将占位符替换为包内整行引用。`operation_failed` 或非零退出码本身不能证明缺镜像。检查 Docker 权限、连接、平台和摘要时只做只读操作。

按[安装会改动什么](#安装会改动什么)和实际预演列出完整镜像摘要、平台、是否匿名拉取、程序和收据、自启、数据目录、客户端配置和备份、Skill、Windows PATH 与 hosts 选项，以及本机端口 9792、18123。缺镜像导致预演提前结束时，结合平台表和客户端配置预览补齐说明。用户一次同意后，在同一账户和 Docker 环境按需匿名拉取，重跑原预演。全部通过且与计划一致，就直接去掉预演参数安装并检查健康。仅在异常或范围变化时暂停。Windows 提权仍由本人操作，换包、许可和账号授权另行确认。

不要把版本标签当作摘要。程序核对包内和内置引用、已有设置、引擎平台、RepoDigests 及 Compose。旧配置与引用冲突、同名 `seenzus-gateway-engine:2026.12.2` 指向不同内容且不符合下节保留条件，或无法核实时，在卸载前停止，保留原安装、配置和镜像，交管理员核对旧批次或使用独立干净环境。不要强行重新打标签、删除镜像或清空配置。仅无签名开发包可从包内上下文构建。本机首次启动仍可能联网下载依赖。下面以普通用户和 Codex 为例。

```powershell
.\scripts\install.ps1 -DryRun -Client codex
.\scripts\install.ps1 -Client codex
```

Docker Desktop 使用当前用户的登录任务，安装到 `%LOCALAPPDATA%\Programs\seenzus-gateway\bin`。重新打开终端和 Agent，再访问 [本机仪表盘](http://127.0.0.1:9792/)。新安装将引擎放在 18123，原有数据目录保留原端口。仅 Windows 的 hosts 配置需要单独同意提权。若已有同名记录、局域网名称冲突或不希望修改系统文件，用 `-NoHosts` 跳过并在授权页粘贴回调。占用 8123 也会阻止自动接收。仅系统级 Docker 配合管理员使用 `-Mode service`，个人 Agent 分开配置。

Linux 用户单元和 macOS 登录代理使用 `~/.local/bin/seenzus-gateway`。解压后先给文件加执行权限，按需把该目录加入 shell 的 PATH。Linux 系统模式单独以管理员运行，选 `--scope system`，使用 `/usr/local/bin/seenzus-gateway` 和 `/var/lib/seenzus-gateway`。公开版只提供 ZIP 和外部校验清单，请勿把 ZIP 地址传给只接受独立二进制的 `--release-url` 或 `-ReleaseUrl`。

```sh
chmod +x seenzus-gateway
sh scripts/install.sh --scope user --client codex --dry-run
sh scripts/install.sh --scope user --client codex
```

脚本调用 `seenzus-gateway install --yes`。省略客户端可只装网关。之后运行 `seenzus-gateway agent install --client codex --yes`，也可选 claude、agy、cursor 或 all，追加 `--read-only` 限制写操作。配置包含共用 Skill 和本机 `seenzus-gateway mcp serve`，不写入网关令牌。授权时用 `seenzus-gateway auth wait ID --json` 等待下一步。卸载请沿用原模式与客户端，执行 `.\scripts\uninstall.ps1 -Client codex -Yes` 或 `sh scripts/uninstall.sh --client codex --yes`。直接使用 CLI 时先 `seenzus-gateway agent uninstall --client codex --yes` 再 `seenzus-gateway uninstall --yes`。均可先用 `--dry-run` 预览。默认保留数据，确认已有备份后才选 `--purge-data`（PowerShell 为 `-PurgeData`）。

保留同版本解压目录供卸载时校验，或传 `-Sha256` / `--sha256` 指定已安装可执行文件的可信摘要。在源码树中卸载脚本默认使用 `output/m3/release/SHA256SUMS.txt`。安装器在二进制目录保留一个空的并发锁文件。

安装或卸载 Agent 前请暂停客户端编辑配置。原文备份为 `.bak`。同目录的 `.seenzus-gateway-recovery-*` 保留被替换的原文件，也能接收编辑器通过旧句柄保存的更新。请按凭据文件保护两类副本。卸载中断且主程序已删除时，请从原版完整 ZIP 或保留了同版发布产物的源码目录重跑卸载命令，沿用原有模式和清除选项。

### 首装四步核对

1. 安装后立即运行 `seenzus-gateway status --target local --json` 和 `seenzus-gateway doctor --target local --json`。要求 `ok`、`data.engine.managed`、`data.pool.ready` 为真，`data.runtime_recovery_pending` 为假，诊断的 `checks.control_api` 和 `checks.engine_api` 均为 `ready`，无安全或恢复模式。
2. 重启 AI 客户端，或在 Orca 等支持的客户端新开对话，说「继续设置 seenzus Gateway」。macOS 无需注销系统。仅当 Linux 用户组变更未生效，或 Windows 重开终端和客户端后仍读不到新 PATH，才按需重登系统。先用 MCP `seenzus_gateway_get_status` 查询 `section=all`，核对目标和健康。个人安装固定注册 `mcp serve --target local`，不跟随活动远端。续接本机须核对 `target_mode=local`，标识缺失或远端时暂停并核实注册。`doctor --require-ready` 默认检查本机，显式远端会被拒绝，远端诊断用不带该开关的 `doctor`。MCP 转发请求或非回环连接一律只读。以 `access_mode` 为准，缺失按只读处理，不能凭工具列表或试写判断权限。首次就绪且 `setup_state=choose` 时只问一次「独立使用 Gateway / 连接 seenzus」，不要求先注册或设置后台密码。
3. 选择独立时，可配置 Agent 调用 `dismiss` 后复读 `connector.setup_choice=independent`。只读用户在[本机管理页](http://127.0.0.1:9792/)选择并完成配置。以后仍可主动连接。连接时先选国内或国际。每次发送绑定或设备授权链接都附「我已完成授权 / 取消」选项。点完成后直接复查原会话，分别检查绑定、在线和目录同步。点取消后停止，不自动重试。
4. 选一台传感器，核对接入前后新增设备，读状态、单位和时间戳。请本人改变读数后再读，若无新增、目录为空、设备离线或数据过期，应说明实际状态。授权成功不能作为设备验收依据。

## 系统服务

Windows 的 `-Mode service` 需要管理员终端和位于 Program Files 的受保护发布包。请预先为虚拟账户 `NT SERVICE\SeenzusGateway` 授予系统 Docker 管道访问权限。服务只用 `%ProgramFiles%\Docker` 下受保护的 Docker CLI 和独立 Compose，包括 Docker Desktop 的标准 resources 子目录。服务账户自检镜像。须预先载入包内固定镜像，显式参数不得覆盖包内引用。个人安装仍用普通用户终端。

Windows 服务在安装和启动前检查整个数据目录。只有管理员组、SYSTEM 和 seenzus-gateway 服务账户可以拥有文件或获得访问授权。既有子文件的显式授权也会被检查。若被拒绝，请先停机，在新的受保护目录离线迁移并核查凭据。

Linux 系统模式要求 `/var/lib/seenzus-gateway` 为 root 独占的 0700 目录。宿主配置、凭据、模板和收据须由 root 所有，组和其他人不可写。仅 `mosquitto/` 与 `engine/` 的运行数据允许容器账户持有。所有目录都拒绝链接、嵌套挂载和全员可写的条目。迁移旧数据时，停机备份，在全新的空目录中逐项审查并导入可信配置及凭据，重新生成部署模板。不要从旧目录带入安装器的所有权标记。审查完毕后由管理员在新目录的 `.seenzus-gateway-system-reviewed` 写入单行 `reviewed-system-import-v1`（末尾 LF），再安装。审查标记不会授予自动清除权限。

两种系统服务都先在无网络容器内创建引擎管理员，核验落盘后才启动常驻引擎。系统服务关闭回环免登录。在管理员终端将 `SEENZUS_GATEWAY_HOME` 指向 `%ProgramFiles%\seenzus-gateway\data` 或 `/var/lib/seenzus-gateway`，用对应安装目录的 `seenzus-gateway ui` 生成短时链接，仅在本人浏览器中打开。

### 原个人安装留存本地构建镜像

仅限原装个人安装，Windows 服务和系统级安装不支持此选项。无同名本地构建冲突时省略下列参数。保持原程序和唯一受管引擎运行，在原账户和 Docker 环境核验。分别解压已核验的当前包和目标包。先按下列条件核对原收据、可信旧标签和当前容器，再预检目标包。

旧版模板的 `<legacy-image>` 为仓库名 `seenzus-gateway-engine`、冒号和原始标签 `2026.12.1`。用 `docker image inspect --format '{{.Id}}' <legacy-image>` 读取旧标签的配置 ID，必须与可信原构建记录或可信原镜像归档中的配置 ID 一致。`<旧ID>` 为完整的 `sha256:` 加 64 位小写十六进制。另用 `docker container inspect --format '{{.Image}}' <当前受管容器ID>` 核对运行镜像。

- **首次留存**。当前容器的 `.Image` 必须等于旧 ID。新包预检用 `.\scripts\install.ps1 -Mode task -RetainLocalId <旧ID> -DryRun` 或 `sh scripts/install.sh --scope user --retain-local-id <旧ID> --dry-run`。
- **已留存后再次换包**。原独立记录、已安装程序旁 `.install.json` 收据的 `RollbackImage`、旧标签 ID 三者必须一致。当前程序必须匹配收据和当前正式 ZIP 内的程序摘要。取**当前在用版本** ZIP 内 `engine-image.txt` 的完整引用，执行 `docker image inspect --format '{{.Id}}' <当前正式完整引用>`，其配置 ID 必须等于当前容器的 `.Image`。旧标签和目标新包均不能证明当前运行镜像的身份。新包预检用 `.\scripts\install.ps1 -Mode task -RetainLocalId <旧ID> -CurrentPackage "<当前正式包绝对解压目录>" -DryRun` 或 `sh scripts/install.sh --scope user --retain-local-id <旧ID> --current-package "<当前正式包绝对解压目录>" --dry-run`。macOS launchd 和 Linux 用户级 systemd 均选 user。

保留旧标签时，预演不会给出上述缺镜像提示。核对上述身份、原安装和 Compose 可用性后，用目标 ZIP 的 `engine-image.txt` 完整引用做独立只读检查。前后各运行一次 `docker info --format '{{.ID}} {{.OSType}}/{{.Architecture}}'`，中间运行 `docker image inspect <目标完整引用>`。两次都须正常、同一 Docker ID 且为匹配的 Linux 架构。目标已存在时核对平台和 RepoDigests，直接重跑原预演。仅当 Docker 明确返回 `Error response from daemon: No such image: <目标完整引用>` 或 `Error: No such image: <目标完整引用>` 且无其他错误时，经本人同意，在同一账户和 Docker 环境匿名执行 `docker pull --platform linux/amd64 <目标完整引用>`（ARM64 改用 `linux/arm64`），然后带齐原参数重跑预演。权限或连接失败、冲突或无法确认时停止安装，保留原收据、容器及镜像并报告原因。

新包会检查收据、程序、原数据目录、镜像、平台和模板。旧模板仅接受已核实的全套原装 LF 或 CRLF 字节。缺记录、缺当前正式包、容器不唯一、配置冲突、混合换行、实质改动或其他不一致时，停止换装，保持当前安装运行。不要改收据、改标签或删除镜像。

预检成功后按下节保留数据换装。只给目标包的预览与安装传递同一组参数，实际安装只去掉预览选项。卸载不传这些参数。重启后核对新容器的 `.Image` 等于 `docker image inspect --format '{{.Id}}' <目标正式完整引用>` 的结果，旧标签 ID 未变。保存目标 ZIP 和校验记录，供下次换装核对。回退到已留存的正式版时，在确认新程序已保留数据卸载且容器已停止后，用该正式包及原留存 ID 预演和重装。回退到最初本地构建时使用当时的包和选项。

## 从 0.3.2 升级

0.3.2 正式镜像可能使非 root 引擎反复退出 2，安装最终超时。源码已修正入口和模板权限，须以正式发行说明和对应平台冷装验收为准。即使引擎软件版本未变，镜像摘要也变了，须按下节手动保数据换包。不要修改容器权限、改用 root 或重打标签。旧版只报通用错误时，先用核验过的新包预演。原安装若已超时，先核对任务、容器、程序、收据及数据备份，禁止直接覆盖。收据不全、无法确认旧状态或任何预检失败时，停止安装，保留现场并报告原因。

### 没有保留本地旧标签的正式版换包

先用原账户核对原安装模式、收据中的程序和数据路径及程序 SHA-256，与已安装程序、原正式 ZIP 的程序校验值逐一比对。核实原包的固定镜像摘要、平台和 RepoDigests。有受管容器时，确认唯一且其镜像 ID 与原包匹配。若原版启动失败，保留故障记录并查清状态。确认收据无 `RollbackImage`，且 `docker image ls --quiet --no-trunc seenzus-gateway-engine:2026.12.2` 成功且无输出。核验目标正式 ZIP 和内外清单，按原模式预演，不传留存参数。

若目标包预演只报上文精确缺镜像消息，先按上文在同一健康 Docker 中只读核对目标完整引用和平台。仅当确认该引用确实缺失且本人同意，才在原账户和 Docker 环境按平台匿名预拉，再重跑原预演。已存在则核对平台和 RepoDigests，不重复拉取。其他异常一律停止安装，保留原数据、收据和镜像并报告原因。新包预演及原包卸载预演均成功后才能按下节换装。

## 保留数据换包

即使都显示 0.3.2，未内置批准公钥的测试程序也要手动换正式包。旧程序仍在登记时，新程序不能覆盖旧收据。整个过程使用原系统账户和安装模式。

### 停机前和卸载前都要人工确认

以下条件适用于留存和未留存旧标签的换包。安装程序不会自动完成这些检查或替你决定停机。

1. 核对 `seenzus-gateway status --json`、`seenzus-gateway update status --json`、原模式和收据。保留核验过的原包、程序摘要、镜像、数据及可恢复备份，记录客户端、只读和 hosts 选项。先按上文对应路径确认旧身份和目标镜像，解决确切缺件后重做新包预检及旧包卸载预演。两项都要通过。旧版自动重启导致状态不可用时，先看下方 Linux 用户服务分支。
2. **确认整个维护窗口可联网。** 镜像已在本地且双预演通过，新引擎首次启动仍可能下载依赖。用目标 Docker 环境核实 DNS、证书和 HTTPS 能访问所需依赖源，包括 `https://pypi.org/simple/` 和 `files.pythonhosted.org` 的包文件。仅宿主能上网、能访问镜像仓库或容器已运行都不够。断网、连通性不确定或无法维持到健康检查完成时，延后换包，不停机、不卸载，保留旧安装、收据、数据和镜像。停机后若条件变化，停止后续操作，按下文核对恢复路径。
3. 告知本地访问、自动化和客户端中断的影响，征得本人同意，安排维护窗口，暂停客户端与写入。确认备份可恢复。旧服务反复自动重启时先走下方专用分支。任何身份不清或预检失败均停止，不能靠反复卸载解决。

### Linux 用户服务反复自动重启时

仅限原账户的 Linux 用户级 systemd 安装。旧脚本即使预演成功，实际卸载也可能返回 `operation_failed`。首次失败即停止重试，保留脱敏错误和现场，重新执行以下核对。单凭通用错误不能判定原因或授权停机。

1. 用原账户执行 `systemctl --user show seenzus-gateway.service -p FragmentPath -p DropInPaths -p ExecStart -p ActiveState -p SubState -p NRestarts`，结合本机故障记录确认自动重启。即使旧状态查询不可用，也须独立确认唯一目标。核对程序旁原收据的 `Scope=user`、`Mode=systemd`、`Binary`、`Data`、程序摘要、数据属主和安装标记。原程序摘要须匹配原 ZIP 和收据。单元应为 `~/.config/systemd/user/seenzus-gateway.service`，摘要匹配 `UnitSHA256`，无覆盖配置，启动命令仅指向该程序的 `daemon`。核实原镜像及任何受管容器的唯一归属和镜像 ID。收据已停用、文件不全或状态有疑问时保留现场并求助。
2. **留存旧标签**时，原收据仍在的目标预检要求唯一运行中的原容器。容器缺失、无法核实或停机后不能满足复检时，停止并请求专门处理，不能去掉留存参数、改标签或套用下面的暂停步骤。**无留存标签**且旧身份完整时，先确认网络、备份和双预演。说明额外停机影响，必须取得用户对暂停这个单元的明确同意。未获同意就保持原状。安装、预拉或先前卸载的许可均不能替代。
3. 仅原用户执行 `systemctl --user stop seenzus-gateway.service`。不要禁用单元、停 Docker 或操作其他服务。用 `systemctl --user show seenzus-gateway.service -p ActiveState -p MainPID` 核实 `inactive` 且主进程为 0，再用 `docker ps -a` 核实没有仍在运行或重启的受管容器。确认没有写入后，将完整数据目录、客户端配置、收据和单元复制到仅本人可读的独立位置，保留权限并逐项比对离线备份，确认可恢复。停机或备份失败时不要卸载。
4. 重新核对网络、身份和两份镜像，按下表重做两项预演。两者成功才可执行原脚本保数据卸载。暂停后重做预演或卸载仍失败时停止，保留备份、收据、数据和镜像并求助。

### 执行换包

在各自解压目录执行下表预演，保留上文所需参数。核准后从旧包卸载，将 `-DryRun` 换成 `-Yes` 或把 `--dry-run` 换成 `--yes`。禁止 `--purge-data` 或 `-PurgeData`。确认原任务退出、引擎已停，制作并比对完整数据和客户端配置的受限离线备份，保留先前副本。备份包含私有凭据和引擎目录，切勿上传。再做新包预检，通过后仅去掉预演选项安装。每步必须成功。原先跳过 hosts 的 Windows 安装在两步均加 `-NoHosts`。新旧程序路径相同时可保留客户端注册，若需迁移，单独确认，沿用原客户端和只读选项。

| 个人模式与备份目录 | 旧包卸载预演 | 新包安装预检 |
|---|---|---|
| Windows 计划任务 `%APPDATA%\seenzus-gateway` | `.\scripts\uninstall.ps1 -Mode task -DryRun` | `.\scripts\install.ps1 -Mode task -DryRun` |
| macOS launchd `$HOME/Library/Application Support/seenzus-gateway` | `sh scripts/uninstall.sh --scope user --dry-run` | `sh scripts/install.sh --scope user --dry-run` |
| Linux systemd 用户服务 `$HOME/.config/seenzus-gateway` | `sh scripts/uninstall.sh --scope user --dry-run` | `sh scripts/install.sh --scope user --dry-run` |

### 验收和失败恢复

按首装提示重启客户端或新开对话，核对新收据和程序 SHA-256 与新包一致，按原模式自启，容器镜像正确。检查 `seenzus-gateway status --json`、`seenzus-gateway doctor --json`、`seenzus-gateway update status --json`。控制与引擎 API 都须就绪，正式版须显示 `signing_key_configured=true`。比对原安装 ID、配置、数据、权限、绑定和只读设备回读。容器运行或 HTTP 200 不能替代健康检查。有旧默认地址时，运行时按原通道转向新发行仓，磁盘原值保留以便回退。自定义地址不变。

超时或失败即停止重试，核对进程、两份包、收据、单元、镜像和备份。手动换包不能依赖 OTA 自动回滚。

- **仅暂停、旧登记完整**。未卸载且旧版原本健康时，经用户同意可用 `systemctl --user start seenzus-gateway.service` 恢复原用户服务，再核验健康。旧版本已反复失败时不要重启循环，保留现场求助。
- **旧版已卸载，尚无新登记**。确认卸载完整、无残留进程或冲突，联网与恢复条件齐备后，经同意用核验过的旧包和原模式、原留存选项先预演，再保数据重装并验收。原镜像本就无法启动时，旧包及备份只保留恢复材料，不保证恢复可用，先求助。
- **已有新收据**。先核对新程序与登记，获准后用对应新包预演并保数据卸载，确认停机与完整移除后再按上一条处理。登记不全或不明、备份失败、卸载失败或镜像冲突时不要覆盖或手改收据。只有确认数据确需恢复，才在停机后另获授权从已核验的离线备份恢复。

## Installation and updates in English

Use [the latest stable release](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest). Pin the resolved tag and review its notes. For CLI ZIPs, check the external `SHA256SUMS.txt` and verify `distribution/v1` offline with an independently trusted key. Separate desktop setup ZIPs are outside the four signed CLI entries. Check the matching `.zip.sha256` and verify Windows code signing or macOS Developer ID signing and notarization. See [offline verification](https://github.com/neuron-future/seenzus-gateway/blob/main/docs/DESKTOP_INSTALLER.md#offline-verification). If macOS Gatekeeper or Windows SmartScreen cannot verify the developer, stop and independently verify the publisher or signature through a trusted channel. The download location and a matching checksum alone are insufficient. If github.com times out on a mainland connection without a proxy, transfer the same official files over a trusted network and verify against an independently trusted official list on the destination machine. A ZIP alone does not provide the image or runtime dependencies.

Native desktop packages use WSL 2 or Lima VZ without Docker. For Docker-compatible packages, start Docker with Linux containers. Run `docker info` and `docker compose version` as the installing user. Resolve permissions with the administrator. Stop if a prior installation exists. Choose a client and access level, then use the Windows or Unix examples above. Include `-ReadOnly` or `--read-only` in both steps for observation. Preview with the selected options. Only the exact message “The pinned engine image is missing from this Docker daemon.” permits the first-install pull procedure. Match the full digest in `engine-image.txt` and the platform. For first installation ask once, listing the platform, full image digest, any anonymous pull, program, receipt, startup and data paths, client files, backups, skill, Windows PATH and hosts choices, and loopback ports 9792 and 18123. Use the platform table and client preview if the missing image interrupted the preview. After approval pull anonymously only if needed, repeat the preview on the same healthy daemon, install with matching options and check health. Pause only for failures or changes. Elevation, replacements, licenses and account access remain separate. On failure check DNS, HTTPS and architecture. Never retag or discard an image.

Restart the AI client or open a new chat in a client like Orca and say “Continue setting up seenzus Gateway”. No macOS sign-out is needed. Sign back in only for pending Linux group changes or a new Windows PATH still missing after reopening the terminal and client. Check local status and doctor as above. A working page alone is insufficient. On timeout preserve data, diagnose first and only finish missing client registration after readiness. Never reinstall to resume. Agent registration pins `--target local`. The `doctor --require-ready` probe checks local only and rejects remote targets. Use MCP status with section all, require `target_mode=local` for local setup and verify engine and pool health and rule out pending recovery. Treat missing access as read-only. Ask once on first readiness whether to use Gateway independently or connect seenzus. Local use needs no account setup. A configurable agent can dismiss and recheck the choice. Read-only users configure on the loopback dashboard and return to the same chat. Use clickable cards for client, access, independent or connected use, region and device choices. Resolve paths automatically and fall back to numbered choices only in text terminals. Attach Authorization complete / Cancel to each private binding or device link. Recheck the original session on completion and stop on cancellation. Verify binding, online status and catalog separately. Compare new device counts and confirm a real reading change with unit and timestamp. Report offline, empty or stale data explicitly.

### Replacing a personal installation

Use a verified ZIP even for the same version if the old binary has no signing key or the signed update reports a changed engine digest. Read its release notes. Check the old receipt, account, mode, binary hash, agent options and backup. Keep the old ZIP and image.

For stock personal installations with a conflicting local build, use the original stock tag (repository `seenzus-gateway-engine`, version `2026.12.1`) as `<legacy-image>` and compare `docker image inspect --format '{{.Id}}' <legacy-image>` with an independent trusted original build or archive record. Use that full `sha256:` configuration ID as `<old-id>`. In the original Docker context, inspect the sole managed running container with `docker container inspect --format '{{.Image}}' <managed-container>`.

- **First retention** requires the running image to match the old ID. Use the table below.
- **Later replacements** require the original record, verified installation receipt `RollbackImage` and old tag ID to agree. Verify both ZIPs separately. Check the installed program against its receipt and the currently installed release ZIP. Its `engine-image.txt` gives the **current** official pin. Compare `docker image inspect --format '{{.Id}}' <current-pin>` with the running container's `.Image`. The target pin and old local ID cannot identify this container. Add `-CurrentPackage "<absolute extracted current ZIP directory>"` on Windows or `--current-package "<absolute extracted current ZIP directory>"` on Unix alongside the retention option in both target install commands.

Without a retained tag, check that the receipt has no RollbackImage and that `docker image ls --quiet --no-trunc seenzus-gateway-engine:2026.12.2` succeeds with no output. Verify the old program hash, install paths, mode, original image and any managed container against the old receipt and ZIP. Preview the verified target without retention flags. If the exact missing-image message above appears, use the independent checks below. Any other failure stops replacement. Keep the old data, receipt and images until both previews pass.

With a retained tag the preview deliberately omits the missing-image message. Check the identities above and Compose first. Use the complete target reference in the verified ZIP’s `engine-image.txt`. Run `docker info --format '{{.ID}} {{.OSType}}/{{.Architecture}}'` before and after `docker image inspect <reference>`. Require the same healthy daemon and matching Linux architecture. If present, verify the platform and RepoDigests and repeat the original preview. Only an exact `Error response from daemon: No such image: <reference>` or `Error: No such image: <reference>` with no other errors permits asking the user to approve an anonymous `docker pull --platform linux/amd64 <reference>` (use `linux/arm64` on Apple silicon and Linux ARM64). Keep the same user and daemon and repeat the preview with all original options. Stop on conflicts, access failures or uncertainty. Preserve the original receipt, container and images.

Omit both options when no conflicting local build exists. Never pass them to the uninstaller. Stop before uninstalling if any evidence is missing, settings or platform conflict, or the old templates differ from a complete stock LF or CRLF set. Keep the old image and tag intact. Follow `docs/INSTALL.md` inside the new ZIP and save the verified ZIP for the next replacement.

| Original mode | Preview from new ZIP | Preview from old ZIP |
|---|---|---|
| Windows task | `.\scripts\install.ps1 -Mode task -RetainLocalId <old-id> -DryRun` | `.\scripts\uninstall.ps1 -Mode task -DryRun` |
| macOS launchd or Linux user systemd | `sh scripts/install.sh --scope user --retain-local-id <old-id> --dry-run` | `sh scripts/uninstall.sh --scope user --dry-run` |

**Before downtime and again before removal**, with or without a retained tag, verify DNS and HTTPS access to the engine’s dependency index and package files from the target Docker environment throughout maintenance. A cached image and successful previews do not establish connectivity. This is a manual check. If offline or uncertain, postpone, leaving the original installation, receipt, data and images intact.

If the old Linux user service is in a restart loop or removal fails, stop retrying. Check the original account, executable and unit hashes, receipt, data ownership, sole user unit, image and any container against the original package and records. With a retained tag, keep the required unique running container. Stop and seek assistance if that evidence is unavailable. Only for a verified restart loop **without** retention, check the backup and both previews, explain the interruption and get explicit approval for extra downtime. Follow `docs/INSTALL.md` to stop only that user unit, verify inactivity and no running managed container, compare a restricted offline backup and repeat both previews. Stop on any uncertainty or further failure.

After all checks and approval, pause clients and writes. Use the old package with `-Yes` or `--yes` instead of the preview flag and keep data and original hosts options. Verify shutdown and a complete private offline backup of data and client configuration. Preview again and install with the original options and any required retention arguments. Then restart clients or open a new chat and verify the receipt, executable hash, startup, original data, permissions, binding, image, `status --json`, `doctor --json`, `update status --json` and `signing_key_configured=true` for official releases.

On failure, preserve evidence and check registration before recovery. Do not restart a failing loop. If a new installation is registered, verify it and obtain approval before previewing and removing it without purging. Only after verified removal and shutdown, preview the original package before any approved reinstall. Preserve a known broken old image for recovery evidence without assuming it will work. Stop if state is uncertain. Restoring offline data needs separate approval. The retention option is unavailable for services and system installs.

## Docker / NAS

NAS 本次延期。`deploy/compose.full.yml` 仅保留供后续验证，请勿据此部署。

## Gateway updates / 网关更新

默认每 6 小时左右检查一次稳定通道。Windows 个人计划任务（task）、Linux systemd 和 macOS launchd 支持一键原生 OTA 与自动回滚。它们会在后台下载并校验新版本，默认等管理员点击「更新」才重启。可以在仪表盘查看发行说明、点 × 隐藏当前版本，或用管理员终端检查和预览。

```sh
seenzus-gateway update status --json
seenzus-gateway update check --download
seenzus-gateway update apply --dry-run
```

若本机 CLI `seenzus-gateway update status --json` 显示 `manual_install_required=true`，签名清单的引擎摘要与本机内置摘要不一致。查看该版本的发行说明，按上文手动验证 ZIP、预取镜像并保数据换装。不会预下载或自动应用该版本。

原生托管安装显示 `ready` 后，在适合短暂中断的时间运行 `seenzus-gateway update apply --version X.Y.Z --yes`，将 `X.Y.Z` 替换成已核对的版本。重启后再查一次状态。若新版本在健康确认前退出或超时，网关会自动恢复原程序和安装收据，显示 `rolled_back`。如需撤回最近一次已确认的更新，请先用 `seenzus-gateway update rollback --dry-run` 检查可用备份，再确认执行 `seenzus-gateway update rollback --yes`。回滚范围限于网关程序与收据。引擎镜像需另行确认，设备配置与集成数据保留。

- `seenzus-gateway update dismiss X.Y.Z` 只隐藏该版本的通知。
- `seenzus-gateway update config --channel stable --auto-download true --auto-apply false --check-interval-minutes 360` 恢复默认通道与检查策略，不会改写自定义源。只有愿意接受无人值守重启时，才同时开启自动下载和自动安装。
- Windows 系统服务（service）只检查签名清单，仪表盘与 `seenzus-gateway update status` 显示 `notify_only` 和升级命令。服务不预下载程序，也不执行原生升级或回滚。请先核验新版 Windows ZIP，将完整发行包解压至 Program Files 下独立的受保护目录。备份数据并安排停机时间。在该目录打开管理员 PowerShell，运行以下命令。它先预演校验，再保留数据卸载旧服务，仅在卸载成功后安装新版。命令为  `& { $ErrorActionPreference='Stop'; .\scripts\install.ps1 -Mode service -DryRun; .\seenzus-gateway.exe uninstall --mode service --yes; if ($LASTEXITCODE -eq 0) { .\scripts\install.ps1 -Mode service } }`。完成后在仪表盘确认版本。
- Windows 个人计划任务若在换名时中断，下次启动会从同目录的 `seenzus-gateway.exe.prev` 校验并恢复。也可使用相同版本的可信安装包运行本地安装或卸载，先恢复中断的事务。
- 只读安装仅提示更新。NAS 版延期。新旧版本引擎摘要不同时，请先按上文使用新 ZIP 预检。

首次部署须使用已核对更新公钥的正式构建。源码默认不内置 Ed25519 信任公钥。未配置时守护进程正常启动，更新检查、下载和安装均关闭，状态显示 `signing_key_configured=false`。正式发版由 CI 派生新仓公钥，通过 `-ldflags` 和镜像参数 `OTA_PUBLIC_KEY_HEX` 注入。正式版默认从 [seenzus-gateway-releases](https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json) 检查稳定版，发行说明见[公开版本页](https://github.com/neuron-future/seenzus-gateway-releases/releases)。未配置公钥的测试版需手动更新到可信首版。签名与发布步骤见[架构说明](ARCHITECTURE.md#8-签名更新)。

## Companion services / 伴随服务

The supplied engine template selects the API, onboarding and recorder integrations explicitly. Enabling the entire upstream `default_config:` bundle also requests media and discovery services. Its `go2rtc` dependency requires a separate binary that this headless image does not ship.

| Service | Deployment |
|---|---|
| Mosquitto | Local MQTT devices and Zigbee2MQTT use `mosquitto:1883` inside Compose. The broker requires a local account. Host access defaults to loopback. Set `SEENZUS_GATEWAY_MQTT_BIND` to the gateway's LAN address to serve local devices. The seenzus connector has a separate cloud connection. |
| Zigbee2MQTT | On Linux set `SEENZUS_GATEWAY_ZIGBEE_DEVICE` to the stable `/dev/serial/by-id/…` path. Open its local setup at port 8080, select the adapter and enter broker credentials. The full-file Zigbee profile also starts Mosquitto. |
| Matter Server | The template targets native Linux with working IPv6 and multicast. Host networking serves discovery, while the WebSocket API binds to the Docker host-gateway address (`SEENZUS_GATEWAY_MATTER_BIND`, default `172.17.0.1`). Set this to the actual host-gateway IP and connect the engine to `ws://host.docker.internal:5580/ws`. Fabric data persists under `matter/`. Local Bluetooth commissioning requires a host-specific BlueZ setup. |

使用 CLI 时，`seenzus-gateway service enable mosquitto` 自动配置本地账号并连接引擎。串口和组播是否可用，请在原生 Linux 实机上确认。正式包须通过网关管理伴随服务，避免绕过已核验的镜像选择。

For adapter setup and host networking requirements, see [Zigbee2MQTT Docker installation](https://www.zigbee2mqtt.io/guide/installation/02_docker.html) and [Matter Server Docker installation](https://github.com/matter-js/python-matter-server/blob/main/docs/docker.md).

## 在 Web 控制台查看和升级引擎

在侧栏底部打开「软件更新」。引擎当前版本来自已连接并同步完成的运行实例；离线或尚未完成同步时显示「未知」。清单版本仅取自当前通道验签通过的 `engine_version`。旧清单没有该字段时不推测版本；没有内置签名公钥时无法验证或升级。版本相同无需操作。

正式 ZIP 的引擎摘要固定在程序中。摘要变化时，核对发行说明和配套 ZIP，按上文保留数据换装；恢复时使用配套的旧程序和旧镜像。预检遇到模板差异立即停止，保留原件，不要手改摘要或覆盖部署目录。容器、外部引擎和只通知模式也不在 Web 内更换引擎。

系统安装若保留了 2026.12.1 基线的整套原装模板，换装预检会识别整套文件并验证最终解析的引擎和初始化服务。换装不会改写旧模板，回退时仍可用原安装包和对应镜像。未锁定的系统实例也可继续使用原模板中的默认镜像。混用或修改过的旧文件应先从原安装备份恢复。

未锁定的本地自管实例可由管理员选择「仅升级引擎」。先做可恢复备份，记录当前版本和 `update status` 中的镜像引用，保留原镜像和原安装包。确认后等待拉取、摘要核验、引擎重启和设备重新同步。期间控制台的其他写操作可能等待。网关程序不会随之更新。

- 拉取或摘要检查失败时原引擎继续运行。恢复网络或确认清单后重新检查。
- 切换前会记录原运行容器的本地镜像 ID。启动、认证、设备同步、版本或运行镜像核验失败时，系统用原 ID 重建并重新验证。回滚成功后配置中的 `engine_image` 保留该 `sha256:…` ID，即使原配置为空或标签已变化也不会跟随标签。请保留本地镜像，勿清理未标记镜像。升级卡片刷新后仍显示最近一次结果，试运行失败的摘要禁止重试，请等待新的签名镜像。
- 切换或回滚中断后，启动可写守护进程会先重试恢复。原镜像缺失时，先从可信的原镜像归档恢复相同 ID 再重启。恢复仍失败时保留事务记录，不要手动清除或重写它。
- 自动恢复失败或升级完成后需要人工恢复时，先停止该实例并保留故障现场。用同一安装身份恢复升级前的本机配置及匹配的引擎数据备份，保留原绑定和鉴权文件，确保原镜像在本地，再按原安装方式启动。复查版本、设备状态与连接。镜像回滚不能撤销已完成的数据库迁移；不要让旧引擎直接使用不兼容的新数据。`update rollback` 仅处理网关程序。
