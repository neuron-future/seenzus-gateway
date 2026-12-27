# 黑豹 X2 首位内部试用验收表

2026-12-25 核对 [#29](https://github.com/neuron-future/seenzus-gateway/issues/29)。**暂不放行**。本轮基线为 Gateway main `23f7227`（源码 0.3.3，目标 HA 2026.12.2），仅有本机隔离证据。公开版 [v0.3.2](https://github.com/neuron-future/seenzus-gateway-releases/releases/tag/v0.3.2) 与本批候选分开记录。下表责任角色供分工，验收前填写具体人。

每次复测另记日期、验收人、板型和架构、环境、网络、Gateway 提交及实际版本、包与镜像摘要、HA 运行版本、服务端提交、App 构建号、耗时、结果、脱敏证据链接及遗留项。当前实际交付版本、真机结果和录屏均待填。账号、设备标识、票据、二维码及家庭信息不入表。

| 项目 / 建议责任人 | 已核证据 | 未验证、阻塞与恢复 |
| --- | --- | --- |
| 1 米家 · 集成与许可负责人 | #1、#9 限制保留。TestDeferredIntegrations、TestDeferredIntegrationSurfaces、TestDeferredIntegrationRemote 覆盖默认拒绝与隔离测试开关。见下文。 | 新接入方案、授权范围、全依赖及真机闭环未确认。若首户必需则阻塞。维持默认限制，保留存量授权。 |
| 2 离线件 · 交付 | [手册](PANTHER_X2.md)与 [传输测试](../scripts/test_panther_transfer.py) 同批四件通过，分别缺件或错批均拒绝。 | 模拟引擎、程序与清单内容。实物须独立核对可信构建记录和四项摘要。任一异常停止，在新目录重传完整同批文件。 |
| 3 整理 · Seenzus 客户端与服务端 | #2901 已合，关联 #2790、#1616。TestTrialEmptyCatalog 区分旧目录撤销与空结果。 | 联验绑定、授权、同步、整理四步。0 台或等待时给检查和重试入口，禁止触发整理。正数只跑一次，核对命名、归属和确认。失败保留绑定并重新刷新。 |
| 4 配对 · App、网关与服务端 | [TestTrialPairingEntries](../internal/connector/seenzus/trial_pair_test.go) 模拟 Web、MCP、机身三个入口到待提交，拒绝会话错配。另测浏览器隔离、MCP 权限、标签协议。 | 按[配对卡](X2_PAIRING.md)在独立干净场景逐项验本人授权、唯一 Source、手机异网、断网恢复、重启及冷启。冲突先停，核对原绑定，取消过期邀请后重试。BLE 另验。 |
| 5 版本 · 发布与镜像负责人 | #10、#11、#26 已合。#27 对应 #28 仍开放。历史 R5 引擎身份冲突，撤回同一归档已通过安装和冷启的结论，见下文。 | 等 #28 原执行者提供 amd64/arm64 分发元数据、uv 目标、入口、摘要和层校验。另验 ARM64 离线首启、冷启、签发、包来源及三端兼容。换包前备份、预演，失败经授权恢复匹配旧包、引擎与数据，保留绑定。 |
| 6 规模 · 网关与 Broker 负责人 | #16、#18 已合。TestTrialCatalogRecovery 两次各 14 台、538 实体，虚拟时钟目录 0 秒、末状态 3.3 秒，心跳及关联回执通过。 | 模拟丢失心跳确认后关闭，显式重建会话。真实重拨、吞吐、WSS、云端操作目录及首户规模未测。联验 Seenzus #2803/#2805。异常暂停控制，恢复网络并对账。 |
| 7 恢复 · 两端接入负责人 | #9、Seenzus #2805/#2900 已合。取消通知、模拟安装中取消、本地退役恢复及旧绑定确认隔离通过。TestTrialRetireAndRebind 直接写入同桥新记录，旧确认遭拒且新记录不变。 | #4/#5、Seenzus #2248 仍需联验过期、正常解绑、重复配对、远端移除、换账号、撤权、实际重绑、Source 重建及目录和状态恢复。先核实旧授权与清理状态，再按产品流程恢复。美的若纳入，等 #21/#22、#23/#24 表单及零字段确认。 |
| 8 权限 · 安全策略与 App 负责人 | #9 已有保护。TestInitiator、TestSinglePress 系列和 TestLightEffectReadback 通过。 | Seenzus #2809 仍开放。先验网关拒绝策略，再验签发方和客户端单次点按。旧客户端不给例外。失败停用受限操作入口，保留拒绝策略。 |
| 9 国内可达性 · 现场交付 | 本轮没有国内无代理证据。 | 无代理家庭网络分别验 DNS、TLS、目标 Broker、下载、集成依赖、授权和同步，再用手机移动网络扫码和远程访问。失败记录阶段与错误码，恢复后重试。离线包仅能替代已验证的交付部分。 |

## 第 5 项阻塞 · 历史 R5 引擎身份

仅核对 Item 27/64 的 Linux ARM64 批次 `f5f327e3f4111a4f4169a798e4fba17ae3bbb7e8`。历史交付目录 `output/m4/panther-x2-64r5` 的外层清单 SHA-256 为 `d67559e34b4064cb4e340c582d299476b983e897fa7c7aafd30d49ab5345f8ef`，与 `output/panther-x2-27/clean64/dry.sh:14` 对应。四件复算相符，内外清单中的引擎归档 SHA-256 均为 `63d7c264e69a6ce64d7e41a00371ef6046b5cc0bc09a81ecc0790bfe7a615718`。

- 归档内原始 Docker 配置字节实算 ID 为 `sha256:975d7526dd723ba47130eff56994d053fad1a8cd9b561c2bd3046dfb2e9678e0`，与配置文件名、暂存标签对应，唯一层符合配置声明的 DiffID。
- 历史记录 `clean64/install.sh:22` 查询正式标签的镜像 `.Id`，`clean64/install.log:21` 与 `cold-reboot-verify.md:67` 的容器镜像字段均为 `sha256:0f10c13eda0424aa11ca194aea08bbadef6dea66e0969df665e73182c93cc56b`。两次现场记录相符，与归档配置 ID 不同。容器 ID、归档摘要、层摘要均不能替代镜像 ID。

R5 安装脚本第 147–179 行检查配置命名、导入层及正式标签与暂存镜像 ID 的一致性，未直接比较导入后的 ID 与原始配置摘要。现有记录无法解释差异。请原执行者补齐现场实际导入文件摘要、Docker 版本与存储后端、同次导入的配置及暂存和正式标签 ID、安装及冷启容器 `.Image` 的对应关系。缺证时以新冻结批次重新验收。保留历史运行观察，不据此认定机器异常。

## 米家方案待确认

建议先评估已有 `xiaomi_home` 适配的专用内测版本，限无历史条目的测试机。先由许可负责人核对[小米协议](https://github.com/XiaoMi/ha_xiaomi_home/blob/75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md)对非商业 Home Assistant 使用及其他软件、云接口的限制。内部免费试用和本人登录都不足以确认许可。公开版拒绝两个域的新接入，保留既有条目管理。仅在获准的 `xiaomi_home_trial` 构建中，由管理员设置 `SEENZUS_GATEWAY_XIAOMI_HOME_TRIAL=noncommercial:<install_id>`，要求本机生成的完整安装 ID，旧字段 `offer_deferred_integrations` 必须关闭。只允许 `xiaomi_home` 的固定官方提交、归档和许可摘要，忽略社区镜像。官方来源不可达时停止安装。

安装及续跑期间须独占 HA 写入。先结束其他配网流程，禁止通过 HA 自身界面、自动化或其他客户端并发添加条目。网关在安装入口、发布、激活及发现或重启前复查条目，无法与外部 HA 写入构成原子事务。发现小米条目或读失败时停止，发布后的待激活目录保留。排查冲突并恢复独占后再按原审批重试。

备选 [Xiaomi Miot Auto v1.1.6](https://github.com/al-one/hass-xiaomi-miot/tree/18e4a8e2a9639f341d624076f808f148e2aa71d6) 使用独立域 `xiaomi_miot`。上游仓库标注 Apache-2.0。[manifest](https://github.com/al-one/hass-xiaomi-miot/blob/18e4a8e2a9639f341d624076f808f148e2aa71d6/custom_components/xiaomi_miot/manifest.json) 要求 http、intent、persistent_notification、ffmpeg。按最低声明版本核查 [construct 2.10.68](https://pypi.org/project/construct/2.10.68/) MIT、[python-miio 0.5.12](https://pypi.org/project/python-miio/0.5.12/) GPL-3.0-only、[micloud 0.5](https://pypi.org/project/micloud/0.5/) MIT。实际解析版本和再分发义务需单独审查。[云端实现](https://github.com/al-one/hass-xiaomi-miot/blob/18e4a8e2a9639f341d624076f808f148e2aa71d6/custom_components/xiaomi_miot/core/xiaomi_cloud.py) 涉及小米账号、home/device_list、miotspec/prop/get、prop/set 和 action，仍缺本产品使用这些接口的授权依据。

离线比对 Python 3.14 和 [引擎约束](../engine/constraints-2026.12.2.txt)，上述最低版本与可匹配的一层声明未见冲突。android_backup、appdirs、click、croniter、defusedxml、netifaces、tqdm 缺对应锁定值。未安装或执行上游代码。若改选此方案，先补独立域的默认限制和授权表单适配，再隔离解析完整依赖树、核对许可、双架构轮子及离线加载。不得沿用官方集成的回调假设。

任一路线均须先获方案确认，再用专用测试环境验证搜索、本人授权、取消和重试、家庭选择、发现、状态、普通灯控制与回读。存量条目另验控制和重新授权，不清空用户环境。失败时撤回新增入口，保留既有绑定并复核授权状态。

## 跨仓核对

- Web 动态邀请与 Agent 默认 relay 进入 `direct`，机身经 `setupWindow.provision` 携带 claimHash。对照 [exchange](../internal/connector/seenzus/commit.go) 和 [bindingFromPair](../internal/connector/seenzus/pairing.go)，同一测试上下文按 environment、worldId、sourceId、bridgeId 比对。sessionId 只关联当次请求。待提交期间不能算在线。服务端另核用户、Site、活动 Source 唯一性与重试幂等。模拟输入相同无法证明云端去重。
- [目录](../internal/connector/seenzus/sync.go)未就绪会清除 retained 消息。零字节、未收到、过期缓存或单独的 synced=0 均不能判定有效空。按当前绑定及连接周期核对 bridgeId、eventId、ts，主动刷新还要匹配 correlationMsgId。完整空要求 isComplete=true、devices=[]、deviceCount=entityCount=0。断线后先标旧缓存待更新，不用旧数据触发整理。
- [MQTT](../internal/connector/seenzus/command.go) 的 initiator=user_direct 与 method、path 同层，由可信服务签发。[LAN](../internal/connector/seenzus/local_grant.go) 标记在目标 ticket 的 payload 中。信任来自已认证的 grant，签发方负责验签，网关核对账号、用户、Source、桥、实体、服务和时效，要求单目标授权。两者均须正式环境、完整有效 web_pair、mqtts/wss，不能有待提交或退役状态。自定义管理环境、嵌套参数、含糊目标和 AI 均不能取得本人例外。收到 manual_action_required 时停止，不重试、不报成功。

## 演示脚本（待真机录制）

三段分别录制动态码、Agent 私密邀请、手机移动网络扫机身码。镜头跳过凭据、扫码内容和登录页，只展示脱敏入口、本人确认、唯一数据源在线、第三方授权、等待与空结果、同步正数、整理、普通灯控制和回读。补录取消重试、断网重连和冷启动恢复。逐段核对实际版本与证据后才可交付。
