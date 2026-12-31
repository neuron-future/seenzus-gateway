# seenzus Gateway

**用你的 AI 助手查看和控制已接入的设备。**

简体中文 · [English](README.en.md)

设备来自不同的品牌，就要装不同的 App。seenzus Gateway 把它们接到你自己的机器上，再交给你的 AI 使用。你说一句话，它去查看和控制。支持范围随型号、地区和服务商而异。

- **自己接入，自己授权。** 接入哪些账号由你决定，随时可以移除。
- **在本机运行。** 装在电脑或小主机上，设备历史默认在本机保留 7 天。
- **用你自己的 AI 助手。** 兼容的 MCP 客户端可以连接。
- **免费使用。** 本地基础功能无需注册 seenzus。设备厂商或 AI 服务可能要求登录。

网关不能定时、联动，也不能在外面控制。想要这些，或者想和别人一起用，可以连接 seenzus：[国内](https://app.seenzus.cn/?source=gateway) · [境外](https://seenzus.ai/?source=gateway)。这是可选的。

## 第一次安装（v0.4.1）

从[正式发行仓](https://github.com/neuron-future/seenzus-gateway-releases/releases/latest)核对版本、平台和运行方式。源码仓的 [v0.3.2](https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.3.2) 仅供历史查阅。若最新正式版仍低于 v0.4.1，请按所下载版本的说明操作。已有安装先看[保留数据换包](docs/INSTALL.md#保留数据换包)。

| 你的电脑 | 首装选择 |
|---|---|
| Windows x64 | 选发行说明标为**原生**的 `windows-amd64-setup.zip` 结尾的包。完整解压后打开 `SeenzusGatewaySetup.exe`。按提示启用 WSL 2，若需重启，保存工作后手动重启并登录原账号。 |
| Apple 芯片 Mac | 选标为**原生**的 `darwin-arm64-setup.zip` 结尾的包。解压后打开 `seenzus Gateway Installer.app`，按提示允许虚拟化。 |
| Linux x64 / ARM64，或继续使用 Docker | 选对应平台 CLI ZIP，先启动 Docker 和 Compose，按[安装指南](docs/INSTALL.md)操作。NAS 版延期。 |

原生桌面包通过 WSL 2 或 Lima VZ 运行引擎，无需安装 Docker。**仅凭文件名无法区分原生包和 Docker 兼容包**。下载前看发行说明，运行前按下表核验。首次安装可能联网。已有 Docker 数据不会自动迁移到原生环境。

### 下载后，先核对再打开

| 要确认什么 | 操作 |
|---|---|
| 文件是否完整 | 桌面 ZIP 下载同名 `.zip.sha256`，CLI ZIP 下载同版外部 `SHA256SUMS.txt`。将下列命令里的 `FILE.zip` 换成实际文件名，逐位比对同名条目的 64 位摘要。缺失或不符就停止。 |
| 分发内容是否获签 | 用独立确认的发布公钥离线验证 `distribution/v1`。它绑定四个 CLI ZIP 的清单、引擎镜像引用、OTA 清单和 Debian 对应源码清单。单独提供的 setup ZIP 不在这四项中。详见[验签步骤](https://github.com/neuron-future/seenzus-gateway/blob/main/docs/DESKTOP_INSTALLER.md#offline-verification)。 |
| 系统能否确认发布者 | 桌面 setup ZIP 还需验证 Windows 代码签名或 macOS Developer ID 签名与公证。如 macOS Gatekeeper 或 Windows SmartScreen 提示无法验证开发者，请暂停，通过独立可信渠道核实发布者身份或签名证明。仅凭下载来源和摘要一致不能放行。 |

- Windows PowerShell 用 `Get-FileHash -Algorithm SHA256 .\FILE.zip`
- macOS 用 `shasum -a 256 FILE.zip`
- Linux 用 `sha256sum FILE.zip`

## 接入第一台设备

1. **打开本机管理页。** 安装完成后等健康检查通过。浏览器没打开时，用安装器显示的本机地址，默认是 [127.0.0.1:9792](http://127.0.0.1:9792/)。独立使用无需注册 seenzus。
2. **按需设置本地管理员。** 在网关电脑的交互终端运行 `seenzus-gateway owner-code`，刷新管理页。自定账号和至少 12 个字符的密码，填入完整的 26 位 Base32 确认码（A–Z、2–7）。现场码 5 分钟有效，重新签发会使旧码失效。只在本机填写，不要发给助手。

   macOS 个人安装后若找不到命令，请用 `~/.local/bin/seenzus-gateway owner-code`，其他命令也用同一路径。若图形客户端找不到程序，将 MCP 配置的 `command` 改为 `~/.local/bin/seenzus-gateway` 展开后的绝对路径（运行 `echo "$HOME/.local/bin/seenzus-gateway"` 查看）。Windows 更新 PATH 后，请完全退出并重新打开终端和 AI 客户端。
3. **选择助手权限。** 以 Codex 为例，在本机运行 `seenzus-gateway mcp config --client codex --target local`，将输出合并到客户端配置后重启客户端。默认允许配置网关、接入和控制设备。只需查看时，生成配置前在命令末尾加 `--read-only`。
4. **选择独立使用或连接 seenzus。** 要连云时，告诉助手选择国内或国际服务，打开助手返回的云端配对链接，核对空间并授权。回复「我已完成授权」让助手检查绑定、在线和设备目录，或回复「取消」。以后也能从独立使用切换到连云。
5. **添加设备并回读。** 搜索品牌，在本机授权并选择家庭。让助手读取一盏灯的状态，手动切换后再读一次。

**米家许可范围**

网关源码和安装包均未捆绑米家集成（`xiaomi_home`）。米家集成及相关米家云 API 仅授权个人为非商业目的使用 Home Assistant。如需将该集成或 API 用于其他软件、应用、Web 服务、商业化或云服务，或有任何超出许可范围的用途，须另行取得权利人书面许可。使用“小米”“米家”等相关名称推广使用该组件的软件或硬件，也须另行取得权利人书面许可。请先阅读[固定上游许可](https://github.com/XiaoMi/ha_xiaomi_home/blob/75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md)，确认用途获准后再批准下载。

> [!WARNING]
> 所有已接入设备都按相同权限和服务规则控制，网关不再为 AI 额外拦截高风险操作。写权限可能包括开锁和报警撤防。请只授权可信客户端，保留手动控制方式。

## 让助手安装 CLI 包

若选择命令行安装，可把下面四行发给能在本机运行命令的助手。

```text
请从 https://github.com/neuron-future/seenzus-gateway-releases/releases/latest 获取适合这台电脑的正式版 CLI ZIP，首次安装 seenzus Gateway。
核验安装包后按包内 SKILL.md 操作。发现已有安装先停下，让我选择客户端和权限。
先告诉我要下载什么、会改哪些文件和端口。我确认一次后，请完成安装和健康检查。
带我选择独立使用或连接 seenzus，再接入第一台设备并核对读数。授权由我在本机完成。
```

请保留完整解压目录。网关不带 AI 模型，理解和对话由你自己的 AI 助手完成。

## 常见问题

**安装会改动什么？**
个人版在登录后启动，建立本机数据目录，并在所选原生环境或 Docker 中运行引擎。选了 AI 客户端时，还会在它的配置里加一项，并放一份操作说明。网页和引擎只在本机开放端口。每个系统改哪些文件，见[安装会改动什么](docs/INSTALL.md#安装会改动什么)。安装前可以先预览，卸载时默认保留数据。

**支持哪些品牌？**
让 AI 按品牌或型号搜索，例如美的。只尝试当前版本开放的集成。不同型号和地区的情况不一样，我们不保证每一款都能接。

**AI 能开锁、开燃气或者调空调吗？**
可以。获得写权限的 AI 能调用已接入设备支持的动作，包括开锁、开启燃气设备、调温和报警撤防。

> [!WARNING]
> **网关不会根据设备名称、类型或发起者额外拦截这些操作。** 只需查看时请选择只读令牌。只把设备写权限授予可信的使用者。

**要把密码告诉 AI 吗？**
不用。登录在本机页面上完成，密码不要发进对话。

**登录信息存在哪里？**
存在这台机器的网关数据目录里，只对安装网关的系统用户开放。文件没有另外加密，备份里也包含登录信息，请像保管密码一样保管它们。

**我的数据在哪里？**
单独使用时，设备状态和历史保存在你自己的机器上。你的 AI 查看设备时，会读到这些内容，再按它自己的方式处理。有些设备本来就要通过服务方的云端连接，这部分仍由服务方处理。网关会定期检查更新，可以关闭。

**连接 seenzus 以后会同步什么？**
生成配对链接时，网关会发送机器名称、安装标识和版本。连接后，你的 seenzus 空间会收到所有设备和控制项的标识、名称、厂商、型号、区域、状态、读数和变化。还会同步账号标识和名称（可能有登录名）、操作结果、网关运行和更新情况。启用直连时还会发送局域网地址。连接前可以查看同步范围。本机保存的 7 天历史不会上传。如果你在 seenzus 里接入新账号，填写的登录信息会经过 seenzus 传到网关。

**要花钱吗？**
Gateway 免费使用。你用的 AI 助手可能有自己的费用。

**不注册可以吗？**
可以。本地基础功能无需注册 seenzus，查看和基本控制一直能用。设备厂商或 AI 服务可能要求登录。

**电脑关机了呢？**
网关会停。想一直用，可以装在长期开着的设备上，比如小主机。

## 文档

| 想做什么 | 看这里 |
|---|---|
| 黑豹 X2 首次配对与试用验收 | 在对应版本的源码仓查看 `docs/X2_GUIDE.md` 和 `docs/X2_TRIAL.md`。这两份文档不随安装包分发。 |
| 安装、同版本换包、更新、卸载 | [安装与更新](docs/INSTALL.md) |
| 接入账号、重新授权、伴随服务 | [配置集成与伴随服务](docs/INTEGRATIONS.md) |
| 给 AI 助手的操作说明 | [SKILL.md](SKILL.md) |
| 命令、HTTP 接口和 MCP 工具 | [Control API](docs/CONTROL_API.md) |
| 整体设计与更新机制 | [架构说明](docs/ARCHITECTURE.md) |
| 社区集成 | [镜像与可信目录](docs/COMMUNITY.md) |

## 免责声明

1. seenzus Gateway 是独立项目，与任何设备品牌、平台或第三方开源项目都没有隶属、合作或背书关系。相关名称和商标归各自权利人所有。
2. 设备和账号由你自行接入、自行授权。请确认你有权使用它们，并遵守相应服务的条款。
3. 能否接入和控制，取决于设备型号、所在地区和服务提供方。对方调整服务后，功能可能变化或停用。
4. 请不要把它作为安防、医疗、消防等关键用途的唯一手段。门锁、燃气、加热类设备，请保留原有的手动控制方式。
5. 本软件按现状提供，不作任何明示或默示的保证。具体条款见 [LICENSE](LICENSE)，第三方组件及其许可见 [NOTICE](NOTICE) 和 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt)。

## 源码与发行

[源码仓](https://github.com/neuron-future/seenzus-gateway)维护代码、三平台 CI、社区 Issue 和 PR。[发行仓](https://github.com/neuron-future/seenzus-gateway-releases/releases)提供正式安装包和引擎对应源码归档，并通过 GitHub Pages 提供 OTA 清单。请参阅[贡献指南](https://github.com/neuron-future/seenzus-gateway/blob/main/CONTRIBUTING.md)，安全问题请[私下报告](https://github.com/neuron-future/seenzus-gateway/blob/main/SECURITY.md)。

## 许可

本项目以 Apache License 2.0 发布，见 [LICENSE](LICENSE)。它使用了其他开源项目的成果，归属、许可全文和对应源码的获取方式见 [NOTICE](NOTICE) 和 [THIRD_PARTY_NOTICES](THIRD_PARTY_NOTICES.txt)。本项目与这些上游项目没有隶属关系，也未获得其背书。你另行接入的第三方集成适用各自的许可。
