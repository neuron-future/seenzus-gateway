# 安装与更新

这里是完整的安装、系统服务、NAS 和更新说明。[返回首页](../README.md) · [Home page (English)](../README.en.md)

## 安装前准备

- 已启动的 Docker 和 Docker Compose。安装脚本会检查，缺少时直接退出。
- 可用的发布包平台：Windows x64、macOS（Apple 芯片）、Linux x64 和 Linux ARM64。
- 首次安装通常需要联网，用来拉取或构建引擎镜像和安装依赖。
- 从[公开发行页](https://github.com/neuron-future/seenzus-gateway-releases/releases) 的正式版 `vX.Y.Z` 下载适配本机的 ZIP 和同版 `SHA256SUMS.txt`。外部清单只列四个 ZIP，包内同名文件只校验程序。文件缺失或摘要不符时停止安装。引擎对应源码另见 `engine-sources-vX.Y.Z`。

Windows 用 PowerShell 的 `Get-FileHash -Algorithm SHA256 文件名.zip`，macOS 用 `shasum -a 256 文件名.zip`，Linux 用 `sha256sum 文件名.zip`。将结果与同名 ZIP 所在行的 64 位十六进制摘要逐字比较。公开安装包不需要单独下载内部测试镜像。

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

安装脚本加 `-DryRun` 或 `--dry-run` 可以先预览。系统服务和 NAS 用的是另外的路径，见下文。

## 让 AI 控制设备之前

网关不让 AI 开锁、打开燃气设备、控制空调和加热设备。请先看清这项限制管不到的地方：

- **接在普通插座或开关上的燃气、加热设备，网关认不出来，AI 能打开它。** 请不要把这类插座或开关接入网关。仅靠改名不能保证拦截。
- 限制针对经过网关的请求。能在这台机器上以你的身份运行命令的 AI，可以读到网关的本地凭据，也就有办法绕开。不放心时，用 `--read-only` 只让它查看，或者让它使用仪表盘里签发的只读令牌。

完整规则见[架构说明](ARCHITECTURE.md#高风险操作)。

## 从发布包安装

先对照可信渠道的 `SHA256SUMS.txt` 核对 0.3.2 ZIP，再解压。安装脚本要求 Docker 和 Compose，优先复用本机 `seenzus-gateway-engine:2026.12.1`。缺镜像时，正式发布包按 `engine-image.txt` 中的多架构摘要拉取，未发布的本地 ZIP 则从包内 engine 目录构建。已有同名本地镜像时，脚本不会重新拉取。安装前请核对镜像来源及其 RepoDigests 与包内引用是否一致，无法确认时停止安装。首次构建和引擎首次初始化可能需要联网安装依赖。Windows 请在普通用户 PowerShell 执行，先预览，再安装。下面以 Codex 为例。

```powershell
.\scripts\install.ps1 -DryRun -Client codex
.\scripts\install.ps1 -Client codex
# 在本仓库里试跑时，改用以下命令
.\scripts\install.ps1 -BinaryPath .\output\m3\bin\seenzus-gateway.exe -Client codex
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

## 系统服务

Windows 的 `-Mode service` 需要管理员终端和位于 Program Files 的受保护发布包。请预先为虚拟账户 `NT SERVICE\SeenzusGateway` 授予系统 Docker 管道访问权限。服务只用 `%ProgramFiles%\Docker` 下受保护的 Docker CLI 和独立 Compose，包括 Docker Desktop 的标准 resources 子目录。服务账户自检镜像。请预先载入引擎镜像或提供可信的 `-EngineImage` 摘要。个人安装仍用普通用户终端。

Windows 服务在安装和启动前检查整个数据目录。只有管理员组、SYSTEM 和 seenzus-gateway 服务账户可以拥有文件或获得访问授权。既有子文件的显式授权也会被检查。若被拒绝，请先停机，在新的受保护目录离线迁移并核查凭据。

Linux 系统模式要求 `/var/lib/seenzus-gateway` 为 root 独占的 0700 目录。宿主配置、凭据、模板和收据须由 root 所有，组和其他人不可写。仅 `mosquitto/` 与 `engine/` 的运行数据允许容器账户持有。所有目录都拒绝链接、嵌套挂载和全员可写的条目。迁移旧数据时，停机备份，在全新的空目录中逐项审查并导入可信配置及凭据，重新生成部署模板。不要从旧目录带入安装器的所有权标记。审查完毕后由管理员在新目录的 `.seenzus-gateway-system-reviewed` 写入单行 `reviewed-system-import-v1`（末尾 LF），再安装。审查标记不会授予自动清除权限。

两种系统服务都先在无网络容器内创建引擎管理员，核验落盘后才启动常驻引擎。系统服务关闭回环免登录。在管理员终端将 `SEENZUS_GATEWAY_HOME` 指向 `%ProgramFiles%\seenzus-gateway\data` 或 `/var/lib/seenzus-gateway`，用对应安装目录的 `seenzus-gateway ui` 生成短时链接，仅在本人浏览器中打开。

## Docker / NAS

请保留发布包中整个 deploy 目录，包括 `engine_guard.py`。首次认领在无网络的 `seenzus-gateway-init` 中完成。常驻引擎接入 Compose 网络，不向宿主发布 8123。控制面通过私有 Unix 套接字访问引擎。初次安装和升级时请一起启动整套服务。

原生 Linux NAS 可直接用 `deploy/compose.full.yml`。准备上述引擎和控制面镜像（或通过 SEENZUS_GATEWAY_IMAGE、SEENZUS_GATEWAY_ENGINE_IMAGE 指向可信镜像）。源码构建需先运行 `npm --prefix web ci` 与 `npm --prefix web run build`。请用全新的、仅管理员可访问的持久目录，避免与本机版共用端口和数据。

```sh
docker build -f deploy/Dockerfile.seenzus-gateway -t seenzus-gateway:0.3.2 .
export SEENZUS_GATEWAY_DATA_DIR=/volume1/seenzus-gateway
docker compose -f deploy/compose.full.yml up -d
docker compose -f deploy/compose.full.yml exec seenzus-gateway seenzus-gateway status --json
docker compose -f deploy/compose.full.yml down
```

控制面用宿主网络，只监听回环 9792，关闭免登录。远程操作可用 `ssh -L 9792:127.0.0.1:9792 user@nas`，栈运行期间在 NAS 的项目目录执行 `docker compose -f deploy/compose.full.yml exec seenzus-gateway seenzus-gateway ui`，在本人浏览器中打开短时链接。不要分享链接或公网转发。容器没有 Docker socket，伴随服务使用下文 profiles，停机后备份整个数据目录。需要回调的登录在原授权页粘贴网址。

## Gateway updates / 网关更新

默认每 6 小时左右检查一次稳定通道。Windows 个人计划任务（task）、Linux systemd 和 macOS launchd 支持一键原生 OTA 与自动回滚。它们会在后台下载并校验新版本，默认等管理员点击「更新」才重启。可以在仪表盘查看发行说明、点 × 隐藏当前版本，或用管理员终端检查和预览。

```sh
seenzus-gateway update status --json
seenzus-gateway update check --download
seenzus-gateway update apply --dry-run
```

原生托管安装显示 `ready` 后，在适合短暂中断的时间运行 `seenzus-gateway update apply --version X.Y.Z --yes`，将 `X.Y.Z` 替换成已核对的版本。重启后再查一次状态。若新版本在健康确认前退出或超时，网关会自动恢复原程序和安装收据，显示 `rolled_back`。如需撤回最近一次已确认的更新，请先用 `seenzus-gateway update rollback --dry-run` 检查可用备份，再确认执行 `seenzus-gateway update rollback --yes`。回滚范围限于网关程序与收据。引擎镜像需另行确认，设备配置与集成数据保留。

- `seenzus-gateway update dismiss X.Y.Z` 只隐藏该版本的通知。
- `seenzus-gateway update config --channel stable --auto-download true --auto-apply false --check-interval-minutes 360` 恢复默认通道与检查策略。只有愿意接受无人值守重启时，才同时开启自动下载和自动安装。
- Windows 系统服务（service）只检查签名清单，仪表盘与 `seenzus-gateway update status` 显示 `notify_only` 和升级命令。服务不预下载程序，也不执行原生升级或回滚。请先核验新版 Windows ZIP，将完整发行包解压至 Program Files 下独立的受保护目录。备份数据并安排停机时间。在该目录打开管理员 PowerShell，运行以下命令。它先预演校验，再保留数据卸载旧服务，仅在卸载成功后安装新版。命令为  `& { $ErrorActionPreference='Stop'; .\scripts\install.ps1 -Mode service -DryRun; .\seenzus-gateway.exe uninstall --mode service --yes; if ($LASTEXITCODE -eq 0) { .\scripts\install.ps1 -Mode service } }`。完成后在仪表盘确认版本。
- Windows 个人计划任务若在换名时中断，下次启动会从同目录的 `seenzus-gateway.exe.prev` 校验并恢复。也可使用相同版本的可信安装包运行本地安装或卸载，先恢复中断的事务。
- Docker、NAS 和不能安全写入安装目录的网关使用 `notify_only`。使用 Compose 时，先核对镜像版本，并将 `SEENZUS_GATEWAY_IMAGE` 指向已发布的目标镜像。在原项目目录保留相同的数据目录和服务选项，依次运行 `docker compose -f deploy/compose.full.yml pull` 与 `docker compose -f deploy/compose.full.yml up -d`。原生只读安装请由管理员使用可信的新版安装包。

首次部署须使用已核对更新公钥的正式构建。源码默认不内置 Ed25519 信任公钥。未配置时守护进程正常启动，更新检查、下载和安装均关闭，状态显示 `signing_key_configured=false`。正式发版由 CI 派生新仓公钥，通过 `-ldflags` 和镜像参数 `OTA_PUBLIC_KEY_HEX` 注入。正式版默认从 [seenzus-gateway-releases](https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json) 检查稳定版，发行说明见[公开版本页](https://github.com/neuron-future/seenzus-gateway-releases/releases)。未配置公钥的测试版需手动更新到可信首版。签名与发布步骤见[架构说明](ARCHITECTURE.md#8-签名更新)。

## Companion services / 伴随服务

The supplied engine template selects the API, onboarding and recorder integrations explicitly. Enabling the entire upstream `default_config:` bundle also requests media and discovery services. Its `go2rtc` dependency requires a separate binary that this headless image does not ship.

| Service | Deployment |
|---|---|
| Mosquitto | Local MQTT devices and Zigbee2MQTT use `mosquitto:1883` inside Compose. The broker requires a local account. Host access defaults to loopback. Set `SEENZUS_GATEWAY_MQTT_BIND` to the gateway's LAN address to serve local devices. The seenzus connector has a separate cloud connection. |
| Zigbee2MQTT | On Linux set `SEENZUS_GATEWAY_ZIGBEE_DEVICE` to the stable `/dev/serial/by-id/…` path. Open its local setup at port 8080, select the adapter and enter broker credentials. The full-file Zigbee profile also starts Mosquitto. |
| Matter Server | The template targets native Linux with working IPv6 and multicast. Host networking serves discovery, while the WebSocket API binds to the Docker host-gateway address (`SEENZUS_GATEWAY_MATTER_BIND`, default `172.17.0.1`). Set this to the actual host-gateway IP and connect the engine to `ws://host.docker.internal:5580/ws`. Fabric data persists under `matter/`. Local Bluetooth commissioning requires a host-specific BlueZ setup. |

使用 CLI 时，`seenzus-gateway service enable mosquitto` 自动配置本地账号并连接引擎。直接部署 Compose 的管理员可用下面的命令创建或更新独立数据卷中的 `devices` 用户，密码由终端提示输入。串口和组播是否可用，请在原生 Linux 实机上确认。

```sh
docker compose -f deploy/compose.full.yml run --rm --no-deps mosquitto sh -ec 'umask 077; touch /mosquitto/data/passwords; mosquitto_passwd /mosquitto/data/passwords devices; chown mosquitto:mosquitto /mosquitto/data/passwords'
docker compose -f deploy/compose.base.yml -f deploy/compose.mosquitto.yml up -d
# Single-file alternative, same project and data paths
docker compose -f deploy/compose.full.yml --profile zigbee2mqtt up -d
```

For adapter setup and host networking requirements, see [Zigbee2MQTT Docker installation](https://www.zigbee2mqtt.io/guide/installation/02_docker.html) and [Matter Server Docker installation](https://github.com/matter-js/python-matter-server/blob/main/docs/docker.md).
