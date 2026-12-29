# 个人版 OCI 运行时安装契约

本页供安装包构建和验收使用。三个后端须随对应的受信平台包一起验证。普通 Docker ZIP、系统服务和外部 Compose 部署保留原有生命周期。已有网关的 `runtime_backend` 为空或 `docker` 时继续使用 Docker，不能把配置缺失当成迁移许可。

## 构建输入

在现有的固定引擎摘要和包清单构建参数上，向 `scripts/release.py` 增加 `--runtime-manifest <文件>`，指定 `output/m3` 下单独的全新输出目录。输入为 JSON 对象，键须恰好为 `windows-amd64`、`darwin-arm64`、`linux-amd64`、`linux-arm64`。每项仅含 `sha256`、`bytes` 和 `sources` 三个字段，分别是小写 SHA-256、1 字节至 32 GiB 之间的整数字节数和 1 至 8 个固定 HTTPS 地址。元数据写入 `manifest.json` 的 `runtimes`，每个 `seenzus-gateway-native-<版本>-<目标>.zip` 携带本目标的 `runtime-manifest.json`。构建门禁核对二进制、归档和摘要。省略该参数即构建原有 Docker 包。

受保护标签的正式构建只接受同一提交跟踪的 `release/platform-runtimes.json`。另行审批的整文件 SHA-256 来自 `SEENZUS_GATEWAY_RUNTIME_MANIFEST_SHA256`，由工作流传给 `--runtime-manifest-sha256`。清单和批准值必须成对提供且匹配。未提供时保留原有 Docker 流程。已提供时，Docker 的发布目录、恢复批次和稳定 OTA 清单保持原样，额外产物由现有构建任务独立保存为私有 Actions artifact。此路径仅适用于首次构建，恢复旧批次不会重新签发。

`output/m3/native/release/SHA256SUMS.txt` 覆盖全部原生 ZIP、二进制、清单和引擎包清单。`output/m3/native/native-SHA256SUMS.sig` 是独立的 Ed25519 分发签名。用独立批准的公钥验证 `scripts/platform_runtimes.py` 的 `attestation` 所生成的字节串（固定域、完整标签和原始摘要清单），再逐项验证文件。禁止把该目录作为第二套稳定 OTA 发布。

`python -B scripts/test_native_artifacts.py` 用合成载荷和固定镜像引用执行未签名四目标构建。从本平台导出的 ZIP 中取出实际程序，在有隔离标记的临时目录测试安装。沙箱只使用已校验的离线缓存，跳过系统启用、真实来宾和容器启动，以回环替身验证认证 doctor。图形入口在提交后通过 `sandbox_web` 返回原本会打开的地址，测试不会启动浏览器。

构建方在同一受信二进制内用 Go 链接器 `-X` 设置以下字符串。表中包名相对于 `github.com/neuron-future/seenzus-gateway/internal/`。运行时不接受用户传入安装命令、镜像标签或任意下载地址。

| 字段 | 内容 |
| --- | --- |
| `engine.ReleaseEngine` | 项目引擎仓库的完整 `@sha256:` 引用。镜像需含本版回环检查、发现模板、依赖和默认入口，并能在目标架构的 Podman 中按同一摘要复核 |
| `engine.ReleaseRuntime` | 本平台运行包的 SHA-256，64 位小写十六进制。Docker ZIP 留空 |
| `installer.ReleaseRuntimeSize` | 运行包精确字节数，十进制 |
| `installer.ReleaseRuntimeURL` | 一个或多个固定 HTTPS 下载地址，以逗号分隔，按顺序尝试，禁止携带凭据或重定向 |

个人版用已验证二进制的 `install --yes` 安装，图形入口使用 `install --yes --open`，两者经 `cli.InstallPackage` 进入。安装器沿用下载校验、重启检查点和本机认证 doctor。只有当前安装 ID、启动代次、后端、引擎 API 和设备池均通过，且没有安全模式、恢复模式或待恢复事务，才提交安装。GUI 在成功后打开本机 Web。独立使用无需云端配对。

## 载荷与宿主条件

| 后端 | 载荷 | 宿主和来宾约定 |
| --- | --- | --- |
| Linux `podman` | 未压缩 tar，含 `bin/podman`、所需的 OCI 运行程序、conmon 和配套文件 | 个人 systemd 用户服务，需要非 root 账号、用户命名空间、从属 UID/GID 分配及系统映射助手。容器禁用提权，使用 host 网络。SELinux enforcing 下仅给实例专用 `/config` 绑定挂载增加私有 `Z` 标签 |
| macOS `lima-vz` | 未压缩 tar，含 `bin/limactl`、Lima 配套文件与匹配架构的 `base.img` | VZ 客体预置供 Lima 登录用户运行的 rootless `/usr/bin/podman`、`/usr/sbin/ip` 和所需系统依赖。仅共享实例 engine 目录，使用 VirtioFS。端口转发限同端口回环 |
| Windows `wsl2` | 可供 WSL2 导入的 Linux rootfs tar | 预置普通用户 `gateway`（1000:1000）、rootless `/usr/bin/podman`、mount、coreutils、GNU find 与空目录 `/mnt/seenzus-engine`。客体须支持宿主目录的 Linux 属主和权限语义（含 DrvFS metadata）、用户命名空间和 localhost 转发。使用独立发行版，核对名称、版本和安装路径 |

Unix tar 路径仅允许 `bin/`、`lib/`、`share/` 下的普通文件及 Mac 的 `base.img`。构建方应展开软链接并验证工具可在解包后的目录运行。安装器按摘要隔离目录、校验后原子发布，重试时比对原文件。保留已有镜像、配置与身份。当前只接受新装和同包修复，拒绝直接覆盖不同版本的运行包。失败后保留已验证载荷和已创建的专用来宾，方便重试。

同包修复在切换宿主之前从校验过的包逐文件检查载荷，首次启动和启动预检也会复核本机缓存与已发布目录。发现 `runtime_integrity` 时停止使用不匹配的文件，保留数据、凭据和现有来宾，用原始受信包恢复同一摘要下的缺失文件和权限，再重试安装。禁止通过清空数据根重建。

Lima 的每次调用都使用独立的 `LIMA_HOME`。目录归当前用户私有，按网关项目和运行包隔离，拒绝默认和覆盖配置。归属记录和目录一起原子发布。首创前记录安装 ID、专用目录、实例名、包摘要和配置摘要，只有记录匹配，且私有实例目录为空或仅含本用户独占的未写完 `lima.yaml` 时，才允许重建未完成的实例。文件内容必须为空或与本次配置的前缀逐字节相同。没有归属依据的目录、异主记录和未知文件均保留并拒绝接管。复用前同时核对归属记录、实例文件和 `limactl list --format json` 的生效配置。仅在受管实例停止时切换网络。管理员提供的 Unix socket 需由 root 运行的 `/opt/socket_vmnet/bin/socket_vmnet --vmnet-mode=bridged --vmnet-interface=en0 /var/run/seenzus/bridged.sock` 直接监听，接口可为其他已启用并支持组播的 en 设备。缺失、shared 或无法确认服务端身份时保留默认 NAT。桥接启动失败且确认实例已停止时重试 NAT。

WSL 发行版的 `/etc/wsl.conf` 必须是 root 所有的普通文件，使用以下固定内容和 LF 换行。导入前检查归档，运行前再次核验配置、互操作和挂载表。

```ini
[automount]
enabled=false
mountFsTab=false
[interop]
enabled=false
appendWindowsPath=false
[gpu]
enabled=false
[boot]
systemd=true
```

受管发行版显式关闭 GPU。若宿主仍提供系统 GPU 共享，只允许挂载点和超级块均只读的 9p 共享 `/usr/lib/wsl/lib` 和 `/usr/lib/wsl/drivers`，共享名须与目录匹配。该例外不允许额外挂载宿主数据目录。

受管 WSL2 后端使用单目录 `drvfs`（9p）挂载。仅在专用来宾内以 root 执行该挂载，将本实例的 `engine` 目录挂到 `/mnt/seenzus-engine`，启用 metadata，禁止设备与 setuid。挂载后复查实际源与目标，限定唯一引擎绑定并要求 `rw,nosuid,nodev`。Virtio-9p 从 `aname=drvfs;path=…` 取实际路径并检查 metadata。virtiofs 使用 `/usr/bin/readlink` 读取 `/run/wsl/virtiofs/<GUID>` 的 WSL 映射，核对设备或子共享标识对应的规范宿主目录。聚合模式还要求 `/run/wsl/virtiofs-mounts/drvfs` 与引擎绑定的设备号相同，且普通用户通过 `/usr/bin/find` 枚举聚合根时只看到该 GUID 目录。引擎管理始终使用普通用户。

**不支持预先导出固定盘或额外用户共享的聚合 virtiofs。** 发行版的 `[automount] enabled=false` 无法限制宿主预导出。即使只绑定了引擎目录，聚合根仍可暴露其他数据。发现额外导出或无法核实聚合范围时，启动检查返回 `runtime_wsl_aggregate_unsupported`，认证状态的 `runtime.diagnostic` 说明原因。不会自动放宽隔离、改用整盘挂载或修改宿主配置。

Windows 首次启用 WSL 时由系统请求 UAC 授权，只执行系统的 WSL 安装命令，原生 CLI 包使用当前用户 RunOnce 续装。[图形桌面包](DESKTOP_INSTALLER.md) 复用同一原生后端，改由图形入口管理带归属校验的当前用户 Run 项。若返回 `runtime_restart_required`（退出码 4），请重启 Windows 并用同一账户登录。续装保留原来的打开 Web 选项。不会自动重启、修改全局网络模式或关闭其他发行版。

## 诊断与验收

已提交的个人原生部署重启时若引擎离线，本机 Web 和认证 API 继续在线。用 `doctor` 检查离线状态，修复运行环境后由管理员执行 `up`。初装、试装、升级仍要求就绪才能提交。

`status` 和 `doctor` 的 `runtime` 字段区分容器状态、网络类型、手动 IP、厂商云和局域网发现能力。Linux host 具备组播网络条件。Mac 如需桥接，管理员须预先将已授权的桥接模式 socket_vmnet 服务绑定到受 root 保护的 `/var/run/seenzus/bridged.sock`。还须确认 VZ 运行中、专用接口 `szbridge0` 已启用并具有有效 IPv4 地址。未确认时按 NAT 或未知处理。Windows 即使使用 mirrored 模式也不声明组播通过。

能力标记只反映网络条件。正式验收还要验证镜像内协议实际加载、同机回环可达、真实发现、接入、设备读数变化和重启恢复。既有用户配置原样保留。host 网络下若不能直接证明 HTTP 仅监听 127.0.0.1 且端口匹配，入口会阻止启动。
