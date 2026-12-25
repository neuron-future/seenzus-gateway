# seenzus Gateway 0.3.4 安装测试单

本表用于个人电脑安装测试。黑豹 X2 首位内部试用另填[九项验收表](X2_TRIAL.md)，单独记录实际板卡、引擎和 App 版本。

仅供内部测试。用干净的普通用户账号和干净的 Docker 环境。先关闭正在编辑配置的 AI 客户端。以下命令会安装用户登录自启，并给 Codex 加只读连接。没有 Codex 时，安装和卸载都去掉客户端和只读参数，单独记录跳过了 AI 测试。

## 领文件

| 机器 | 程序 ZIP | 引擎文件 |
| --- | --- | --- |
| Mac（Apple 芯片） | seenzus-gateway-0.3.4-darwin-arm64.zip | seenzus-gateway-engine-2026.12.2-arm64.tar.gz |
| Windows x64 | seenzus-gateway-0.3.4-windows-amd64.zip | seenzus-gateway-engine-2026.12.2-amd64.tar.gz |
| Linux x64 | seenzus-gateway-0.3.4-linux-amd64.zip | seenzus-gateway-engine-2026.12.2-amd64.tar.gz |
| Linux ARM64 | seenzus-gateway-0.3.4-linux-arm64.zip | seenzus-gateway-engine-2026.12.2-arm64.tar.gz |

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

使用普通用户 PowerShell。先运行 `Get-FileHash .\seenzus-gateway-0.3.4-windows-amd64.zip -Algorithm SHA256`。核对 ZIP 摘要后再解压。把下面的提示换成引擎文件的 64 位摘要。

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

## 验收

- [ ] 预演没有写入配置。正式安装提示就绪。状态里 `ok`、`data.engine.managed` 和 `data.pool.ready` 都为 true。
- [ ] 浏览器打开 http://127.0.0.1:9792/ 。能看到网关页面。新空间没有设备也正常。
- [ ] 重启客户端。请它“通过 seenzus Gateway 调用 seenzus_gateway_get_status 和 seenzus_gateway_list_devices，只读，不执行控制”。检查两次工具调用都有返回。空列表可以通过。
- [ ] 注销后重新登录。等 Docker 启动，重新检查网页和状态。没有接设备时，标记设备接入、授权和控制未测。
- [ ] 关闭客户端。在原解压目录运行下表的停止命令。网页应停止响应。再运行卸载命令。重新打开客户端确认连接已移除。

| 系统 | 停止 | 卸载 |
| --- | --- | --- |
| Mac、Linux | `./seenzus-gateway down --target local` | `sh scripts/uninstall.sh --scope user --client codex --yes` |
| Windows | `.\seenzus-gateway.exe down --target local` | `.\scripts\uninstall.ps1 -Mode task -NoHosts -Client codex -Yes` |

默认保留数据、镜像、安装锁和客户端备份或恢复副本。只在确认是可丢弃的测试数据时，卸载时追加 `--purge-data` 或 `-PurgeData`。它不删除镜像和客户端备份。保留原解压目录直到验收结束。

## 失败时回传

发系统版本和架构、两个文件名和校验结果、Docker 与 Compose 版本、失败步骤、时间、预期和实际现象、错误码。可附 `seenzus-gateway doctor --target local` 的相关几行，在解压目录用上面的程序路径运行。说明是否重登、是否联网。先删去账号、密码、令牌、Cookie、授权链接、二维码、邮箱、用户名、路径、局域网地址和空间或设备信息。不要发完整配置、原始日志、备份、数据目录或浏览器地址栏。
