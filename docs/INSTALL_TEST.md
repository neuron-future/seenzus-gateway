# seenzus Gateway 首装与首用验收 / Installation and first use

本表用于个人电脑安装测试。黑豹 X2 首位内部试用另填[九项验收表](X2_TRIAL.md)，单独记录实际板卡、引擎和 App 版本。

## 正式包验收 / Stable package

在独立、无旧数据的普通用户环境中测试，分别记录 Windows x64、Linux x64、Linux ARM64、macOS Apple 芯片的结果。不要在生产网关上试装。按[安装与更新](INSTALL.md)操作，公开版不使用下文内部引擎归档。

| 步骤 | 通过条件 |
|---|---|
| 取包 | 从 [releases/latest](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest)记录实际跳转标签、平台、ZIP、同版外部 `SHA256SUMS.txt` 和校验结果。仍为 v0.3.2 时记录已知引擎启动问题，暂停新装。 |
| 冷装 | 空缓存 Docker、Compose、网络和普通用户权限可用。以无代理国内网络单列下载、镜像拉取、依赖获取结果。模拟缺 Docker、拒绝访问、下载超时、旧收据时应有可行提示并保留现场。 |
| 预演与确认 | 复制首页首装请求，确认客户端和权限。预演通过且明确同意后才安装。检查本机状态和诊断。网页可开但设备池未就绪或恢复未完成均不能通过。 |
| 重启与选择 | 重登系统、重启客户端，发送「继续设置 seenzus Gateway」。先读 MCP 状态，再核对目标与权限，无重装、无强制注册。两套干净环境分别选择独立和连接。独立选择在重启、添加首台设备后仍生效，主动连接仍可用。 |
| 权限与授权 | 只读与可配置分别测试。只读不尝试写入，由本人在本机管理页完成并回原会话复读。取消、超时后本地可继续，核对绑定、在线、待同步和空目录分别报告。 |
| 首台设备 | 独立记录授权前后有效设备数。本人改变传感器读数，确认两次状态、单位、时间戳。零新增、离线、旧数据和仅授权成功不能通过设备验收。模拟数据和实测分栏。 |

Run each platform in a clean, isolated user environment. Record the actual stable tag, platform ZIP and checksum from that same release. Stop if latest is still v0.3.2. Follow [Installation and updates](INSTALL.md), never the internal archive workflow below. Record direct mainland connectivity separately for assets, images and dependencies. Check missing prerequisites, denied permissions and existing installations without overwriting data.

Test both MCP access levels, both onboarding choices and restart/resume. Require a healthy engine and pool with no recovery pending. Confirm independent use persists without another prompt. Read-only users finish in the local dashboard and return to the same chat. Separate authorization, binding, connectivity, sync and device evidence. An empty list can verify transport only. Require a real device change with units and timestamps for acceptance. Label simulated, skipped and failed cases separately.

## 内部离线归档测试 / Internal archive only

仅在收到同批次内部 ZIP 和配套引擎归档时使用。内部构建版本不代表公开发行版本。用干净的普通用户账号和干净的 Docker 环境。先关闭正在编辑配置的 AI 客户端。以下命令会安装用户登录自启，并给 Codex 加只读连接。没有 Codex 时，安装和卸载都去掉客户端和只读参数，单独记录跳过了 AI 测试。

### 领文件

| 机器 | 程序 ZIP | 引擎文件 |
| --- | --- | --- |
| Mac（Apple 芯片） | 后缀为 `darwin-arm64.zip` 的同批次 ZIP | seenzus-gateway-engine-2026.12.2-arm64.tar.gz |
| Windows x64 | 后缀为 `windows-amd64.zip` 的同批次 ZIP | seenzus-gateway-engine-2026.12.2-amd64.tar.gz |
| Linux x64 | 后缀为 `linux-amd64.zip` 的同批次 ZIP | seenzus-gateway-engine-2026.12.2-amd64.tar.gz |
| Linux ARM64 | 后缀为 `linux-arm64.zip` 的同批次 ZIP | seenzus-gateway-engine-2026.12.2-arm64.tar.gz |

1. 从可信渠道另取这两个文件的 SHA-256。缺文件、没有可信摘要或校验不一致就停下。测试包没有正式更新签名，自动更新关闭。
2. 先运行 `docker info` 和 `docker compose version`。两条都要成功。使用本机 Linux 容器。Docker 要能在登录后启动。确认 9792 和 18123 端口空闲。安装文件来自本地，首次启动仍可能联网下载依赖。
3. 只解压校验通过的 ZIP 到新目录 `gateway`。引擎文件放在这个目录旁边，保持文件名和压缩格式。导入脚本会核对摘要。遇到已有同名镜像就停下，避免覆盖。系统安全策略阻止运行时保留提示，勿关闭防护。

## Mac 和 Linux

Mac 在终端用 `shasum -a 256 文件名.zip`。Linux 用 `sha256sum 文件名.zip`，还要确认 `systemctl --user show-environment >/dev/null` 成功。把输出的摘要和收到的 ZIP 摘要逐位核对。解压后在上一级目录执行。将引号里的提示换成引擎文件的 64 位摘要。Linux x64 把下面的 arm64 换成 amd64。

```sh
cd gateway
sh scripts/load-engine.sh ../seenzus-gateway-engine-2026.12.2-arm64.tar.gz '引擎文件的SHA256'
```

看到 Verified 和正确架构再继续。每条命令都要成功才运行下一条。

```sh
chmod +x seenzus-gateway
sh scripts/install.sh --scope user --client codex --read-only --dry-run
sh scripts/install.sh --scope user --client codex --read-only
./seenzus-gateway status --target local --json
```

## Windows x64

使用普通用户 PowerShell。对收到的 Windows ZIP 运行 `Get-FileHash -Algorithm SHA256` 并指定文件路径。核对 ZIP 摘要后再解压。把下面的提示换成引擎文件的 64 位摘要。

```powershell
cd gateway
.\scripts\load-engine.ps1 -Archive ..\seenzus-gateway-engine-2026.12.2-amd64.tar.gz -Sha256 '引擎文件的SHA256'
```

看到 Verified 和 linux/amd64 再继续。逐条执行。遇到错误就停下。保留 `-NoHosts`，避免改系统映射。

```powershell
.\scripts\install.ps1 -Mode task -NoHosts -Client codex -ReadOnly -DryRun
.\scripts\install.ps1 -Mode task -NoHosts -Client codex -ReadOnly
.\seenzus-gateway.exe status --target local --json
```

### 内部归档基础验收

- [ ] 预演没有写入配置。正式安装提示就绪。状态里 `ok`、`data.engine.managed` 和 `data.pool.ready` 都为 true，`data.runtime_recovery_pending` 为 false。另查 `doctor --target local --json` 的引擎和控制接口均为 `ready`，无安全或恢复模式。
- [ ] 浏览器打开 http://127.0.0.1:9792/ 。能看到网关页面。新空间没有设备也正常。
- [ ] 重启客户端。请它“通过 seenzus Gateway 调用 seenzus_gateway_get_status 和 seenzus_gateway_list_devices，只读，不执行控制”。检查两次工具调用都有返回。空列表仅代表 MCP 连通，设备验收未通过。
- [ ] 注销后重新登录。等 Docker 启动，重新检查网页和状态。没有接设备时，标记设备接入、授权和控制未测。
- [ ] 关闭客户端。在原解压目录运行下表的停止命令。网页应停止响应。再运行卸载命令。重新打开客户端确认连接已移除。

| 系统 | 停止 | 卸载 |
| --- | --- | --- |
| Mac、Linux | `./seenzus-gateway down --target local` | `sh scripts/uninstall.sh --scope user --client codex --yes` |
| Windows | `.\seenzus-gateway.exe down --target local` | `.\scripts\uninstall.ps1 -Mode task -NoHosts -Client codex -Yes` |

默认保留数据、镜像、安装锁和客户端备份或恢复副本。只在确认是可丢弃的测试数据时，卸载时追加 `--purge-data` 或 `-PurgeData`。它不删除镜像和客户端备份。保留原解压目录直到验收结束。

## 失败时回传

发系统版本和架构、两个文件名和校验结果、Docker 与 Compose 版本、失败步骤、时间、预期和实际现象、错误码。可附 `seenzus-gateway doctor --target local` 的相关几行，在解压目录用上面的程序路径运行。说明是否重登、是否联网。先删去账号、密码、令牌、Cookie、授权链接、二维码、邮箱、用户名、路径、局域网地址和空间或设备信息。不要发完整配置、原始日志、备份、数据目录或浏览器地址栏。
