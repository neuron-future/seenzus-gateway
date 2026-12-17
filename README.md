# seenzus-gateway

**seenzus-gateway — by Neuron Future**

Private Development Repo — Not Yet Open-Sourced

seenzus-gateway is a local device gateway for AI agents. It gives clients such as Codex, Claude Code, Cursor and seenzus a shared view of device identities and state. The client supplies the model and the gateway connects to devices.

seenzus-gateway 把不同协议的设备接入同一台本地网关。Go 守护进程维护设备池、七天历史记录与备份。通过 MCP 让 Agent 接入设备，或运行 `seenzus-gateway ui --open` 在浏览器查看本机网关、授权账号及配对 seenzus。[架构规格](docs/ARCHITECTURE.md)

## Install / 从发布包安装

先对照可信渠道的 `SHA256SUMS.txt` 核对 0.3.2 ZIP，再解压。安装脚本要求 Docker 和 Compose，优先复用本机 `seenzus-gateway-engine:2026.12.1`。缺镜像时，正式发布包按 `engine-image.txt` 中的多架构摘要拉取，未发布的本地 ZIP 则从包内 engine 目录构建。单独下载二进制时可用 `-EngineImage` 或 `--engine-image` 传入可信的 `ghcr.io/neuron-future/seenzus-gateway-engine@sha256:<64位摘要>`。首次构建和引擎首次初始化可能需要联网安装依赖。Windows 请在普通用户 PowerShell 执行，先预览，再安装。下面以 Codex 为例。

```powershell
.\scripts\install.ps1 -DryRun -Client codex
.\scripts\install.ps1 -Client codex
# 在本仓库里试跑时，改用以下命令
.\scripts\install.ps1 -BinaryPath .\output\m3\bin\seenzus-gateway.exe -Client codex
```

Docker Desktop 使用当前用户的登录任务，安装到 `%LOCALAPPDATA%\Programs\seenzus-gateway\bin`。重新打开终端和 Agent，再访问 [本机仪表盘](http://127.0.0.1:9792/)。新安装将引擎放在 18123，原有数据目录保留原端口。仅 Windows 的 hosts 配置需要单独同意提权。若已有同名记录、局域网名称冲突或不希望修改系统文件，用 `-NoHosts` 跳过并在授权页粘贴回调。占用 8123 也会阻止自动接收。仅系统级 Docker 配合管理员使用 `-Mode service`，个人 Agent 分开配置。

Linux 用户单元和 macOS 登录代理使用 `~/.local/bin/seenzus-gateway`。解压后先给文件加执行权限，按需把该目录加入 shell 的 PATH。Linux 系统模式单独以管理员运行，选 `--scope system`，使用 `/usr/local/bin/seenzus-gateway` 和 `/var/lib/seenzus-gateway`。下载引导可改用 `--release-url` 和可信的 `--sha256`（PowerShell 对应 `-ReleaseUrl` 与 `-Sha256`），仅支持 GitHub Release 二进制地址。

```sh
chmod +x seenzus-gateway
sh scripts/install.sh --scope user --client codex --dry-run
sh scripts/install.sh --scope user --client codex
```

脚本调用 `seenzus-gateway install --yes`。省略客户端可只装网关。之后运行 `seenzus-gateway agent install --client codex --yes`，也可选 claude、agy、cursor 或 all，追加 `--read-only` 限制写操作。配置包含共用 Skill 和本机 `seenzus-gateway mcp serve`，不写入网关令牌。授权时用 `seenzus-gateway auth wait ID --json` 等待下一步。卸载请沿用原模式与客户端，执行 `.\scripts\uninstall.ps1 -Client codex -Yes` 或 `sh scripts/uninstall.sh --client codex --yes`。直接使用 CLI 时先 `seenzus-gateway agent uninstall --client codex --yes` 再 `seenzus-gateway uninstall --yes`。均可先用 `--dry-run` 预览。默认保留数据，确认已有备份后才选 `--purge-data`（PowerShell 为 `-PurgeData`）。

保留同版本解压目录供卸载时校验，或传 `-Sha256` / `--sha256` 指定已安装可执行文件的可信摘要。在源码树中卸载脚本默认使用 `output/m3/release/SHA256SUMS.txt`。安装器在二进制目录保留一个空的并发锁文件。

安装或卸载 Agent 前请暂停客户端编辑配置。原文备份为 `.bak`。同目录的 `.seenzus-gateway-recovery-*` 保留被替换的原文件，也能接收编辑器通过旧句柄保存的更新。请按凭据文件保护两类副本。卸载中断且主程序已删除时，请从原版完整 ZIP 或保留了同版发布产物的源码目录重跑卸载命令，沿用原有模式和清除选项。

### 系统服务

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

控制面用宿主网络，只监听回环 9792，关闭免登录。远程操作可用 `ssh -L 9792:127.0.0.1:9792 user@nas`，栈运行期间在 NAS 的项目目录执行 `docker compose -f deploy/compose.full.yml exec seenzus-gateway seenzus-gateway ui`，在本人浏览器中打开短时链接。不要分享链接或公网转发。容器没有 Docker socket，伴随服务使用下文 profiles，停机后备份整个数据目录。小米回调在原授权页粘贴。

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

首次部署须使用已核对更新公钥的正式构建。源码默认不内置 Ed25519 信任公钥。未配置时守护进程正常启动，更新检查、下载和安装均关闭，状态显示 `signing_key_configured=false`。正式发版由 CI 派生新仓公钥，通过 `-ldflags` 和镜像参数 `OTA_PUBLIC_KEY_HEX` 注入。正式版默认从 [seenzus-gateway-ota](https://neuron-future.github.io/seenzus-gateway-ota/ota/stable/ota-manifest.json) 检查稳定版，发行说明见[公开版本页](https://github.com/neuron-future/seenzus-gateway-ota/releases)。未配置公钥的测试版需手动更新到可信首版。签名与发布步骤见[架构说明](docs/ARCHITECTURE.md#8-签名更新)。

## Build and start / 构建与启动

Run from the repository root with Go 1.27 and Docker Compose. On Windows, build with `-o seenzus-gateway.exe` and invoke `.\seenzus-gateway.exe`. Choose an empty data directory for the first start.

```sh
docker build -f engine/Dockerfile -t seenzus-gateway-engine:2026.12.1 .
go build -o seenzus-gateway ./cmd/seenzus-gateway
export SEENZUS_GATEWAY_HOME="$PWD/output/gateway"
./seenzus-gateway up
./seenzus-gateway ui --open
./seenzus-gateway service enable mosquitto
./seenzus-gateway doctor --json
./seenzus-gateway device list --fields id,name,online
./seenzus-gateway down
```

首次启动自动创建管理员、签发引擎凭据并清理三个预装配置条目。默认回环端口为守护进程 9792、引擎 8123、本地 MQTT 1883。首次运行前可用 `SEENZUS_GATEWAY_LISTEN`、`SEENZUS_GATEWAY_PORT` 和 `SEENZUS_GATEWAY_MQTT_PORT` 分别指定。此后网关从数据目录读取端口和绑定。运行 `seenzus-gateway --help --json` 查看全部命令。[CLI 与 HTTP 接口](docs/CONTROL_API.md)

The default image includes English and Simplified Chinese. To add Japanese at build time, pass `--build-arg SEENZUS_GATEWAY_LANGUAGES=en,zh-Hans,ja` and use a different local tag. Translations come from the same Core wheel. Set `UV_INDEX_URL` at runtime to choose a PyPI mirror. For the build, pass `--build-arg UV_INDEX_URL=https://mirrors.aliyun.com/pypi/simple`. Each supported Core version uses its own constraints file and derives the frontend version and dependency directory from the Core release.

## Community integrations / 社区集成

See [社区集成镜像与首次安装](docs/COMMUNITY.md) for trusted ZIP pins in `catalog.json`, ordered HTTPS mirrors with optional GitHub fallback, first-install discovery and the managed engine's `SEENZUS_GATEWAY_UV_INDEX_URL` setting. GitHub and PyPI remain the defaults.

## Companion services / 伴随服务

The supplied engine template selects the API, onboarding and recorder integrations explicitly. Enabling the entire upstream `default_config:` bundle also requests media and discovery services. Its `go2rtc` dependency requires a separate binary that this headless image does not ship.

| Service | Deployment |
|---|---|
| Mosquitto | Local MQTT devices and Zigbee2MQTT use `mosquitto:1883` inside Compose. The broker requires a local account. Host access defaults to loopback. Set `SEENZUS_GATEWAY_MQTT_BIND` to the gateway's LAN address to serve local devices. The seenzus connector has a separate cloud connection. |
| Zigbee2MQTT | On Linux set `SEENZUS_GATEWAY_ZIGBEE_DEVICE` to the stable `/dev/serial/by-id/…` path. Open its local setup at port 8080, select the adapter and enter broker credentials. The full-file Zigbee profile also starts Mosquitto. |
| Matter Server | The template targets native Linux with working IPv6 and multicast. Host networking serves discovery, while the WebSocket API binds to the Docker host-gateway address (`SEENZUS_GATEWAY_MATTER_BIND`, default `172.17.0.1`). Set this to the actual host-gateway IP and connect the engine to `ws://host.docker.internal:5580/ws`. Fabric data persists under `matter/`. Local Bluetooth commissioning requires a host-specific BlueZ setup. |

使用 CLI 时，`seenzus-gateway service enable mosquitto` 自动配置本地账号并连接引擎。直接部署 Compose 的管理员可用下面的命令创建或更新独立数据卷中的 `devices` 用户，密码由终端提示输入。现场串口和组播验证在原生 Linux 实机阶段执行。

```sh
docker compose -f deploy/compose.full.yml run --rm --no-deps mosquitto sh -ec 'umask 077; touch /mosquitto/data/passwords; mosquitto_passwd /mosquitto/data/passwords devices; chown mosquitto:mosquitto /mosquitto/data/passwords'
docker compose -f deploy/compose.base.yml -f deploy/compose.mosquitto.yml up -d
# Single-file alternative, same project and data paths
docker compose -f deploy/compose.full.yml --profile zigbee2mqtt up -d
```

For adapter setup and host networking requirements, see [Zigbee2MQTT Docker installation](https://www.zigbee2mqtt.io/guide/installation/02_docker.html) and [Matter Server Docker installation](https://github.com/matter-js/python-matter-server/blob/main/docs/docker.md).

## Verify / 本地复核

M1 验收使用 Go 1.27、支持 Go race detector 的 C 编译器、Python 3.11+、paho-mqtt 2.x、Docker Compose 和前述本地引擎镜像。跨语言测试从 `SEENZUS_GATEWAY_BRIDGE_REFERENCE` 指定的只读上游插件目录加载协议。设置 `SEENZUS_GATEWAY_TEST_ENGINE=1` 可同时运行容器启停与凭据恢复回归。

```sh
go test -race ./...
go vet ./...
python -B scripts/verify_m1.py --binary ./seenzus-gateway
```

容器验收使用随机回环端口、经认证的本地 Mosquitto、模拟温湿度计和开关。脚本在 `output/m0-m1/m1-e2e.json` 记录内存、心跳、控制回读、备份恢复及清理结果。

The host verifier needs Python with `websockets.sync.client` (tested with 17.0.1). Supply paths to independently obtained plugin directories. The test mounts them read-only, stops before third-party login or cloud pairing, and removes both disposable containers and their data. Evidence is written under the ignored `output/m0-m1/` directory.

```sh
python -B engine/verify_m0.py --xiaomi-home /path/to/xiaomi_home --seenzus-bridge /path/to/seenzus_bridge
```

Run `python -B engine/verify_release.py` to compare the local amd64 image against the v3 reference and check all eight Compose profile combinations. For an arm64 build on an amd64 developer host, use `docker buildx build --platform linux/arm64 --load -t seenzus-gateway-engine:2026.12.1-arm64 -f engine/Dockerfile .`.

## Attribution / 归属

seenzus-gateway uses the Apache-2.0 licensed Home Assistant Core as its device engine. seenzus-gateway is independent of Home Assistant and the Open Home Foundation, and neither endorses this project. Community integrations remain subject to their upstream licenses. [License](LICENSE) · [Notice](NOTICE)

## 许可与源码

运行 `seenzus-gateway notices` 可离线查看完整许可。随包的 [NOTICE](NOTICE) 和 [第三方声明](THIRD_PARTY_NOTICES.txt) 说明了对应源码的获取方式和书面要约。

### OTA 公钥与引擎对应源码

管理员须通过独立渠道核实签发公钥，将 64 位小写十六进制值存入仓库变量 `SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX`，与签名 Secret 分开管理。首次发布也必须核对。之后还要验证当前 stable 清单签名和公钥连续性。仅当有意轮换时，将 `SEENZUS_GATEWAY_OTA_ALLOW_KEY_ROTATION_TO` 临时设置为已批准的新公钥，完成后立即清空。布尔值不能授权轮换。旧客户端需要从独立可信渠道重新安装带新公钥的程序。

在 [公开发行页](https://github.com/neuron-future/seenzus-gateway-ota/releases) 选择版本，按 GHCR 摘要匹配 `engine-debian-packages.tsv`，下载对应源码归档和 `engine-debian-sources.SHA256SUMS.txt`。校验所有文件后，按顺序合并分卷。许可及离线源码请求方式见 [NOTICE](NOTICE)。
