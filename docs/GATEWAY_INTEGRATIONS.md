# 网关集成接入

seenzus-gateway 在官方环境或本机明确授信的具名自定义环境完成云端配对且使用带认证的 MQTT TLS 或安全 WebSocket 时，才同时通告 `capabilities.integration_pairing`、`capabilities.integration_pairing_language` 和 `capabilities.integration_pairing_cancel`。绑定必须包含空间、来源和桥接 ID。管理接口不可用、绑定待提交或环境未授信（包括通用 `custom`）时，三项均省略。设备控制使用已绑定的设备目录和[设备服务表](ARCHITECTURE.md#设备控制权限)。局域网授权见 [V2 局域网直连](GATEWAY_LAN.md)。

## 传输边界

seenzus 的服务端在请求前后核对来源管理权限。Broker ACL 必须限制命令发布者为受信任的服务端，限制结果订阅者，禁止保留命令及记录负载。网关拒绝收到的 retained 命令。命令主题 `command/{msgId}` 与 JSON 的 `msgId` 须一致，响应发往 `result/{msgId}`。版本及更新信息随在线心跳发送。以下路径位于 `/api/seenzus/{v2Namespace}/` 下，body 都需要服务端给出的 64 位小写十六进制 `owner`，表示账号、用户、来源和会话的组合。该摘要只用于会话归属，不能替代 Broker ACL。

| 方法与路径 | 其他参数 | 结果 |
| --- | --- | --- |
| GET integrations | 无 | groups、companions |
| GET integrations/search | query | 最多 40 个 domain、name，可带 note |
| POST auth/start | domain、可选 language | 只启动本地目录内的集成 |
| GET auth/status | 无 | 当前会话或 null |
| POST auth/cancel | 可选 sessionId | 取消活动会话或移除残留卡片，返回 `{"cancelled":true}` 或 `{"cancelled":false}` |
| POST auth/submit | sessionId、revision、stepId、data | 许可、区域、凭据或空间选择 |
| POST auth/callback | sessionId、revision、stepId、data | 仅接收该次登录的 code 和 state |

仅当网关通告 `capabilities.integration_pairing_language=true` 时，服务端才可在 `POST auth/start` 的 `owner`、`domain` 之外传入 `language`。仅接受字符串 `"zh-Hans"` 或 `"en"`，不裁剪空白。非法值或额外字段返回 400。省略时沿用网关默认语言。相同 owner 和 domain 重复启动会返回现有活动会话快照，语言保持不变。会话语言用于许可提示、地区列表和集成语言，原始许可正文和审批摘要保持不变。

每个 owner 在该次绑定中最多有一个活动会话，有效期十分钟。此时启动另一集成返回 409，结果顶层的 `error` 固定为 `authorization_conflict`。每个提交必须匹配当前步骤，成功后版本递增。客户端在 waiting 时可订阅不保留的 `state/auth_session_changed` 空对象并重新查询。此事件不含输入、身份和授权地址。内存重放保护只保存短期消息 ID，重启后旧会话失效。协议未提供跨重启的 start 时效证明，服务端须禁用过期命令重发。已提交的安装可能需要重启引擎。服务端事后复核不能回滚已执行的操作。

仅当网关通告 `integration_pairing_cancel=true` 时调用 `POST auth/cancel`。建议回传当前卡片的 `sessionId`（1–128 个 ASCII 字母、数字、下划线或连字符），以免取消后续会话。省略时作用于当前绑定下该 owner 的会话。重复字段、额外字段和非法值返回 400，重复消息 ID 返回 409。匹配活动会话时返回 200 和 `cancelled=true`，匹配已过期、done 或 failed 的卡片时移除卡片并返回 200 和 `cancelled=false`。两种情况都通知变更，状态立即变为 null，允许启动其他集成。不存在会话或 ID 不匹配时返回 200 和 `cancelled=false`，不修改状态或通知。取消不会卸载已经发布的集成。

社区集成安装复用本机许可预览和固定提交、许可摘要的确认流程。默认目录包含 [Midea Auto Cloud](https://github.com/sususweet/midea_auto_cloud)（`midea_auto_cloud`，Apache-2.0），可搜索“美的”或“midea”。首次安装需在 license 步骤提交 `{"accepted":true}`，激活后按引擎返回的表单继续。需要回调的登录在确认许可并选择区域后继续，回调由现有窗口校验并仅转发给本机引擎，无需在局域网开回调端口。完成后触发设备池刷新和目录同步。OAuth 链接以及账号输入仅供授权界面使用，不能写入聊天、审计详情或日志。

当前版本暂不提供的集成不会出现在搜索结果里，`note` 给出说明。对它发起 start 会得到 `failed` 会话，`code` 为 `unsupported_step`，`detail` 为“当前版本暂不提供此集成。”。`code` 取自固定集合，客户端应优先显示 `detail`。远程命令不能改变这项设置，见 [架构说明](ARCHITECTURE.md#暂缓提供的集成)。

上游当前只提供 domain 级的 start，没有用于选择已有账号的 entry ID 或专门的 reauth 指令。重新授权已有账号仍需通过本地界面完成。这里不提供任意仓库安装、移除、服务管理或任意引擎请求。不在契约内的表单会终止远端流程。

## 本人操作标记

旧版信封或局域网票据可保留 `initiator: "user_direct"` 以兼容历史客户端。它不改变设备权限。AI、Chat 和自动化调用无需此标记，网关不会因缺失标记、设备类型或动作返回 `manual_action_required`。不要把身份字段写入服务参数、管理消息或局域网控制请求。

已授权的 MQTT 命令使用 `POST /api/services/{domain}/{service}`。`GET /api/services` 给出网关支持的设备服务。调用先核对原绑定和设备池中的实体，再检查服务参数。单个 `entity_id` 或最多 64 项同域 ID 数组均可。重复字段、额外选择器、未经注册的实体和任意管理路径不能作为设备命令执行。详见[设备控制权限](ARCHITECTURE.md#设备控制权限)。

例如请求空调制冷 17 度，可以一次下发温度和模式，网关回读两项后确认。

```json
{"msgId":"example-1","method":"POST","path":"/api/services/climate/set_temperature","operationKey":"example-1","body":{"entity_id":"climate.room","temperature":17,"hvac_mode":"cool"}}
```

同样的调用方式适用于 `lock.unlock`、`number.set_value`、`select.select_next`、`vacuum.start`、`button.press`、`water_heater.set_temperature`、`valve.open_valve`、`alarm_control_panel.alarm_disarm` 等设备服务。仍须满足设备和引擎自己的权限与参数要求。场景、脚本和辅助实体只支持设备池内可直接寻址的目标。脚本仅能开、关或切换，不接受动态服务名、脚本内容或变量。

[局域网直连](GATEWAY_LAN.md) 仍使用短期授权票据，每次只执行一个有明确映射的无参数开关动作。需要参数或其他服务时使用 MQTT 设备命令。请求结果未知时，先核对状态和原回执，不自动重发，也不切换通道补发。

路径中的 `{v2Namespace}` 指 `internal/connector/seenzus/gateway.go` 定义的固定四字节 ASCII 标识（十六进制 6d 6f 74 65），与配对 URI 的 scheme 相同。
