# seenzus-gateway 架构与接口约定

seenzus-gateway 把协议、账号和设备状态集中在一台本地网关。Agent 提供模型和交互，网关负责确定性的发现、读取与控制。设备历史默认保留七天。项目包含引擎和部署模板、Go 守护进程、CLI、设备池、备份、内置连接器、MCP、Web 和主机安装程序。[现有控制接口](CONTROL_API.md)

## 1. 引擎与运行目录

Go 守护进程通过本地 REST 和 WebSocket 访问 `seenzus-gateway-engine`。CLI、MCP 与 Web 均调用同一个守护进程，复用其授权、状态缓存和命令分发逻辑。引擎使用 Python 3.14、独立 venv 与 uv，保留内置集成代码、numpy 和版本匹配的前端空壳。默认语言为英文和简体中文，其他语言由镜像构建参数选择。启动时创建版本隔离的运行时依赖目录，配置文件只在首次缺失时生成。引擎端口默认限宿主机回环接口。

## 2. 入站集成与授权

每个接入账号对应一个独立的 config entry。设备及实体保存来源 `integration_instance_id` 与稳定注册表 ID，同名设备可分属不同账号。同一集成是否接受多个实例取决于其配置流。内置集成由引擎提供；社区目录保存上游仓库、版本和许可信息。用户确认许可后本地拉取。限个人或非商用的集成会显示提示。

配置流驱动器将表单、局域网发现、外部授权转换成幂等会话。创建条目后等待 `loaded`，断线、`setup_error`、重新授权等状态进入 `doctor`、Web 与 MCP。远程请求用 MCP OAuth 或可吊销的 Bearer 授权。第三方账号绑定是另一段会话：URL elicitation 提供一次性 `/auth/<session_id>` 链接，旧客户端显示链接或二维码。浏览器完成授权；凭据仅保存在网关受限目录，工具结果只回报状态。

第三方登录的回调适配放在控制面。Linux 网关先检查 mDNS 名称和端口冲突，再限时启用回调别名及指定 webhook 转发；受限网络使用专属授权引导。

### 暂缓提供的集成

许可条件尚未确认的集成当前版本不提供，名单见 `internal/availability`。目录、搜索、CLI、Web、MCP 和远程接入都不列出它们，新的接入和安装返回 `integration_unavailable`。适配代码保留。已有的接入照常查看、控制、重新授权和移除，网页不显示对应品牌图标。

标准版支持[米家固定版本](COMMUNITY.md)按需安装，仍限制 `xiaomi_miio` 和小米品牌图标。旧字段 `offer_deferred_integrations` 仅保留配置兼容性，不能解除限制。设为 `true` 时专用内测也会拒绝新接入。CLI、Web、MCP 和远程接口都不能修改，恢复备份时沿用当前值。

## 3. 伴随服务

宿主机按需组合 Compose 文件。Mosquitto 接局域网 MQTT 设备；Zigbee2MQTT 使用指定协调器并把设备发布到本地 broker；Matter Server 使用宿主机 IPv6/mDNS 网络和自己的 fabric 存储。启用服务后，控制面还需创建对应的引擎配置项并确认加载。引擎容器无需 Docker 管理权限。串口和蓝牙硬件以原生 Linux 为准，桌面平台的硬件转发需自行验证。

## 4. 设备池、出站连接器与备份

守护进程以 device registry 和 entity registry 关联已授权第三方实例，按设备聚合可见实体。启动时构建快照，再合并实时变更；重连时重新取快照。对 CLI、MCP、Web 与出站连接器使用同一过滤结果，防止备份、人员、区域等系统实体进入设备池。

当前只允许一个活动的 `seenzus connector`，配置结构保留连接器数组。扫码明确环境与绑定对象，Go 连接器直连目标 MQTT Broker；本地 Mosquitto 专用于本地设备。跨语言契约测试覆盖 presence、catalog、状态变化、目标设备控制和关联回执，按消息 ID 去重并回读状态。兼容协议版本保存在报文层。后续连接器可通过 Webhook、MQTT 或独立进程扩展。

备份范围包含守护配置、凭据、引擎 `/config`、各伴随服务数据及 Compose 描述。生成一致性快照；恢复须经显式确认。凭据随快照按同等访问级别保护。

## 5. CLI、MCP 与本地 Web

| 接口 | 契约 |
|---|---|
| 常用命令 | `seenzus-gateway up/down/status/doctor`，`seenzus-gateway mcp serve/config` |
| 资源命令 | integration（search/install/connect/list/reauth/remove）、service（list/enable/disable/logs）、device（list/get/history/call）、connector（bind seenzus/status/unbind/dismiss）、backup（create/list/restore）、target（add/use/list/remove） |
| 脚本调用 | 非 TTY 或 `--json` 输出 JSON，stdout 放数据、stderr 放进度。`--target` 选择网关，`--fields`、`--limit` 限制输出；写入支持 dry-run，凭据从 stdin 或受限文件读入。退出码 0/1/2/3/4 对应成功、运行失败、参数错误、等待授权、服务未就绪。 |

MCP 支持 stdio 与 Streamable HTTP `/mcp`。远程访问要求认证；`--read-only` 由服务端执行。五个读工具为 `seenzus_gateway_get_status`、`seenzus_gateway_search_integrations`、`seenzus_gateway_list_devices`、`seenzus_gateway_get_device`、`seenzus_gateway_get_device_history`。四个写工具为 `seenzus_gateway_control_device`、`seenzus_gateway_connect_integration`、`seenzus_gateway_set_service`、`seenzus_gateway_configure_connector`。删除集成和恢复备份默认留在需确认的本地管理界面。工具声明读写属性与适用边界，并返回可操作的错误信息。

静态 Web 资源由 Go 嵌入。主页面聚合健康、账号、服务与设备详情，异常旁提供恢复入口；独立授权页专注当前会话。调用方可通过 CLI 或 MCP 接入，无需开启浏览器仪表盘。

### 连接 seenzus 的提示

连接 seenzus 是可选的，不影响本地查看和控制。提示只出现在三处：

- 第一台设备接好后，授权会话的完成结果带一次 `suggestion`，由 AI 转告用户。已连接、已提示或已谢绝时不带。
- 仪表盘的 seenzus 连接器面板里有常驻入口，没有弹窗。
- 用户想要定时、联动、在外面控制或多人共用时，AI 说明网关做不到，并给出 seenzus 的地址。

用户谢绝后，AI 调用 `connector dismiss`，`config.json` 记下 `seenzus_tip: "declined"`，连接器状态里的 `suggest` 变为 `false`，恢复备份也不会清掉。链接只带固定的 `source=gateway`，不含任何用户、设备或网关信息。

### 设备控制权限

AI、Chat、自动任务和手动操作共用设备池和写权限检查。各入口可传的参数遵循各自的协议。网关不再根据发起者、实体名称、型号、同设备的其他实体、温度单位、模式或选项关键词限制动作。门锁解锁、阀门开启、报警撤防、燃气阀控制及温度设定都可以执行。MCP 不接收设备 PIN，详见[服务参数](CONTROL_API.md#device-service-permissions)。只需查看状态时，请签发只读令牌。

设备控制仍以认证和归属为前提。CLI、本机 HTTP、网页、MCP 和 seenzus 连接器共用设备池。只读入口不能写入，远程命令和局域网票据必须符合原绑定的授权。旧版 [本人操作标记](GATEWAY_INTEGRATIONS.md#本人操作标记) 不改变权限。

- 本机调用选择一个明确实体，或选择一个能唯一解析到实体的设备。远程设备服务每次可带 1 到 64 个同域实体 ID，先检查原数量再去重。同一批内可以包含不同用途的设备。任一显式目标不存在、归属有变或带有可识别的成员字段，整批在下发前失败。
- 预览只检查缓存和参数。执行前重新核对设备、实体注册 ID、来源实例、可见性和分组。只向固定设备服务路径发送经校验的参数和目标 ID，不透传任意路径、模板、脚本变量、命令字符串或额外选择器。
- `internal/pool/actions.go` 列出 21 个设备服务域。燃气阀使用 `valve` 域，`device_class=gas` 表示设备类别。燃气传感器只提供读数。`valve.set_valve_position` 的 `position` 和 `climate.set_humidity` 的 `humidity` 必须是 0 到 100 的整数，预览和执行均拒绝非整数。
- 场景、脚本和输入辅助实体也必须关联到已授权设备及已加载的来源实例。`scene.turn_on` 触发上游引擎或桥接器预设的场景。网关核对场景实体本身的注册身份、设备归属、来源和可见性，不展开或逐一校验桥接器内部的场景成员。例如 Lutron Caséta 的 Smart Bridge 可只上报场景实体，不列出成员。64 项上限只计算请求中的显式 ID，实际受影响的设备可能更多，也可能不在设备池内。回读场景触发时间不能证明每个成员都已执行。
- 空调可以单设温度、同时指定运行模式，或设置一对有序的温度上下限。网关检查参数名称、类型和组合，设备能力及具体可用范围由引擎和设备确定。按钮和场景需要观察到状态更新才能确认，其他动作按状态或属性回读。结果未知时先核对当前状态与时间，不自动重发。
- [局域网直连](GATEWAY_LAN.md) 的协议只传递单个已授权开关动作。其他服务走已认证的设备控制接口。

回环只限定网络来源，不能区分本机系统账户。登录和会话证明也无法证明本人当次点按。不要在不受信任的多用户主机上依赖个人版自动登录实现隔离。使用独立受控主机并按需分配只读令牌。

## 6. 部署形态

Linux 使用 systemd 与原生容器引擎。NAS 部署延期。macOS 使用 launchd 与容器引擎。Windows 按 Docker 的运行身份选系统服务或用户会话后台启动。控制面采用 Go，三端共享一个内核。入站品牌扩展走索引，本地协议扩展走 Compose，出站扩展走连接器契约。

## 7. 主机安装与 NAS

机器级部署先用独立的 `seenzus-gateway-init` 容器初始化管理员。该容器只有自己的回环，服务账户通过受保护的引擎数据卷接收一次性凭据。守护进程将凭据持久化到私有存储后删除交接文件。常驻引擎在每次启动前检查管理员及用户步骤的持久状态，缺失时拒绝启动。原生系统服务此后才使用宿主回环。NAS 不映射引擎端口，HTTP、WebSocket 和登录回调统一经独立卷内的 Unix 套接字，连接失败时不会退回宿主 TCP。

`seenzus-gateway install --dry-run` 展示本机变更，确认后换用 `--yes`。Windows Desktop 用登录任务，系统 Docker 可显式选服务。Windows 仅为固定回环映射请求 UAC，可用 `--no-hosts` 跳过。新装引擎使用 18123，给授权监听预留 8123。Linux 用 systemd 用户或系统单元，macOS 用当前用户 LaunchAgent。安装凭据记录目标和文件摘要。`seenzus-gateway uninstall --yes` 注销自启并保留数据，另选 `--purge-data` 时核对数据归属。

个人客户端用 `seenzus-gateway agent install --client codex --yes` 写入共享 Skill 及 `seenzus-gateway mcp serve` 的绝对路径配置。可改选 claude、agy、cursor、all 或追加 `--read-only`。用 `seenzus-gateway auth wait ID --json` 等待授权。卸载二进制前先执行 `seenzus-gateway agent uninstall --client codex --yes`。四个安装管理命令只在本地 CLI 执行。

本次不提供 NAS 部署。`deploy/compose.full.yml` 是保留模板，不是首发启动入口。

## 8. 签名更新

### 检查与权限

`seenzus-gateway update status` 读取本地状态。仪表盘沿用网关状态轮询，MCP 的 `seenzus_gateway_get_status` 通过 `update` 或 `all` 分区读取摘要。检查、配置、隐藏提示、安装与回滚都需要管理员权限。运行中的网关需能写入专用数据目录。

`seenzus-gateway update config` 默认启用稳定通道和自动下载，关闭自动安装。检查间隔默认 360 分钟并加入随机抖动，可配置为 15 至 10080 分钟。默认清单地址为 `https://neuron-future.github.io/seenzus-gateway-releases/ota/stable/ota-manifest.json`，测试通道使用 `beta` 子目录。自建源只允许管理员在本机 `config.json` 的 `update.manifest_url` 中指定可信 HTTPS 地址。更换来源不会更换内置验签公钥。

`seenzus-gateway update check` 主动检查，`--download` 请求预下载。已绑定的 seenzus 连接器只响应轻量 `update_check` 唤醒，同一网关至少间隔 60 秒才接受下一次。网关不从消息中读取下载地址、版本或摘要。仅管理员明确同时开启自动下载和自动安装时，定时检查才可触发无人值守安装。MQTT 唤醒不触发安装。`seenzus-gateway update dismiss X.Y.Z` 只影响该版的通知。

### 校验与恢复

网关仅使用直达 HTTPS。先校验 `ota-manifest.json` 原始 UTF-8 字节对应的独立 Ed25519 签名，再选择同通道、严格高于当前版本的 `X.Y.Z` 与匹配的系统和架构。清单的 `targets` 按 `GOOS-GOARCH` 索引。每条记录提供 `url`、`size` 和小写十六进制 `sha256`。网关核对字节数、摘要和平台格式后，才将受限目录 `updates/staging/<version>/` 中的候选标记为 `ready`。单个二进制最多 128 MiB。Windows Service（service）、Docker/NAS 和无法安全替换程序的安装采用 `notify_only`，只检查签名清单，不下载候选或创建替换事务。管理员在 Program Files 下已校验的新版发行包根目录以管理员 PowerShell 预检新包，保留数据卸载旧服务，成功后运行 `.\scripts\install.ps1 -Mode service`，容器由管理员在原项目中通过 Compose 升级。

Windows 计划任务（task）、Linux systemd 和 macOS launchd 支持一键原生 OTA 与自动回滚。

`seenzus-gateway update apply` 替换前再次校验候选，保留旧程序，并在安装锁内同步收据摘要。`updates/state.json` 保存状态，`updates/pending.json` 记录待确认事务及旧摘要。新进程需在健康窗口内加载配置并恢复控制面，默认窗口 60 秒。若崩溃或超时，恢复旧程序与收据，记录失败版本以避免反复安装。`seenzus-gateway update rollback` 可撤回最近一次已确认的更新。二进制回滚不恢复用户数据快照。正式包的引擎引用固定在二进制内。不同摘要必须停止并改用匹配的新 ZIP 预检，同摘要只复核原镜像。仅非固定构建可按签名清单通过 `seenzus-gateway update apply --engine --yes` 单独确认托管引擎更新。

### 发布与密钥

常规 `python -B scripts/release.py` 仍生成四个平台的原生程序、ZIP、离线 `manifest.json` 和 `SHA256SUMS.txt`。源码默认不内置 Ed25519 信任公钥，未配置时守护进程可用，更新状态显示 `signing_key_configured=false`，拒绝清单、下载和安装。CI 在写入远端之前校验签名种子的 Base64 编码和 32 字节长度，派生新仓公钥 `OTA_PUBLIC_KEY_HEX`，通过 `-ldflags` 写入四平台程序和控制面镜像。推送前核对四份签名产物及镜像构建中的公钥，发布时再次核对 `ota-public-key.hex`、清单签名和产物。未配置公钥的安装需手动更新到可信首版。签名种子仅通过签名步骤的受限 Secret 和标准输入管道提供，不写入源码、命令参数、工作区、日志或发行包。更换密钥需经独立可信渠道重新安装固定新公钥的发行包。

正式签发以私有仓 `.github/workflows/release.yml` 为准。签名使用 Python cryptography 40 以上和受保护的标准输入。实际 `scripts/release.py` 调用同时传入 `--tag`、`--engine-image`、`--engine-packages`、`--proof-dir`、`--ota-sign-stdin`、`--ota-channel stable` 及固定 `--ota-base-url https://neuron-future.github.io/seenzus-gateway-releases/ota`，不得用不带这些输入的本地测试包替代。

签名构建向 Go 链接器传递公钥及固定的官方引擎引用，额外产出 `ota-manifest.json`、64 字节原始签名 `ota-manifest.json.sig` 和公开的 `ota-public-key.hex`。所有文件均计入校验和。验包检查签名、清单与原生包的一致性，以及二进制中的公钥。发布前须通过独立可信渠道核对公钥，客户端始终使用编译时固定的公钥。构建容器时用 `--build-arg OTA_PUBLIC_KEY_HEX=<64位小写十六进制公钥>` 传入同一公开值。

本地打包脚本不发布文件。开发仓 `neuron-future/seenzus-gateway` 的发布工作流将与程序版本一致的 `vX.Y.Z` 标签映射到 `stable`。发布前核对上一版五项和 latest，首次外部发布前在私有仓单独保留并回读签名恢复批次。重跑只能使用同一提交的原批次。源码必须先匿名读回核验，才可写入 GHCR。五项安装资产以非 latest 公开，全部匿名复核后才可提升当前 stable 并回读 latest。工作流要求同时配置仅用于公开仓发行的 `SEENZUS_GATEWAY_OTA_RELEASE_TOKEN`、 `SEENZUS_GATEWAY_OTA_SIGNING_KEY_B64` 和仅对公开仓有写权限的 `SEENZUS_GATEWAY_OTA_PAGES_DEPLOY_KEY`。构建后核对内置公钥、签名、镜像摘要和四个平台的文件路径与字节，再使用固定 GitHub 主机公钥的 SSH 连接发布。

公开仓 `neuron-future/seenzus-gateway-releases` 的 Pages 包括通道签名、清单、公钥、版本目录程序、三份许可、引擎包清单和对应源码校验和。公开分支和版本标签原子推送。开发仓保留全套制品。公开仓的 `vX.Y.Z` 提供经私有制品回读校验的四个 ZIP 和仅列这些 ZIP 的 `SHA256SUMS.txt`。引擎对应源码使用独立标签 `engine-sources-vX.Y.Z`。发行说明仅允许 [公开版本页](https://github.com/neuron-future/seenzus-gateway-releases/releases) 或其 `/tag/vX.Y.Z` 链接。发布后核对 Pages 清单、签名与二进制均可通过 HTTPS 直达，原始字节保持不变。可用 `python -B -m unittest scripts/test_ota_release.py` 做离线回归，测试只使用内存中的一次性密钥。

发布时按引擎索引摘要读取两种架构的镜像，导出 `engine-debian-packages.tsv`。清单随发版附件、ZIP、OTA 版本及通道目录交付。发布方须按 [书面要约](../NOTICE) 保留各版本的完整对应源码和构建材料。通过 `seenzus-gateway notices` 可查看随程序嵌入的许可全文。

### 自定义环境与管理授权

Linux 系统安装（`/var/lib/seenzus-gateway`）在创建连接器时读取 [管理员映射](CONTROL_API.md#linux-system-installations)。默认关闭。管理员可在 `/etc/seenzus-gateway-origins.conf` 中逐行填写 `https://relay.example.test my-lab`。文件须由 root 所有，权限 0600，常规文件且只有一个硬链接。守护进程拒绝符号链接、重复来源和不合法的配置，任一错误停用整张映射表。修改后重启服务。

守护进程以自身挂载命名空间的根目录为信任起点，使用 `openat2` 逐级打开并固定目录和文件描述符。`/`、`/etc` 和策略文件必须位于同一挂载。独立挂载、绑定挂载、内核不支持或沙箱禁止该调用时，映射均不可用。

新建中继邀请时，守护进程按 API 地址的 HTTPS 来源匹配。设备流和传统回调的邀请页使用相同规则，域名忽略大小写，IPv6 地址按数值比较，缺省端口按 443 处理。路径不参与来源匹配，同一来源下所有路径都必须受控。系统安装拒绝调用方指定标签，未命中的自定义来源仍为 `custom`。映射只为新配对分配标签，已提交绑定保留原标签。个人安装仍可由本机操作员为单次配对指定标签。

当前映射表包含的标签仅在线时通告集成配对能力。未列入映射表的既有标签沿用原有离线通告和 MQTT 遗嘱行为，包括 Windows 系统安装和映射缺失、为空或无效的情况。

本机守护进程默认不信任自定义环境。受管 Linux 系统由管理员单独创建 `/etc/seenzus-gateway-trusted-environments.conf`，沿用来源文件的属主、0600 权限、单链接、16 KiB 上限和挂载约束。只写一行，例如 `my-lab,second-lab`，允许末尾一个 LF。标签须匹配 `^[a-z0-9-]{1,32}$`。重复、空项、空格、保留标签（`cn`、`global`、`custom`）、文件不安全或路径校验失败均关闭自定义信任。空文件也关闭自定义信任。修改后重启服务。

确认名单文件不存在时沿用进程环境变量 `SEENZUS_GATEWAY_TRUSTED_CUSTOM_ENVIRONMENTS`。两者同时配置时取交集。Windows 和个人安装仍只读原环境变量。系统安装器拒绝单元覆盖，切勿通过 drop-in 配置信任。旧版单元无需变更。更换二进制时按原流程保留数据卸载旧版后再安装，管理员文件会保留，重装前须复核。

仅授权由本机操作者控制的服务。标签本身不授予权限，同名绑定共用信任规则。MCP、Web 和远程接口均无法改写名单。未授权绑定不通告 `integration_pairing`，V2 管理和 LAN grant 请求返回 403，TLS 与绑定屏障始终生效。

### 发布审批与对应源码

管理员须通过独立渠道核实签发公钥，将 64 位小写十六进制值存入仓库变量 `SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX`，与签名 Secret 分开管理。首次发布也必须核对。之后还要验证当前 stable 清单签名和公钥连续性。仅当有意轮换时，将 `SEENZUS_GATEWAY_OTA_ALLOW_KEY_ROTATION_TO` 临时设置为已批准的新公钥，完成后立即清空。布尔值不能授权轮换。旧客户端需要从独立可信渠道重新安装带新公钥的程序。

新签发在 inspect 和 publish 阶段分别验证签名种子、独立批准公钥和公开仓 main 上的 stable 状态，在远端写入前再次核对。脚本 `ota_pages.py` 必须接收 `--expected-public-key`，轮换时另传 `--allow-key-rotation-to`。公开仓应预先存在 main 分支、开启 Issues 并允许匿名下载。为公开 Release 及源码标签单独配置 `SEENZUS_GATEWAY_OTA_RELEASE_TOKEN`，仅限公开发行仓的 Contents 读写。SSH 部署密钥负责 Pages 主分支与正式版标签的原子推送。

历史标签只读核验和缺失发行的恢复须由受保护的 `SEENZUS_GATEWAY_OTA_HISTORICAL_KEYS` 独立登记版本、原提交、公钥与原始签名批次目录摘要。只允许有原始标签、完整原批次及独立核验的更新 stable 的历史版本。不读取旧签名种子，不构建、不重签、不改 latest。新版本及当前通道仍使用当前批准公钥。恢复窗口、受限备份和额度需另行确认。

引擎构建标签为 `<引擎版本>-gateway-<网关版本>`，例如 `2026.12.2-gateway-0.3.2`。安装始终使用签名固定的多架构摘要。公开源码前先核对引擎、控制面两个目标标签；上传前后再次核验。冲突或未知状态停止。同一版本重试只用原批次，新版本有独立标签和对应源码证明，即使底层引擎版本相同也可能需要手动换包。

工作流把两架构引擎导出为本地 OCI，验证索引、各架构配置和层摘要。容器内按精确版本下载 Debian 源码，必要时查询 Snapshot。校验每个 .dsc 的完整 SHA-256 列表后，归档源码、补丁、构建文件、两架构元数据及镜像摘要清单，并读回校验。单文件大于 1900 MiB 时按 part-aa、part-ab 顺序分卷。任何缺包或摘要不符都会停止发布。首次公开写入前核对 stable 严格递增和批准公钥。先在已核对的公开仓 main 提交上发布独立源码标签，显式关闭 latest，逐个匿名下载并核验全部附件，再用 skopeo 保留已审计 OCI 摘要推送并以发布身份读回。新发行在推进 Pages 和正式标签前、原批次恢复在继续发布前，均须用空环境的独立进程按两份清单中的固定引用向 GHCR 请求匿名只读票据，完整下载并逐级核对索引、Linux amd64 与 arm64 清单、配置和全部层。安装包公开前及提升 latest 前再次独立下载，历史补齐核对对应旧摘要。失败时保留原批次，人工核对公开拉取权限与网络后重试，流程不会改变可见性。版本目录保存两份校验清单和 `distribution-v1.sig`。签名覆盖版本、引擎引用和 OTA 清单、源码清单、安装包清单的摘要。原子发布 Pages 和标签后，重新校验标签、签名、私有附件和公开源码，再发布安装包。安装包先设为非 latest，匿名核验全部五件后才允许提升并回读 latest。下一 stable 须先检查前版签名映射、五件和 latest。历史版本按原标签恢复，不能倒退 latest。中断后只续传匹配草稿缺少的文件。公开版本只核验，同名异哈希、损坏或已公开但缺件时停止。若重建的 OCI 摘要变化，须恢复原始受信制品或换新版本。

从 [公开 Release](https://github.com/neuron-future/seenzus-gateway-releases/releases) 选择 `engine-sources-vX.Y.Z`，按索引或架构摘要匹配 `engine-debian-packages.tsv`，下载全部附件并运行 `sha256sum -c engine-debian-sources.SHA256SUMS.txt`。分卷按文件名字典序拼接为 tar.gz 后解压。无需开发仓权限。
