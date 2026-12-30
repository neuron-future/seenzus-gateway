# 社区集成镜像与首次安装

## 受信任的目录

网关离线搜索内置索引和数据根目录的 `catalog.json`。镜像管理员应先独立核对 GitHub 仓库、提交和许可证，从可信渠道获取该提交的原始 codeload ZIP，审查内容后计算整个 ZIP 的 SHA-256，再通过受控配置渠道分发目录。下载端不会相信镜像自行返回的摘要。掌握目录写权限的人可以选择要执行的代码，请保护目录和备份。

以下均为占位值。一个域对应一个当前版本。发布新版本时同时更换 `version` 和 `archive_sha256`，保留旧清单供核对。已有安装不能原地覆盖。

```json
{
  "integrations": [{
    "domain": "fixture_light",
    "name": "Fixture Light",
    "repository": "https://github.com/example/fixture",
    "version": "0123456789abcdef0123456789abcdef01234567",
    "archive_sha256": "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
    "license": "Review upstream LICENSE",
    "noncommercial": true
  }]
}
```

- 配置 `archive_sha256` 时，必须填写 64 位小写十六进制摘要和完整的 40 位提交。不能用请求覆盖此域的仓库或提交。镜像按原始字节保存 ZIP，重新压缩、修改文件顺序或重新生成归档都可能改变摘要。遇到变化应重新审查，不能自动更新摘要。
- 旧目录、未锁包的内置社区条目和自定义 `--repository https://github.com/owner/repo --ref <ref>` 仍可直连 GitHub。首次预览只信任官方 HTTPS 响应，确认时重验整个预览包。这种模式标为 `github-preview`，没有独立的发布方校验。需要独立信任锚时，使用锁包目录和仅镜像模式。可用的 HEAD 条目须用可信目录覆盖后才会走镜像。
- 内置域、`seenzus_bridge`、`seenzus_loader` 保留。安装只解压目标集成，保留许可证原文、单独的许可证摘要与非商用提示。暂缓提供的集成不会因自管目录、镜像或离线恢复而开放。已有账号仍可控制、重新授权或移除，移除后暂不能重新接入。网关不分发第三方集成，镜像运营方还需单独确认再分发许可。

## 米家（Xiaomi Home）

标准版可搜索 `米家`、`小米`、`Mi Home` 或 `xiaomi_home`。仓库和安装包不包含小米组件。首次接入时，网关从 GitHub 读取并校验[固定版本的许可](https://github.com/XiaoMi/ha_xiaomi_home/blob/75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md)。请本人阅读原文，确认非商业用途等限制后再继续。选择地区并登录后，请确认要接入的家庭。自动回调不可用时，将浏览器中的回调地址粘贴到原网关授权页，勿发到聊天或日志中。

只有确认提交、许可及归档摘要后，网关才从 GitHub 下载该提交的 ZIP，校验归档、许可和配置流，通过受管引擎激活。此域不使用下表中的镜像，也不接受其他仓库、提交或归档摘要。首次安装还可能需要联网获取 Python 依赖。待激活时须保留原批准收据和完整目录，不能用旧版离线 ZIP 代替。新增连接会复核已安装文件。原有账号可继续使用、重新授权或移除。`xiaomi_miio` 仍限制新增，小米品牌图标保持隐藏。

## 下载源与确认

在守护进程环境中设置 `SEENZUS_GATEWAY_COMMUNITY_SOURCES`。独立 Compose 的 `compose.full.yml` 也把该变量传给控制面。运行中的守护进程不会继承其他终端刚设置的环境变量。

| 值 | 行为 |
| --- | --- |
| 未设置、空值或 `github` | 官方 GitHub，非提交引用通过 Git Smart HTTP 解析 |
| `https://mirror.example.invalid/community,github` | 锁包条目优先镜像，可用性故障时再尝试 GitHub。无锁包的条目只用 GitHub |
| `https://mirror.example.invalid/community` | 只用该镜像，无锁包则在联网前拒绝 |

最多四个逗号分隔的来源，按顺序尝试。自建镜像和显式配置的其他服务使用相同契约，必须支持 `GET <base>/<owner>/<repo>/zip/<commit>`，以 HTTP 200 直接返回原始 ZIP。只接受无凭据、查询参数和片段的 HTTPS 基址。不要在路径里放秘密。仓库名和提交会发往选定的服务。

连接失败、收到响应头前超时、404、408、429 和 5xx 可尝试下一来源。禁止重定向。收到 200 后，HTML、读包中断、包超过 64 MiB、摘要不符、ZIP 路径或提交非法等都会停止安装。单次请求上限 90 秒，引用解析上限 25 秒。解压目标上限 192 MiB，仓库最多 30000 项。

```sh
seenzus-gateway integration install fixture_light --dry-run --json
seenzus-gateway integration install fixture_light
```

命令行会显示预览来源、包摘要及原始条款。确认时再次下载并验证提交、整包和许可证。HTTP 客户端需遵循[确认协议](CONTROL_API.md)。安装记录位于 `engine/custom_components/<domain>/.seenzus-gateway-install.json`。其中 `download_source` 为 `github` 或 `mirror-序号-指纹`，指纹取去尾斜杠的 HTTPS 基址 SHA-256 前 12 位。记录的 `integrity` 为 `catalog` 或 `github-preview`。镜像和官方源使用同一可信摘要。

## 何时重启

新建的受管配置随 Go 程序安装 `seenzus_loader`。它只向 HA 管理员提供按域重扫的 WebSocket 命令。新域声明 `config_flow` 时，网关在原子发布后刷新 Python 导入缓存，核对包路径，重扫自定义集成及该域翻译。引擎按正常流程处理声明依赖，导入配置表单并核对注册。网关还用 `GET /api/config/config_entries/flow_handlers` 核实可见性。不会为探测额外创建配置流。导入通过仍不保证后续表单处理或云端登录成功。

没有配置流、已加载、有旧配置条目、缺少辅助组件、探测失败或恢复 pending 均走受控引擎重启，等待重新连接和设备池同步。声明配置流的包重启后再次核对文件、导入和可见性。若 `verify_flow` 不可用、导入失败或表单不可见，网关会报告未激活并保留安装记录和 pending 标记。修复辅助组件或依赖后，重新安装同版本即可重试。已激活的相同版本不会再次激活，不同版本和非托管目录拒绝覆盖。

准备受管引擎配置或为激活重启引擎时，网关会更新与官方旧版完全匹配的 `seenzus_loader` 脚本，保留既有 `engine/configuration.yaml`。如有额外文件或本地修改，网关不会覆盖。缺少辅助组件的实例可在获准的维护窗口由有开发仓权限的管理员核对同版本源码，将 `internal/engine/seenzus_loader` 下的两个文件放入空的 `engine/custom_components/seenzus_loader/`，在 YAML 顶层添加 `seenzus_loader:` 并重启一次。避免覆盖同名内容。外部引擎仍由其管理员控制重启，网关不接管其生命周期。

实现参考 HA Core [2026.12.1](https://github.com/home-assistant/core/blob/2026.12.1/homeassistant/components/marketplace/repositories/integration.py) 和 [2026.12.2](https://github.com/home-assistant/core/blob/2026.12.2/homeassistant/components/marketplace/repositories/integration.py) 的 Marketplace。重扫依赖进程内 Python 接口，升级引擎时需重新验证。可从仓库根目录执行以下隔离夹具，使用本地引擎、临时目录和合成域。

```sh
docker run --rm --pull never --network none --read-only --tmpfs /tmp \
  --mount "type=bind,src=$PWD/internal/engine/seenzus_loader,dst=/loader,readonly" \
  --mount "type=bind,src=$PWD/engine/verify_discovery.py,dst=/check.py,readonly" \
  --entrypoint python seenzus-gateway-engine:2026.12.2 /check.py
```

运行 `python -B scripts/check_midea_engine.py seenzus-gateway-engine:2026.12.2` 可复现 Linux CI 的美的门禁。脚本在宿主机下载并校验审核版 ZIP 与声明依赖 `lupa` 的测试轮子，在只读、断网的非特权容器内测试空配置、首次安装和真实登录表单。目录包和测试轮子都不随镜像分发。未声明的 `aiofiles` 和 `Crypto` 分别由镜像中的 `aiofiles` 和 `pycryptodome` 提供。测试不提交账号或接触设备。

## 待激活安装的离线恢复

受管安装从已核验的 ZIP 计算文件树摘要，将它和目标目录身份保存在控制面 `private/community-<domain>.json`。该文件在引擎挂载范围外，请随数据根保护和备份。摘要覆盖精确相对路径、目录、每个普通文件的全部字节、原始安装记录、许可证副本和空标记。链接、特殊文件、额外文件或目录、缺失和内容变化都会阻止激活。目录身份按卷和文件 ID 或设备和 inode 核对。

正常重试只需对该域重新预览和确认。即使目录已发布下一版，也按原安装记录的仓库、实际提交和整包摘要恢复。不要指定新版本或移动标签。若同一提交的目录摘要与原审批冲突，先核实并纠正可信清单。`pending_integrity_failed` 会保留待激活状态，不能用手工清除标记来跳过检查。

旧版本缺少控制面收据时会提示 `pending_package_required`。在维护窗口按以下步骤离线核对，适用于已有整包摘要但没有文件树收据的旧记录。

1. 备份数据根。管理员独立确认原域、仓库、40 位提交和原始 ZIP 的可信 SHA-256。在 `catalog.json` 为该域提供这些值。即使目录已更新，也要暂时选回原提交。不得从待恢复目录反推摘要或重新打包。
2. 把独立取得的原始 ZIP 放在受保护的 `private/community-<domain>.zip`。保留原安装目录、记录和标记。若由备份恢复导致目录 ID 改变，先核实原因，经确认将旧控制面收据单独归档，再走此流程。损坏或不匹配的收据不会触发自动降级。
3. 重新运行该域的预览和安装。网关在预览和确认时分别核对 ZIP、许可证、提交和完整本地树，来源标为 `offline`，要求重新确认整包摘要。成功后可恢复后续目录版本并将临时 ZIP 归档。无法取得可信原包或本地内容不一致时，保持停用并从可信备份恢复后再核对。

此校验只针对网关发起的安装激活，不负责阻止外部进程直接启动 HA 或并发改写挂载目录。维护时须限制数据根写权限，避免同步工具在激活期间修改文件。

## Python 依赖

受管启动可设置 `SEENZUS_GATEWAY_UV_INDEX_URL=https://packages.example.invalid/simple`。Go 在 Compose 的 up 和 run 中把它作为 `UV_INDEX_URL` 传入，优先于继承值。自行运行 Compose 时直接设置 `UV_INDEX_URL`。默认仍为 `https://pypi.org/simple`。选用经审核、无凭据的国内 HTTPS 索引，在下次创建或重建容器时生效。只切换索引，不增加备用索引、跳过 TLS 或改变上游依赖约束和现有包校验。社区 ZIP 的摘要不覆盖 Python 依赖。
