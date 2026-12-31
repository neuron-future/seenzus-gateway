# seenzus Gateway 中文快速入门

[中文首页](README.md) · [English](README.en.md) · [桌面安装与验签](docs/DESKTOP_INSTALLER.md)

## 1. 下载并核对版本

以下步骤适用于 v0.4.1。先到[正式发行仓](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest)看版本和附件说明。若尚未提供目标版本或原生包，请按实际发行说明选择。源码仓的 [v0.3.2](https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.3.2) 是历史版本。GitHub 自动打包的源代码不能直接安装。

- Windows x64 和 Apple 芯片 Mac 优先选择标为原生的桌面包。它们分别使用 WSL 2 和 Lima VZ，无需 Docker。
- Linux x64、ARM64 或已有 Docker 用户可选对应的 CLI ZIP，先启动 Docker 和 Compose。已有安装请先看[保留数据换包](docs/INSTALL.md#保留数据换包)。

先用 PowerShell 的 `Get-FileHash -Algorithm SHA256 .\FILE.zip`、macOS 的 `shasum -a 256 FILE.zip` 或 Linux 的 `sha256sum FILE.zip` 计算实际文件的摘要。将 `FILE.zip` 替换为下载的文件名。桌面包对照同名 `.zip.sha256`，CLI 包对照同版外部 `SHA256SUMS.txt`。缺项或不一致时停止。

CLI ZIP 要核对外部 `SHA256SUMS.txt` 并用独立确认的公钥离线验证 `distribution/v1`。另发的桌面 setup ZIP 不在四包签名清单内，请核对同名 `.zip.sha256`，并验证 Windows 代码签名或 macOS Developer ID 签名与公证。见[离线验签步骤](docs/DESKTOP_INSTALLER.md#offline-verification)。如 macOS Gatekeeper 或 Windows SmartScreen 提示无法验证开发者，请暂停，通过独立可信渠道核实发布者身份或签名证明。仅凭下载来源和摘要一致不能放行。

## 2. 安装并打开管理页

完整解压后，Windows 打开 `SeenzusGatewaySetup.exe`，按提示启用 WSL 2。如需重启，保存工作、手动重启并登录原账号。Mac 打开 `seenzus Gateway Installer.app`。等健康检查完成，浏览器未打开时用安装器显示的地址，通常为 [本机管理页](http://127.0.0.1:9792/)。

独立使用无需注册 seenzus。需要本地管理员时，在这台电脑的交互终端运行 `seenzus-gateway owner-code` 并刷新管理页。自定账号和至少 12 个字符的密码，输入完整 26 位 Base32 确认码（A–Z、2–7）。新签发的码有效 5 分钟，旧码立即失效。密码和确认码都只在本机填写。

macOS 个人安装后若找不到命令，请用 `~/.local/bin/seenzus-gateway owner-code`，其他命令也用同一路径。若图形客户端找不到程序，将 MCP 配置的 `command` 改为 `~/.local/bin/seenzus-gateway` 展开后的绝对路径（运行 `echo "$HOME/.local/bin/seenzus-gateway"` 查看）。Windows 更新 PATH 后，请完全退出并重新打开终端和 AI 客户端。

## 3. 连接助手和设备

以 Codex 为例，在本机生成 MCP 配置，合并到客户端配置后重启客户端。

```sh
seenzus-gateway mcp config --client codex --target local
```

**默认允许配置网关、接入和控制设备。** 仅需查看就先在命令末尾加 `--read-only`。所有已接入设备都遵循相同的写权限和服务检查，没有额外的 AI 策略限制。可信助手也可能执行开锁、报警撤防等动作。

选择独立使用，或指定国内或国际服务，让助手直接生成云端配对链接。在浏览器核对空间并授权，再回复「我已完成授权」或「取消」。完成后检查网关在线、目录已同步。

在管理页搜索品牌。登录并选择家庭。让助手读取一盏灯的状态，手动切换后再读一次，确认状态与更新时间都已变化。

网关源码和安装包均未捆绑米家集成（`xiaomi_home`）。米家集成及相关米家云 API 仅授权个人为非商业目的使用 Home Assistant。如需将该集成或 API 用于其他软件、应用、Web 服务、商业化或云服务，或有任何超出许可范围的用途，须另行取得权利人书面许可。使用“小米”“米家”等相关名称推广使用该组件的软件或硬件，也须另行取得权利人书面许可。请先阅读[固定上游许可](https://github.com/XiaoMi/ha_xiaomi_home/blob/75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md)，确认用途获准后再批准下载。
