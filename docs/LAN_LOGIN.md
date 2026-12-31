# 局域网网页登录 / LAN dashboard sign-in

## 在绑定前让 App 发现网关

1. 打开受信宿主机上的本地管理页，或使用下文配置的独立 HTTPS 入口。已有本地管理员时请用已设置的账号登录，未记录用户名的旧版账号沿用 `owner`。首次设置码尚在生效时先完成设密。网关可一直独立使用，原有集成和设备在绑定、解绑后保留。
2. 在「连接 seenzus」选择国内或境外环境，点击「开启局域网发现」。仅打开页面不会发出广播。未绑定网关会为这一次邀请生成随机标识，最多展示 5 分钟。多台同名网关请逐一核对标识。附近设备只能据此定位，不能据此管理网关。
3. 在支持该协议的 App 中允许局域网访问，选择「添加网关」。核对标识、目标网关和空间后确认。可扫管理页二维码，或在同一部手机上点「在 seenzus App 中打开」。扫码失败可在 App 中粘贴配对码。邀请含有一次性授权，请勿转发、录屏或写入日志。黑豹 X2 的原机身码入口保持可用。
4. 「取消配对」会立即撤销邀请。过期或泄露后请重新生成，新邀请会取代旧邀请。已绑定的网关无法再次认领。列表可能短暂缓存旧记录，也可能因网络不通漏掉网关，请在受信管理页查看实际状态。

Windows、macOS、Linux、黑豹 X2、原生 NAS 和小主机需要与手机可互通的私网 IPv4。直连局域网管理页时默认使用本次连接的网关 IPv4。在宿主本机开启时，若有多个候选地址，请选择与手机同一局域网的地址。显式配置的 `SEENZUS_GATEWAY_PAIR_LAN_IP` 优先。自动发现使用同一链路的 UDP 5353 组播和临时 HTTPS 端口。请检查手机权限、访客网络隔离、防火墙和 VLAN。组播受阻或中断时，链接和配对码仍可通过邀请内的 IP 直达该端口。若 TCP 也不可达，请改用原云端配对入口，勿将管理页或认领端口暴露到公网。

Docker 或 NAS 容器需实际共享宿主网络，且管理员已设置 `SEENZUS_GATEWAY_HOST_NETWORK=1`。默认桥接网络、WSL 或仅转发管理端口不能提供该临时端口的直连保障，请使用云端配对。App 端需实现相应的链接、发现和确认流程，详见[认领协议](CONTROL_API.md#pre-binding-app-discovery)。

## 无屏新机免 SSH 认领

首次启动前，在可信安装电脑的交互终端运行 `seenzus-gateway owner-prepare /secure/new-device-01`。参数是受保护父目录下**尚不存在的绝对目录**，Windows 例如 `C:\Provisioning\new-device-01`。命令只在终端显示一次随机确认码，在新目录写入仅含待激活摘要和格式信息的 `local-owner.json`。每台单独生成，确认码由安装方私下交给设备所有者，不进脚本、日志、公共镜像或配置卷。

在可信刷机工位、离线挂载的设备文件系统或 NAS 管理界面，将该文件和下文的 `web-lan.json` 放进这一台设备**全新的空数据根**，选择自动签发或为每台设备单独预置证书与密钥。Linux 系统服务/X2 使用 `/var/lib/seenzus-gateway/`，Compose 使用项目的 `control/`，Unix 目录 0700、文件 0600，归运行账户所有。Windows 使用安装账户独占的目录。不得复制到旧安装、覆盖已有文件或跨设备复用。确认设备首次启动时间可靠、指定接口已就绪。

Linux 系统服务和 X2 首次离线预置时，根目录和文件由 root 持有。只放本版本生成的原始 `local-owner.json` 和可选的 `web-lan.json`。请按字节复制，勿编辑、重排或转换换行符。旧版测试文件需在可信安装端重新生成并更换确认码。校验和用于发现文件损坏，来源由安装方和离线介质保管流程保障。外部证书和私钥使用数据根外不同的绝对路径。不要放链接、旧配置或其他文件。仅需添加监听策略时，先完成空目录安装再添加策略。

首次初始化启动 24 小时窗口。所有者直接打开可信 HTTPS 地址，使用该码完成下文第 4 步的设密，**无需在设备上执行命令**。重启不续期。过期或遗失后由安装方在可信物理控制台或容器管理终端重新签发短期码。已设密后不能再次认领。

## 首次访问

默认仅开原有管理入口，通常为 `http://127.0.0.1:9792/`。远端浏览器的回环地址指向浏览器所在电脑。局域网直访需要管理员在网关上启用独立 HTTPS 入口，管理电脑已通过可信渠道安装对应私有 CA。**证书告警时停止，不要提交密码或确认码。** 网关可自动签发证书，首次信任仍需在客户端确认。普通用户无需自行购买域名、改 DNS 或向公共 CA 申请证书。

1. 确认网关安装数据目录与运行账户。个人安装用原系统用户。Linux 系统服务或 X2 用管理员在交互终端设置 `export SEENZUS_GATEWAY_HOME=/var/lib/seenzus-gateway`。Windows 服务用管理员 PowerShell 设置 `$env:SEENZUS_GATEWAY_HOME = Join-Path $env:ProgramFiles 'seenzus-gateway\data'`。不要指向空目录或其他实例。
2. 只在本机使用可以跳到第 4 步。保持原控制监听为回环。局域网管理选本机私网接口地址和空闲端口，将下列两种策略中的一种写入数据根的 `web-lan.json`。为防止其他账户修改策略，Unix 使用运行账户持有的 0600 文件，Windows 使用受限 ACL。

**自动签发**只需指定一个私网 IPv4 和端口。未放置策略文件时保持关闭。

```json
{"listen":"192.168.1.101:9792"}
```

**自备证书**支持私网 IPv4 或 IPv6 ULA。提供包含监听 IP 的 IP SAN、有效期正确的服务器证书链与匹配的 PEM 私钥，使用数据根外的不同绝对路径。限制私钥仅服务账户和管理员可读。两个字段必须同时提供。路径缺失、留空或加载失败时，网关会关闭该入口，不会覆盖证书或改用自动签发。 旧配置的自备证书字段可以使用不同大小写，运行时也兼容证书和密钥合并在同一受限 PEM 中的配置。Linux 首次离线预置仍须分开路径。重复字段（包括只差大小写的别名）会被拒绝。自动签发只接受单独的小写 `listen`。

```json
{
  "listen": "192.168.1.101:9792",
  "certificate": "/etc/seenzus-gateway/lan-fullchain.pem",
  "key": "/etc/seenzus-gateway/lan-key.pem"
}
```

3. 在获准的维护窗口按原安装模式启动或重启。仅允许可信管理网段通过防火墙访问该端口，不做公网映射。运行 `seenzus-gateway status --target local --json`，核对 `data.dashboard.name`、`local_url`、`lan` 为 `ready` 以及 `lan_url`。自动签发时先按下节在管理设备上信任根证书。然后在浏览器显式输入完整地址，如 `https://192.168.1.101:9792/`。仅接受准确的私有 IPv4 或 IPv6 ULA（带方括号）及私网客户端，不支持通配地址、域名别名、端口重写或 HTTP 引导。
4. 离线预置只提供确认码，不预设用户名。请在首次初始化后 24 小时内直接使用预置码。没有预置码时，在已安装的宿主交互终端运行 `seenzus-gateway owner-code`，现场码 5 分钟有效，立即替代旧码。禁止重定向、录屏或转发。核对目标网页的网关名与地址，在“设置本地管理员”或“升级本地登录”中填入完整 26 位一次性确认码，自定本地管理员账号和独立密码。账号区分大小写，限 1–32 个字符，英文字母开头，后续可用英文字母、数字和 `.`、`_`、`-`。已认领的设备沿用原账号，旧记录缺少用户名时按 `owner` 登录。密码去掉首尾空白后至少 12 个字符，总长最多 512 个 UTF-8 字节。设密成功即关闭认领并撤销旧网页会话。只读模式不允许设密。
5. 打开另一个普通标签访问第二台的 `https://192.168.1.102:9792/`，或同一主机另一实例的 `https://192.168.1.101:9793/`，分别登录并核对标题和设备。日常登录只需本地密码。普通会话最长 30 分钟，个人电脑可选“记住当前浏览器”，最长 7 天。退出、超时或相应网关重启后需重新登录。解绑 seenzus 不移除本地账号、设备和集成。断外网后可在局域网登录并读取本地引擎已就绪的设备，依赖云服务的集成可能离线。

### 一次安装根证书

1. 在可信网关终端运行 `seenzus-gateway status --target local --json`。自动签发成功后，`data.dashboard` 中的 `lan_ca_sha256` 是根证书的 SHA-256，`lan_leaf_sha256` 是当前站点证书的 SHA-256。不同网关、不同数据根各有自己的 CA。
2. 在网关本机打开 `lan_trust_url`（通常为 `http://127.0.0.1:9792/lan-trust`），点击一次下载公开根证书。无屏安装可在网关终端用 `curl --fail --noproxy '*' -o seenzus-gateway-ca.crt http://127.0.0.1:9792/lan-trust/ca.crt`，按实际 `lan_ca_url` 替换地址，Windows 使用 `curl.exe`。仅直连回环开放，只接受 GET。已配置公共或回调代理地址时，这两个链接禁用，请使用下方的宿主导出命令。不要将回环控制端口映射到局域网。
3. 通过可信介质将这一份 DER 格式的 `.crt` 交给管理设备。安装前用 Windows 的 `Get-FileHash .\seenzus-gateway-ca.crt -Algorithm SHA256`、macOS 的 `shasum -a 256 seenzus-gateway-ca.crt` 或 Linux 的 `sha256sum seenzus-gateway-ca.crt` 核对全部 64 位十六进制值与**网关终端**显示的根指纹。手机无法查看指纹时先在可信电脑核对，再直接传输。来源不明、指纹不符或只有告警页面提供的指纹时停止。
4. 仅在可信管理设备安装。浏览器无法代替用户批准系统信任。安装后重新打开准确的 `lan_url`，确认浏览器无告警后再输入确认码或密码。

| 平台 | 核对指纹后的操作 |
| --- | --- |
| [macOS](https://support.apple.com/guide/keychain-access/change-the-trust-settings-of-a-certificate-kyca11871/mac) | 双击导入登录钥匙串，在“钥匙串访问”中双击该 CA，展开“信任”，将 SSL 设为“始终信任”，关闭并确认。 |
| [Windows](https://learn.microsoft.com/en-us/powershell/module/pki/import-certificate) | 双击文件，选择“安装证书” → “当前用户” → “将所有的证书都放入下列存储” → “受信任的根证书颁发机构”，完成并确认。 |
| [iOS / iPadOS](https://support.apple.com/en-us/102390) | 打开证书并在“设置”中安装已下载的描述文件，再到“通用” → “关于本机” → “证书信任设置”，只为已核对的根启用完全信任。 |
| [Android](https://support.google.com/pixelphone/answer/2844832) | 在设置中搜索“安装证书”，进入“加密与凭据” → “安装证书” → “CA 证书”，确认锁屏验证并选取文件。厂商菜单有差异，部分应用不接受用户安装的根。 |

### 代理部署或无浏览器的宿主

在网关宿主上用原运行账户或有权访问该安装的管理员运行 `seenzus-gateway lan-ca --read-only --json`。该命令仅读取当前数据根的自动签发身份，无需连接代理，不接受 `--target`，不会初始化、补签或更换密钥。返回的 `data.ca_der_base64` 仅包含公开根证书，`data.ca_sha256` 是其 DER 指纹。请先确认该指纹与运行中实例的 `data.dashboard.lan_ca_sha256` 一致。若两者不符或当前状态不提供指纹，请停止安装，核对数据根、配置和运行状态。

在可信终端的空目录中，可用 Python 3 将返回值保存为新文件。然后按上节第 3 步再次核对文件摘要。

```sh
seenzus-gateway lan-ca --read-only --json | python3 -c 'import base64,json,sys; der=base64.b64decode(json.load(sys.stdin)["data"]["ca_der_base64"], validate=True); open("seenzus-gateway-ca.crt","xb").write(der)'
```

Windows PowerShell 可用以下命令，文件已存在时会停止。

```powershell
$ca = seenzus-gateway lan-ca --read-only --json | ConvertFrom-Json
if ($LASTEXITCODE -ne 0 -or !$ca.data.ca_der_base64) { throw 'LAN CA unavailable' }
$der = [Convert]::FromBase64String($ca.data.ca_der_base64)
$file = [IO.File]::Open((Join-Path $PWD 'seenzus-gateway-ca.crt'), [IO.FileMode]::CreateNew)
try { $file.Write($der, 0, $der.Length) } finally { $file.Dispose() }
```

**信任范围与轮换**。系统根信任可能影响这台客户端访问的其他 HTTPS 站点。若设备不再使用或怀疑密钥泄露，应在每台客户端移除对应根，暂停 LAN 入口并由管理员恢复或更换身份。不要跳过验证，也不要导入站点证书作为根。根证书不能授予 Owner 权限。

- 每个数据根使用独立的 ECDSA P-256 根（10 年）及站点密钥。站点证书最长 90 天，包含指定 IPv4、`localhost`、`127.0.0.1` 和 `::1`。这些名称不增加监听地址，LAN 仍只接受配置的 IP 来源地址和端口。到期前 30 天内启动或下一次 TLS 握手时自动换发。IP 改变时更新 `listen` 并按原方式重启，同一根会签发新站点证书。不会猜测网卡或自动放宽防火墙。
- `lan-tls/identity.json` 含两把私钥，仅限本机运行账户及受权管理员，Unix 目录 0700、文件 0600，Windows 使用受限 ACL。仅将整个目录纳入同一实例的受保护离线备份，不进入便携快照。切勿将目录、JSON 或私钥交给浏览器、其他设备或支持人员。只读模式仅复用匹配且有效的身份。根到期或记录损坏时先核对时间、权限及备份，禁止直接清空数据根。计划更换根时在维护窗口停止实例，受限封存旧目录，再启用自动签发，重新核对并更新所有客户端信任。 首次签发会先在受保护的临时目录写好完整记录，再整体发布。中断后可重试。已发布的目录缺失记录时不会重建根。该目录单独校验，异常时仍可使用回环管理或独立的自备证书入口。安装、卸载、恢复操作仍须先解决权限或链接异常。

### 多实例与容器

每个实例独立初始化，分配不同数据根、安装 ID、回环控制端口、引擎及伴随服务端口。原生进程首次初始化时可用 `SEENZUS_GATEWAY_LISTEN` 指定回环地址和端口。每个 `web-lan.json` 使用各自的外部地址与端口。安装脚本不会自动克隆第二套系统服务。用不同浏览器来源访问各实例，切勿在管理 IP 的其他端口部署不受信任的服务。

Linux 宿主网络的 `deploy/compose.full.yml` 使用各自项目名、`SEENZUS_GATEWAY_DATA_DIR`、`SEENZUS_GATEWAY_CONTROL_PORT` 和 `SEENZUS_GATEWAY_PORT`。将策略放在该项目的 `control/` 下，自备证书和密钥只读挂载到网关容器内对应路径。用原项目的交互终端运行 `docker compose -f deploy/compose.full.yml exec seenzus-gateway /usr/local/bin/seenzus-gateway owner-code`。桥接容器无法直接绑定宿主 IP 时请保留原管理方式。

## 存量迁移与恢复

- 先核验原安装身份、数据根、设备清单、权限、绑定和受限全量备份。按[保留数据换包](INSTALL.md#保留数据换包)升级，沿用原数据根。已有配置、无本地密码的网关进入升级流程。仅 SSH 可管的旧 Linux 或 X2 由原管理员通过已核验的宿主会话完成一次配置与确认。普通云端成员、云端所有者、机身标签和先打开网页的人均不能单独授权。未具备可信安装端或物理控制台的无屏机仍需宿主管理员到场或通过原管理通道处理。
- 设密仅增加宿主记录 `local-owner.json`，不要求清空、重新初始化或重新配对。验收时比对 `install_id`、原设备读数、集成、权限和绑定，再退出重登。保留私有的完整离线备份，含宿主记录、监听策略及另行保管的证书材料。便携快照不含以上宿主文件，已认领或待确认时仅恢复本安装的快照。
- `disabled` 表示未配置。`invalid_settings` 检查 JSON、权限与原回环监听。`invalid_identity` 检查私网地址、证书时间、IP SAN、链与密钥。`address_unavailable` 检查接口和端口冲突。更换证书或修正策略后按原模式重启。信任告警请由管理员核对 CA、设备时间和访问 IP。多次失败请等待一分钟。
- 当 `lan=ready` 且出现 `lan_renewal` 时，当前证书仍有效。`read_only` 表示已进入续签窗口，需要在到期前按可写模式启动。`failed` 表示最近一次握手续签失败，请检查目录权限、磁盘和身份记录。Windows 替换记录时若遇到共享冲突或访问被拒，网关会短暂重试，仍失败时可在一秒后的握手中再次续签。其他失败仍在一小时后随握手重试。自动身份过期后显示 `invalid_identity`，不再公布 LAN 地址、指纹或下载链接。
- 确认失败时先尝试新密码，未完成时可重新签发确认码。已设密后无法用确认码重置。忘记密码或宿主记录损坏时，保留现场并用原宿主管理员的 `seenzus-gateway ui` 短时链接在原控制入口管理，核验同一安装的受限备份。回退时先停该实例，另存并移出监听策略，按原方式重启验证本机入口。必要时依安装指南用旧包保数据回退，旧版仅可在可信宿主上使用。不要删除账号文件、换数据根或解绑来修复登录。

## English quick start and recovery

For a Linux system service or X2, use a root-owned directory (0700) and root-owned files (0600). Before installation, only the original `local-owner.json` generated by this version and an optional `web-lan.json` may be present. Copy the approval byte for byte, including line endings. Regenerate older test seeds and replace their codes. The checksum detects corruption. Use a trusted installer and protected media to establish provenance. Keep any externally supplied certificate and key outside the data root at distinct absolute paths. Do not include links or old state. To add a LAN policy alone, install into an empty directory first.

For a new headless unit, run `seenzus-gateway owner-prepare /secure/new-device-01` on a trusted installation computer before first boot. Use a new absolute directory per device. Deliver the displayed one-time code privately. Offline, place the generated `local-owner.json` and the LAN policy in the device’s empty data root, with external files only if configured. Protect files with mode 0600 and the directory with 0700 or equivalent ACLs. Never clone a seed or overwrite an installation. The code is valid for 24 hours from first initialization. Enter it directly on the trusted HTTPS page in step 3 instead of running a host command. No SSH is needed.

1. Keep the original control socket on loopback. Use the installed account and data root. Linux system services and X2 use `/var/lib/seenzus-gateway`, Windows services use `%ProgramFiles%\seenzus-gateway\data`. Set `SEENZUS_GATEWAY_HOME` accordingly. Before upgrading an existing installation, verify a restricted full backup, keep the same root and follow the [installation guide](INSTALL.md).
2. LAN access is opt-in. For automatic issuance put `{"listen":"192.168.1.101:9792"}` in `web-lan.json` using the host's actual private IPv4. Alternatively supply both external paths as above. Restrict the firewall and restart. Check `data.dashboard` in `seenzus-gateway status --target local --json`. Existing external configurations retain case-insensitive field matching and may use a combined PEM at runtime. With a public or callback proxy, use the host-only `seenzus-gateway lan-ca --read-only --json` and decode `data.ca_der_base64` as shown above. Otherwise, for automatic TLS open `lan_trust_url` directly on the host, download the DER CA certificate and compare its SHA-256 against `lan_ca_sha256` on the trusted console. Transfer only the public certificate. Use the platform guides above to trust it on management clients. Check the exact `lan_url` and stop on any warning. The 90-day leaf renews under the same CA within 30 days of expiry. Update the address and restart after IP changes. Check `lan_renewal` for `read_only` or `failed` while the current leaf remains usable. An expired identity reports `invalid_identity`. Keep `lan-tls/` private in protected host backups. Remove trust on retirement or compromise.
3. Use the preinstalled code if available. It does not preset an account name. Otherwise, in the trusted installer, host or container terminal run `seenzus-gateway owner-code` after initialization. For SSH-only legacy hosts use the existing administrator channel once. Host codes expire after five minutes. Refresh the dashboard and enter the full 26-character code. Choose a case-sensitive local username (1–32 ASCII letters, digits, dots, underscores or hyphens, starting with a letter) and password (at least 12 characters after trimming, at most 512 bytes total). Keep the code private. Existing accounts keep their usernames. Legacy accounts without a stored username sign in as `owner`. A replacement invalidates the previous code. Enrollment preserves the installation ID, permissions, integrations, devices and cloud binding. Verify them and sign in again. No cloud account or SSH is needed for subsequent local sign-in.
4. Use separate data roots and ports for each instance. Check the name and address in each tab. Sessions last up to 30 minutes or seven days with “Remember this browser”. Sign out on shared computers. A daemon restart requires a fresh login on that gateway. Local devices remain available without internet once the local engine is ready. Cloud-only integrations can be unavailable.
5. Check the interface and port, certificate, system clock and permissions if the LAN endpoint is unavailable. Wait a minute after repeated failures. For a failed migration try signing in first, then request another code only if enrollment is incomplete. Codes cannot reset an existing password. Keep `local-owner.json` and `web-lan.json` in a protected whole-host backup outside portable snapshots. Use the original host administrator's `seenzus-gateway ui` link for recovery. To roll back, stop this instance, put the LAN policy aside, verify local control and follow the data-preserving package rollback procedure. Never purge data or re-pair as a login fix.
