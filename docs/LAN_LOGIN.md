# 局域网网页登录 / LAN dashboard sign-in

## 无屏新机免 SSH 认领

首次启动前，在可信安装电脑的交互终端运行 `seenzus-gateway owner-prepare /secure/new-device-01`。参数是受保护父目录下**尚不存在的绝对目录**，Windows 例如 `C:\Provisioning\new-device-01`。命令只在终端显示一次随机确认码，在新目录写入仅含待激活摘要和格式信息的 `local-owner.json`。每台单独生成，确认码由安装方私下交给设备所有者，不进脚本、日志、公共镜像或配置卷。

在可信刷机工位、离线挂载的设备文件系统或 NAS 管理界面，将该文件和下文的 `web-lan.json` 放进这一台设备**全新的空数据根**，按下文预置每台独立的证书与密钥。Linux 系统服务/X2 使用 `/var/lib/seenzus-gateway/`，Compose 使用项目的 `control/`，Unix 目录 0700、文件 0600，归运行账户所有。Windows 使用安装账户独占的目录。不得复制到旧安装、覆盖已有文件或跨设备复用。确认设备首次启动时间可靠、指定接口已就绪。

首次初始化启动 24 小时窗口。所有者直接打开可信 HTTPS 地址，使用该码完成下文第 4 步的设密，**无需在设备上执行命令**。重启不续期。过期或遗失后由安装方在可信物理控制台或容器管理终端重新签发短期码。已设密后不能再次认领。

## 首次访问

默认仅开原有管理入口，通常为 `http://127.0.0.1:9792/`。远端浏览器的回环地址指向浏览器所在电脑。局域网直访需要管理员在网关上启用独立 HTTPS 入口，管理电脑已通过可信渠道安装对应私有 CA。**证书告警时停止，不要提交密码或确认码。** 全新电脑零配置访问和自动受信任域名仍待实现。普通用户无需自行购买域名、改 DNS 或向公共 CA 申请证书。

1. 确认网关安装数据目录与运行账户。个人安装用原系统用户。Linux 系统服务或 X2 用管理员在交互终端设置 `export SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway`。Windows 服务用管理员 PowerShell 设置 `$env:SEENZUS_GATEWAY_HOME = Join-Path $env:ProgramFiles 'seenzus-gateway\data'`。不要指向空目录或其他实例。
2. 只在本机使用可以跳到第 4 步。局域网管理选固定的本机私网接口地址和空闲端口。管理员准备包含该 IP 的 IP SAN、有效期正确的服务器证书链与匹配的 PEM 私钥，限制私钥仅服务账户和管理员可读。把下例按实际情况改写为数据目录根下的 `web-lan.json`，使用绝对路径。可在首次初始化前单独预置此文件，证书放数据目录之外。保持原控制监听为回环。

```json
{
  "listen": "192.168.1.101:9792",
  "certificate": "/etc/seenzus-gateway/lan-fullchain.pem",
  "key": "/etc/seenzus-gateway/lan-key.pem"
}
```

3. 在获准的维护窗口按原安装模式启动或重启。仅允许可信管理网段通过防火墙访问该端口，不做公网映射。运行 `seenzus-gateway status --target local --json`，核对 `data.dashboard.name`、`local_url`、`lan` 为 `ready` 以及 `lan_url`。在浏览器显式输入完整地址，如 `https://192.168.1.101:9792/`。仅接受准确的私有 IPv4 或 IPv6 ULA（带方括号）及私网客户端，不支持通配地址、域名别名、端口重写或 HTTP 引导。
4. 有预置码时直接使用。没有预置码时，在已安装的宿主交互终端运行 `seenzus-gateway owner-code`，现场码 5 分钟有效，立即替代旧码。禁止重定向、录屏或转发。核对目标网页的网关名与地址，在“设置本地管理员”或“升级本地登录”中填入一次性确认码，为固定账号 `owner` 设置独立密码。首尾空白以外至少 12 个字符，总长最多 512 个 UTF-8 字节。设密成功即关闭认领并撤销旧网页会话。只读模式不允许设密。
5. 打开另一个普通标签访问第二台的 `https://192.168.1.102:9792/`，或同一主机另一实例的 `https://192.168.1.101:9793/`，分别登录并核对标题和设备。日常登录只需本地密码。普通会话最长 30 分钟，个人电脑可选“记住当前浏览器”，最长 7 天。退出、超时或相应网关重启后需重新登录。解绑 seenzus 不移除本地账号、设备和集成。断外网后可在局域网登录并读取本地引擎已就绪的设备，依赖云服务的集成可能离线。

### 多实例与容器

每个实例独立初始化，分配不同数据根、安装 ID、回环控制端口、引擎及伴随服务端口。原生进程首次初始化时可用 `SEENZUS_GATEWAY_LISTEN` 指定回环地址和端口。每个 `web-lan.json` 使用各自的外部地址与端口。安装脚本不会自动克隆第二套系统服务。用不同浏览器来源访问各实例，切勿在管理 IP 的其他端口部署不受信任的服务。

Linux 宿主网络的 `deploy/compose.full.yml` 使用各自项目名、`SEENZUS_GATEWAY_DATA_DIR`、`SEENZUS_GATEWAY_CONTROL_PORT` 和 `SEENZUS_GATEWAY_PORT`。将策略放在该项目的 `control/` 下，证书和密钥只读挂载到网关容器内对应路径。用原项目的交互终端运行 `docker compose -f deploy/compose.full.yml exec seenzus-gateway /usr/local/bin/seenzus-gateway owner-code`。桥接容器无法直接绑定宿主 IP 时请保留原管理方式。

## 存量迁移与恢复

- 先核验原安装身份、数据根、设备清单、权限、绑定和受限全量备份。按[保留数据换包](INSTALL.md#保留数据换包)升级，沿用原数据根。已有配置、无本地密码的网关进入升级流程。仅 SSH 可管的旧 Linux 或 X2 由原管理员通过已核验的宿主会话完成一次配置与确认。普通云端成员、云端所有者、机身标签和先打开网页的人均不能单独授权。未具备可信安装端或物理控制台的无屏机仍需宿主管理员到场或通过原管理通道处理。
- 设密仅增加宿主记录 `local-owner.json`，不要求清空、重新初始化或重新配对。验收时比对 `install_id`、原设备读数、集成、权限和绑定，再退出重登。保留私有的完整离线备份，含宿主记录、监听策略及另行保管的证书材料。便携快照不含以上宿主文件，已认领或待确认时仅恢复本安装的快照。
- `disabled` 表示未配置。`invalid_settings` 检查 JSON、权限与原回环监听。`invalid_identity` 检查私网地址、证书时间、IP SAN、链与密钥。`address_unavailable` 检查接口和端口冲突。更换证书或修正策略后按原模式重启。信任告警请由管理员核对 CA、设备时间和访问 IP。多次失败请等待一分钟。
- 确认失败时先尝试新密码，未完成时可重新签发确认码。已设密后无法用确认码重置。忘记密码或宿主记录损坏时，保留现场并用原宿主管理员的 `seenzus-gateway ui` 短时链接在原控制入口管理，核验同一安装的受限备份。回退时先停该实例，另存并移出监听策略，按原方式重启验证本机入口。必要时依安装指南用旧包保数据回退，旧版仅可在可信宿主上使用。不要删除账号文件、换数据根或解绑来修复登录。

## English quick start and recovery

For a new headless unit, run `seenzus-gateway owner-prepare /secure/new-device-01` on a trusted installation computer before first boot. Use a new absolute directory per device. Deliver the displayed one-time code privately. Offline, place the generated `local-owner.json` and the LAN policy in the device’s empty data root, with the certificate and private key at their configured paths. Protect files with mode 0600 and the directory with 0700 or equivalent ACLs. Never clone a seed or overwrite an installation. The code is valid for 24 hours from first initialization. Enter it directly on the trusted HTTPS page in step 3 instead of running a host command. No SSH is needed.

1. Keep the original control socket on loopback. Use the installed account and data root. Linux system services and X2 use `/var/lib/seenzus-gateway`, Windows services use `%ProgramFiles%\seenzus-gateway\data`. Set `SEENZUS_GATEWAY_HOME` accordingly. Before upgrading an existing installation, verify a restricted full backup, keep the same root and follow the [installation guide](INSTALL.md).
2. LAN access is opt-in. Place the JSON example above in `web-lan.json` in the data root. Specify one fixed private interface IP and port, an absolute server chain path and a protected matching key path. The certificate must cover the IP as an IP SAN and the browser must already trust the issuer. Restrict the firewall to management clients. Restart after changes. Run `seenzus-gateway status --target local --json` and verify `data.dashboard`. Open the exact HTTPS URL. Stop on any certificate warning. Automatic trusted domains and zero-configuration access from a fresh browser remain pending.
3. In the trusted installer, host or container terminal run `seenzus-gateway owner-code` after initialization. For SSH-only legacy hosts use the existing administrator channel once. Refresh the dashboard and use the five-minute single-use code to set the `owner` password (at least 12 characters after trimming, at most 512 bytes total). Keep the code private. A replacement invalidates the previous code. Enrollment preserves the installation ID, permissions, integrations, devices and cloud binding. Verify them and sign in again. No cloud account or SSH is needed for subsequent local sign-in.
4. Use separate data roots and ports for each instance. Check the name and address in each tab. Sessions last up to 30 minutes or seven days with “Remember this browser”. Sign out on shared computers. A daemon restart requires a fresh login on that gateway. Local devices remain available without internet once the local engine is ready. Cloud-only integrations can be unavailable.
5. Check the interface and port, certificate, system clock and permissions if the LAN endpoint is unavailable. Wait a minute after repeated failures. For a failed migration try signing in first, then request another code only if enrollment is incomplete. Codes cannot reset an existing password. Keep `local-owner.json` and `web-lan.json` in a protected whole-host backup outside portable snapshots. Use the original host administrator's `seenzus-gateway ui` link for recovery. To roll back, stop this instance, put the LAN policy aside, verify local control and follow the data-preserving package rollback procedure. Never purge data or re-pair as a login fix.
