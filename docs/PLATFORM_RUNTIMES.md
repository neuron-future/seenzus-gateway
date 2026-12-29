# 个人版 OCI 运行时安装契约

本页供安装包构建和验收使用。三个后端须随对应的受信平台包一起验证。普通 Docker ZIP、系统服务和外部 Compose 部署保留原有生命周期。已有网关的 `runtime_backend` 为空或 `docker` 时继续使用 Docker，不能把配置缺失当成迁移许可。

## 构建输入

构建方在同一受信二进制内用 Go 链接器 `-X` 设置以下字符串。表中包名相对于 `github.com/neuron-future/seenzus-gateway/internal/`。运行时不接受用户传入安装命令、镜像标签或任意下载地址。

| 字段 | 内容 |
| --- | --- |
| `engine.ReleaseEngine` | 项目引擎仓库的完整 `@sha256:` 引用。镜像需含本版回环检查、发现模板、依赖和默认入口，并能在目标架构的 Podman 中按同一摘要复核 |
| `engine.ReleaseRuntime` | 本平台运行包的 SHA-256，64 位小写十六进制。Docker ZIP 留空 |
| `installer.ReleaseRuntimeSize` | 运行包精确字节数，十进制 |
| `installer.ReleaseRuntimeURL` | 一个或多个固定 HTTPS 下载地址，以逗号分隔，按顺序尝试，禁止携带凭据或重定向 |

用户安装经 `cli.InstallPackage` 或同一二进制的 `install` 进入。安装器沿用下载校验、重启检查点和本机认证 doctor。只有当前安装 ID、启动代次、后端、引擎 API 和设备池均通过，且没有安全模式、恢复模式或待恢复事务，才提交安装。GUI 在成功后打开本机 Web。独立使用无需云端配对。

## 载荷与宿主条件

| 后端 | 载荷 | 宿主和来宾约定 |
| --- | --- | --- |
| Linux `podman` | 未压缩 tar，含 `bin/podman`、所需的 OCI 运行程序、conmon 和配套文件 | 个人 systemd 用户服务，需要非 root 账号、用户命名空间、从属 UID/GID 分配及系统映射助手。容器禁用提权，使用 host 网络 |
| macOS `lima-vz` | 未压缩 tar，含 `bin/limactl`、Lima 配套文件与匹配架构的 `base.img` | VZ 客体预置供 Lima 登录用户运行的 rootless `/usr/bin/podman`、`/usr/sbin/ip` 和所需系统依赖。仅共享实例 engine 目录，使用 VirtioFS。端口转发限同端口回环 |
| Windows `wsl2` | 可供 WSL2 导入的 Linux rootfs tar | 预置普通用户 `gateway`、rootless `/usr/bin/podman` 和 `/usr/bin/wslpath`。客体须支持宿主目录的 Linux 属主和权限语义（含 DrvFS metadata）、用户命名空间和 localhost 转发。使用独立发行版，核对名称、版本和安装路径 |

Unix tar 路径仅允许 `bin/`、`lib/`、`share/` 下的普通文件及 Mac 的 `base.img`。构建方应展开软链接并验证工具可在解包后的目录运行。安装器按摘要隔离目录、校验后原子发布，重试时比对原文件。保留已有镜像、配置与身份。当前只接受新装和同包修复，拒绝直接覆盖不同版本的运行包。失败后保留已验证载荷和已创建的专用来宾，方便重试。

Windows 首次启用 WSL 时由系统请求 UAC 授权，只执行系统的 WSL 安装命令，使用当前用户 RunOnce 续装。不会自动重启、修改全局网络模式或关闭其他发行版。

## 诊断与验收

`status` 和 `doctor` 的 `runtime` 字段区分容器状态、网络类型、手动 IP、厂商云和局域网发现能力。Linux host 具备组播网络条件。Mac 如需桥接，管理员须预先将已授权的桥接模式 socket_vmnet 服务绑定到受 root 保护的 `/var/run/seenzus/bridged.sock`，在创建实例前准备好。还须确认 VZ 运行中、专用接口 `szbridge0` 已启用并具有有效 IPv4 地址。未确认时按 NAT 或未知处理。Windows 即使使用 mirrored 模式也不声明组播通过。

能力标记只反映网络条件。正式验收还要验证镜像内协议实际加载、同机回环可达、真实发现、接入、设备读数变化和重启恢复。既有用户配置原样保留。host 网络下若不能直接证明 HTTP 仅监听 127.0.0.1 且端口匹配，入口会阻止启动。
