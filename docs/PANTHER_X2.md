# 黑豹 X2 部署与巡检

本手册适用于已有合格系统的板卡。**应用套件不含可刷写的整盘镜像。** 不要把源码、套件或实验产物写入磁盘，也不要按 MMC 编号猜测目标盘。先只读核对板型、实测容量、引导介质、挂载关系和备份归属。容量模拟不能证明硬件兼容。身份不清、底座不匹配或没有可恢复备份时停止。

配对前请向用户提供同一源码版本的 `docs/X2_GUIDE.md` 和 `docs/X2_PAIRING.md`。管理员使用 `docs/X2_TRIAL.md` 及 `docs/X2_RECORD.md` 核对版本和记录结果。这四份文档不在安装套件中。

适用于 Rockchip RK3566（四核 Cortex-A55）、4 GB LPDDR4、32 GB eMMC 5.1 的 Panther X2。参考系统为 Armbian Debian Bookworm 或 Trixie Minimal，优先千兆有线网络。本套件不写分区或引导器。容器验证只能说明 ARM64 用户态能运行，实机仍须检查温度、闪存、无线和断电恢复。

## 准备板卡

以管理员登录板卡。下文用 root 的专用目录隔离安装输入。若只能用普通账号 SSH，先传到个人收件目录，再用 sudo 将**同批次的全部文件（含裸程序和两份清单）**复制到该目录，进入 root shell 重新校验。不要以 root 执行普通用户可替换的脚本。

```sh
uname -sm
tr '\0' '\n' </proc/device-tree/compatible
free -h
lsblk -o NAME,SIZE,FSTYPE,MOUNTPOINTS
df -h / /tmp /var/lib
python3 --version
docker info --format '{{.Architecture}}'
docker compose version
```

系统必须为 Linux aarch64 或 arm64。预装 Python 3.11+、systemd、Docker Engine 及 Compose v2，使用本地系统 Docker。脚本使用 POSIX sh 和 Python 标准库。确保时钟准确、/tmp 可执行且由 root 持有（允许其他用户写入时必须设置 sticky bit）、数据盘有至少 3 GiB 可用空间，另给 /tmp 留出镜像副本的空间。使用全新的收件目录。若 `seenzus-gateway-engine:2026.12.2` 是其他架构，安装会退出。先检查使用该标签的工作负载，不要直接删除镜像。

## 新装无屏 X2 免 SSH 认领

在可信安装工位为每台单独运行 `seenzus-gateway owner-prepare C:\Provisioning\new-x2-01`，用未使用的绝对目录。按[离线预置说明](LAN_LOGIN.md)将 `local-owner.json` 和 `web-lan.json` 注入该台设备尚未初始化的 `/var/lib/seenzus-gateway/`，由 root 独占，目录 0700、文件 0600。使用预留私网 IP 和单机 IP SAN 证书，证书及私钥另放受保护路径。绝不写入通用镜像。保留离线首次启动校验，完成后在可信局域网正常启动，确认配置的地址已就绪。所有者在首次初始化 24 小时内直接打开配置的 HTTPS 地址，输入私下交付的确认码设密。下节 SSH 是已有系统套件的人工传输选项，离线安装认领不需要它。

Use the [per-device offline setup](LAN_LOGIN.md) before the first boot of a headless X2. The owner can then enroll over trusted HTTPS without SSH.

## 在 Windows 制包和传输

标准套件与专用试用套件须分别核对来源、清单和许可范围，禁止混用。以下文件名对应源码中的版本示例，请按本次构建器输出逐项核对。先在目标机经授权创建全新且仅管理员可写的收件目录（示例为 `/root/panther-030`，目录权限为 0700。如已存在，请改用新路径并同步调整收发两端的示例）。

在仓库根目录，用已缓存模块的 Go 工具链、Python 3.11+ 和本地 ARM64 镜像运行下列 PowerShell 命令。使用预先配置并核实的 SSH 别名。仅从可信构建机传输。保留终端中的四个 SHA-256，在板卡独立比对，清单本身不能证明发布者身份。

```powershell
python -B scripts/build_panther_x2.py
if ($LASTEXITCODE -ne 0) { throw 'Build failed' }
$board = Read-Host '输入已独立核实的板卡 SSH 别名'
$d = 'output/m4/panther-x2'
& "$env:WINDIR\System32\OpenSSH\scp.exe" -o BatchMode=yes "$d/SHA256SUMS.txt" "$d/engine-debian-packages.tsv" "$d/seenzus-gateway-linux-arm64" "$d/seenzus-gateway-panther-x2-0.4.0-linux-arm64.tar.gz" "$d/seenzus-gateway-engine-2026.12.2-arm64.tar.gz" "${board}:/root/panther-030/"
if ($LASTEXITCODE -ne 0) { throw 'Transfer failed' }
```

构建器锁定不可变镜像 ID，核对配置摘要。若 Docker 返回 OCI 索引，逐级核对索引、ARM64 清单与配置摘要。离线包采用单镜像 Docker 归档，内部暂存标签由镜像配置摘要决定。安装时校验归档及镜像架构、层列表，导入后才设置正式标签。安装器收到 SIGTERM 或 SIGHUP 后会退出并清理临时副本。断电或强制终止后，先核实进程已退出，再检查 /tmp 下的 seenzus-gateway-panther.* 残留。中断留下同名暂存标签时先确认归属再清理。不要直接把其他来源的多镜像归档交给安装器。

## 在板卡安装

**先独立核定清单自身的来源、摘要和适用签发记录。** 外层清单必须恰好覆盖包清单 TSV、裸程序、套件和引擎归档四个不同文件。缺项、重复、路径异常或错批时停止，交付人另建目录重传全批。不得自行改清单。

先在板卡 root shell 中校验外层清单并解压。将清单和可信构建记录逐行比对后再执行。内层清单保留在 kit 下，与外层分开。以下先只做预演。

```sh
set -e
cd /root/panther-030
sha256sum -c SHA256SUMS.txt
mkdir -m 700 kit
tar -xzf seenzus-gateway-panther-x2-0.4.0-linux-arm64.tar.gz -C kit
mv seenzus-gateway-engine-2026.12.2-arm64.tar.gz kit/
cd kit
sh deploy/panther-x2/install-panther-x2.sh --dry-run
```

预演通过、备份可恢复且安装已获准后，才在同一 kit 目录执行 `sh deploy/panther-x2/install-panther-x2.sh --yes`。由管理员将同次导入的配置摘要、暂存与正式镜像 ID、运行中容器的镜像 ID 和目标架构逐一对照。身份不一致即停，不能用容器 ID 或压缩包摘要代替。

若只需联网安装，用 `python -B scripts/build_panther_x2.py --skip-engine-export`，从输出的 light 子目录传输轻量包、裸程序与 SHA256SUMS.txt 校验清单。校验并解压轻量包后进入 kit，设置由可信发布渠道获得的完整 GHCR 摘要引用，再运行下面一条命令。仅接受形如 `ghcr.io/组织名/seenzus-gateway-engine@sha256:64位小写十六进制` 的引用，拒绝浮动标签。

```sh
sh deploy/panther-x2/install-panther-x2.sh --engine-image "${ENGINE_REF:?需要固定摘要}" --yes
```

使用自定义文件可配对指定 `--binary-path` 与 `--sha256`、`--engine-tar` 与 `--engine-sha256`。预览改用 `--dry-run`，不要求 root，只使用短期校验副本，不导入镜像或修改系统配置。以 root 预览或正式安装必须使用 root 拥有且其他用户不可写的输入和上级目录，禁止链接。最后由已校验副本执行 `seenzus-gateway install --scope system --yes`。等待仪表盘和托管引擎均就绪，失败时先看 `journalctl -u seenzus-gateway.service -b -n 100`，避免反复重装。

## 可选机身标签与 BLE 配网

没有逐机标签时不得使用机身码认领。BLE 只负责近场配网。只在授权的黑豹 X2 系统安装上使用。先确认板卡有支持 BLE peripheral 和广播的 hci0、已装好固件、蓝牙开关开启，NetworkManager 已接管目标无线网卡。以太网建议先完成离线镜像安装。若现有网络由其他程序维护，请先安排切换，避免断开管理连接。用受信任的 Debian 软件源预装依赖，离线环境须提前备好同版本依赖包。

```sh
apt-get install bluez network-manager wpasupplicant dbus
systemctl enable --now bluetooth.service NetworkManager.service
bluetoothctl show
nmcli device status
```

工厂通过受保护的离线流程为每台设备分配独立随机 32 字节密钥。将机身标签印成 `<scheme>://setup#sn=<序列号>&pair_key=<64位小写十六进制>`，保存同一份材料到板卡 `/etc/seenzus-gateway-panther.json`。使用 root 所有的 0600 单链接普通文件，最大 512 字节。JSON 字符串字段为 `sn`（1 至 40 位英文字母、数字、下划线或短横线）、`pair_key`（同标签）和 `environment`（cn 或 global，与 App 一致）。禁止使用公共默认密钥、命令行传密钥或将标签放入安装包、日志及工单。标签泄露时须更换文件和印刷标签后，在维护窗口重启服务。

仅 Linux ARM64、root、数据目录 `/var/lib/seenzus-gateway` 的守护进程会读取该文件。放置有效标签即启用配网。为上述安装器命令加 `--ble` 可先检查标签权限、格式和系统服务，正式安装还会添加手动配对服务 `/etc/systemd/system/seenzus-gateway-panther-open.service`。该选项的预览也需要 root。系统服务通过本地 D-Bus 访问 BlueZ 和 NetworkManager，无需对普通用户、容器、网页或远程调用者开放总线权限。

- 未绑定启动时，若 NetworkManager 已有站点或互联网连接，先以标签派生的 claimHash 申请 Device Flow。App 扫标签即可尝试认领。其余情况尝试广播 seenzus-gateway 服务，最长 10 分钟。绑定、取消当前邀请、另一邀请接管或超时后停播。广播窗口结束后，已签发的云邀请仍按自身到期时间处理。
- App 扫标签并验证网关身份，选择蓝牙设备后输入 WPA/WPA2 个人网络信息。在支持该流程的 App 中手填 SSID。网关使用第一张受 NetworkManager 管理的无线网卡，先用唯一 UUID 建立禁用自动连接的内存占位配置，不带家庭 SSID 或口令。取得配置路径后，才在内存中填入网络信息并单独请求激活。连接成功后由系统同时启用自动连接并保存为 seenzus-gateway Wi-Fi。取消或失败时按此次 UUID 尝试清理。若系统总线不可用，未保存的配置可能留在 NetworkManager 内存中。清理期后才完成的占位请求不携带家庭网络信息，也无法自行激活网卡。云端暂不可用时已连接的 Wi-Fi 仍会保留。App 收到会话号后认领，选择 World 和 Site，再确认绑定。
- 超时后由管理员执行 `systemctl start seenzus-gateway-panther-open.service`，通过 root 0600 的 `/run/seenzus-gateway-panther-open` 请求一次限时窗口。引擎启动期间发出的有效请求优先于有线认领。重启或当前窗口结束后收到的待处理请求只使用自标记写入起 10 分钟内的剩余时长。已有有效邀请时先在本机管理界面取消。已绑定时须先在管理界面解绑，确认旧连接器撤权和清理完成，再执行该命令。若板卡提供经验证的实体按键，可让板级按键服务在长按后仅调用这条命令。没有默认 GPIO 映射，按键不能直接清除绑定。
- 恢复出厂或转移设备时须单独处理保存在 NetworkManager 的网络资料。卸载前由管理员核对并移除自有配对服务、运行标记和标签文件，重新加载 systemd。常规卸载不处理这些材料。

### 协议与实机验收

服务 UUID 为 `369c0d90-f1b5-46cc-8cf9-09515fa9a230`。以下特征复用相同后缀，首段依次为 369c0d91 至 369c0d94。各用途的密钥由 UTF-8 字符串 `<scheme>-v1:<用途>:<sn>:<pair_key>` 的 SHA-256 派生。

| 特征 | 操作 |
| --- | --- |
| 91 | 写 16 字节客户端随机数，读 16 字节设备随机数及 proof 密钥对两者顺序拼接的 HMAC-SHA256。 |
| 92 | 分包写入序号、末包标识和最多 18 字节负载。负载包含 12 字节 IV 与 wifi 密钥加密的 AES-GCM JSON 和认证标签，设备随机数为附加认证数据。 |
| 93 | 仅读回当前提交设备的 connecting、failed 或会话号。App 使用 claim 密钥的小写十六进制摘要值作为 claimHash。 |
| 94 | 可选扫描扩展。写 scan-request 密钥对设备随机数的 HMAC-SHA256 前 16 字节，再读取 scanning、failed 或 scan 密钥加密的 SSID JSON 数组，IV、认证方式同 92。每次挑战最多扫描一次。 |

在专用验收设备和测试网络上分别检查离线冷启动、已联网扫码、Android 最小 MTU 分包与长读、错误标签、错误密码、重放、蓝牙断开、扫码认领、跨设备抢绑拒绝、10 分钟超时、断电恢复、绑定后停止广播、解绑和手动重开。确认 App 能完成 World 和 Site 选择，检查进程参数及受限日志中无口令、标签或会话密钥。验收记录只保留板卡和软件版本、耗时与通过情况。

## 7×24 运行与现场验收

```sh
sh deploy/panther-x2/verify-panther-x2.sh --soak 300
systemctl show seenzus-gateway.service -p DropInPaths -p NRestarts
SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway /usr/local/bin/seenzus-gateway doctor --target local --json
SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway /usr/local/bin/seenzus-gateway connector status --target local --json
```

- 巡检失败返回非零。WARN 需结合现场判断。巡检要求 `/api/v1/health` 返回 HTTP 200、`ready=true`，版本与本机程序一致，并输出 `update status` 的实际模式与当前版本。检查仪表盘响应与 CSP、控制面及引擎、进程 RSS、Go 运行时内存、容器重启次数。进程或容器重启、内存增长超过起始值与 64 MiB 中的较大者都会失败。五分钟采样只是初验。建议在机箱闭合和正常负载下复测 24 小时并查看温度和剩余空间。容器无 systemd 时才用 `--no-systemd`，外部引擎模式需从 Docker 主机补查重启次数与架构，无需挂 Docker 套接字。
- 默认 `--journal-mode volatile` 将系统日志放内存，限 64 MiB，断电后丢失。需要追溯时用 `persistent`，盘上 64 MiB、运行时 32 MiB、同步间隔 10 分钟。`skip` 跳过日志设置，`--skip-host-tuning` 同时跳过 Docker 设置。两项设置影响整台主机，已有策略请优先保留。巡检通过 systemd-analyze 核对合并后的日志配置，并分别检查运行中容器的镜像 ID、架构和引擎标签。
- 只有缺少 /etc/docker/daemon.json 才建立 json-file 轮转，每份 10m、保留 3 份，启用 live-restore。已有文件不改，需管理员自行合并。仅当 docker.service 已加载且 NeedDaemonReload=no，启动参数可核实且无冲突时才写入。若有待加载的配置，先核对单元与 drop-in，再在维护窗口处理。新建后若配置验证或 Docker 重载失败，安装器会撤回本次创建的文件并退出。重载不一定应用全部设置；如有警告，在维护窗口重启对应服务并核实。巡检单独检查现役引擎的 json-file 轮转值。max-size 或 max-file 缺失、无效，或两者乘积超过 100 MiB 时会告警。旧容器可能要重建才能采用新日志选项。
- 原生 seenzus-gateway.service 在 network-online.target 与 docker.service 之后启动，失败后间隔 5 秒重启，StartLimitIntervalSec=0、NoNewPrivileges=yes、UMask=0077。禁止添加 seenzus-gateway.service.d 覆盖，安装器会核验单元来源和空 DropInPaths。巡检 ZRAM、供电与散热，定期把备份复制到其他介质。
- AP6212A 使用 BCM43430A1，支持 2.4 GHz Wi-Fi 和蓝牙 4.0。检查 `ls /lib/firmware/brcm/brcmfmac43430*`、`dmesg | grep -Ei 'brcm|firmware|bluetooth'`、`rfkill list`、`ip link` 和 `bluetoothctl list`。缺固件时核对板型与无线校准文件，保留有线回退。用 `systemctl is-active avahi-daemon` 和 `avahi-browse -at` 检查 mDNS，确认局域网允许组播。

## 访问与维护

在可信安装控制台按[局域网网页登录](LAN_LOGIN.md)配置私网 HTTPS，并指定原数据目录。在交互终端运行 `SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway /usr/local/bin/seenzus-gateway owner-code`。仅有 SSH 的旧机由原宿主管理员完成这一次确认。刷新 HTTPS 页面设密后，直接使用本地账号登录。BLE 配网和机身标签不授予网页管理员权限。未启用 HTTPS 或需恢复原管理入口时，再用下方转发方式。

For local sign-in use the [LAN setup and recovery guide](LAN_LOGIN.md#english-quick-start-and-recovery). Existing SSH-only units need a single host approval. Keep the original installation and pairing.

在获准管理电脑上用已核验的 SSH 别名做本机转发（Windows 使用系统 OpenSSH，将下例占位符换成该别名）`ssh -o BatchMode=yes -N -L 127.0.0.1:9792:127.0.0.1:9792 <板卡别名>`，在浏览器打开 http://127.0.0.1:9792/ 。两端端口应一致。若本机已有网关占用 9792，请换用空闲的管理电脑，不要停止现有网关。可在板卡执行 `SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway /usr/local/bin/seenzus-gateway ui` 取得短时访问链接，切勿转发凭据或将控制端口映射至公网。在仪表盘选择 seenzus 配对环境并生成链接。用手机扫码或打开链接授权，网关会主动查询配对结果。请在连接器状态中核对授权与在线状态。不要将调试日志中的访问链接发给他人。

## 手动换包和失败回退

1. 网关、App 和服务端负责人确认环境、停机影响及批准窗口。若涉及配对服务切换或回退，先暂停配对写入，排空旧服务，禁止新旧写入方混跑。核实迁移与回退兼容性，恢复写入前由双端确认唯一来源和旧会话隔离。
2. 准备原包、原镜像、收据、配置、受保护的完整数据与绑定备份。先验可恢复性、依赖可达性、新包预演及原安装适用的保数据回退流程。暂停写入后另留一致副本。禁止清数据、套用个人版卸载命令或把含密备份放进交付包。
3. 在隔离板上按获批流程演练手动换包和退回。每次复核程序与镜像身份、自启、健康、原绑定与状态回读。安装异常时保留现场并停止写入。经批准才恢复兼容的旧包、镜像、收据和配置。若已有新写入或撤权，先核对差异，禁止覆盖用户数据、恢复已撤授权或自动回滚数据库。
4. 分别记录 ARM64 断网首启、联网后首次同步、断网恢复、正常重启、受控断电后冷启。断网首启只验本地引擎和离线依赖，联网后再验云端。冷启由现场人员在获批的专用板上做，记录供电、温度、存储、就绪耗时、重启计数和目录状态。缺证就保持停用。

## 签名更新与回滚

先核对发行来源、签名与本机信任配置。手动换包须单独演练恢复，不要依赖 OTA 自动回滚。

原生 systemd 安装支持云端签名 OTA。管理员可在侧栏底部查看当前版本，点击版本号检查更新。也可在板卡上运行 `SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway /usr/local/bin/seenzus-gateway update status --target local --json`。原生模式显示 `native`，隔离的外部引擎模式显示 `notify_only`。

源码默认不内置信任公钥，未配置时守护进程可用，拒绝检查、下载和安装更新。CI 正式发版时通过 `OTA_PUBLIC_KEY_HEX` 和 `-ldflags` 注入新仓签发公钥。自行构建套件时可通过环境变量 `OTA_PUBLIC_KEY_HEX` 提供经独立核实的 64 位小写十六进制公钥。使用未配置公钥的套件需手动安装固定了正式公钥的版本，详见源码仓库 `docs/ARCHITECTURE.md` 的「签名更新」。网关通过 HTTPS 获取清单并验证 Ed25519 签名，校验候选后才显示可安装。备份并安排维护窗口后再确认更新。若新进程崩溃或未按时就绪，系统会自动回滚网关程序和安装收据。引擎镜像与用户数据需独立管理。

## 卸载与量产

卸载前备份。在 kit 内执行 `sh deploy/panther-x2/install-panther-x2.sh --uninstall --yes` 只清理本套件管理且内容未变的日志配置，再执行 `/usr/local/bin/seenzus-gateway uninstall --scope system --yes`。保留数据和共享 Docker 配置。量产 RK3566/RK3568 ODM 设备可规划独立数据分区、双系统 A/B 分区、签名校验、启动计数和健康失败自动回退。这些功能尚未在本套件中实现。

## 旧候选启动报 unsafe_system_data

升级前在维护窗口停止引擎和网关，保留离线备份，同时更新网关和本地引擎镜像。网关启动时仅对系统数据目录下引擎 2026.12.2、Python 3.14 对应依赖目录中的 uv `.lock` 尝试迁移。仅限 root:root、单链接、空的普通文件，原权限必须为 0666，且父目录受保护、未跨挂载点、能取得独占锁。迁移后应为 0600。

若仍被拒绝，保持停机，离线核对目录各层的所有者、权限、链接、挂载点以及锁的占用情况。不要递归修改权限或批量删除锁。无法确认来源时，在新建的私有系统数据目录中重新安装，仅从可信备份恢复已核验的数据。

Linux 在线恢复旧快照时，网关在隔离目录核对归档属主、父目录和锁，认证完成后才迁移并切换数据。跨身份恢复会把该版本的依赖缓存交给目标引擎用户。系统恢复拒绝非 root 来源的 0666 锁，遇到这种情况，先在原个人安装离线迁移并重新备份。

Linux 个人安装升级同版本镜像时，若确认存在旧 0666 锁，请先停止网关和引擎、备份数据，以原非 root 用户运行以下命令。将 `ENGINE_DIR` 设为原数据目录下 `engine` 的真实绝对路径，`IMAGE_ID` 设为已校验的新本地引擎镜像 ID。请勿使用 sudo。

```sh
docker run --rm --pull=never --network=none --read-only --cap-drop=ALL \
  --user "$(id -u):$(id -g)" \
  --mount "type=bind,src=${ENGINE_DIR:?},dst=/config,bind-recursive=disabled" \
  "${IMAGE_ID:?}" --migrate-personal-uv-lock
```

此命令只迁移原用户和组拥有的 2026.12.2 空锁，不会启动引擎。确认锁已为 0600 后再正常启动。已为 0600 或尚无锁时跳过该命令。

The pairing `<scheme>` is the fixed v2 ASCII identifier (hex 6d 6f 74 65) defined by `v2Namespace` in `internal/connector/seenzus/gateway.go`.

套件随附 `LICENSE`、`NOTICE`、`THIRD_PARTY_NOTICES.txt`。离线导出引擎时会按同一镜像 ID 提取 `engine-debian-packages.tsv`，列出二进制包和源码包的精确版本。运行 `seenzus-gateway notices` 可读取完整声明与源码书面要约。

完整离线套件通过同一个不可变镜像 ID 导出引擎归档与 `engine-debian-packages.tsv`，二者均受套件校验清单保护。联网轻量包使用 `--skip-engine-export`，不读取构建机镜像，也不附带该清单。联网安装时请用实际拉取的 GHCR 摘要匹配 [公开发行页](https://github.com/neuron-future/seenzus-gateway-releases/releases) 上的 `engine-debian-packages.tsv`，并下载同一版本的对应源码和校验清单。
