# 网关集成接入

seenzus-gateway 在官方环境或本机明确授信的具名自定义环境完成云端配对且使用带认证的 MQTT TLS 或安全 WebSocket 时，才同时通告 `capabilities.integration_pairing`、`capabilities.integration_pairing_language` 和 `capabilities.integration_pairing_cancel`。绑定必须包含空间、来源和桥接 ID。管理接口不可用、绑定待提交或环境未授信（包括通用 `custom`）时，三项均省略。普通设备控制仍使用原有目录和白名单。局域网授权见 [V2 局域网直连](GATEWAY_LAN.md)。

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

仅当网关通告 `capabilities.integration_pairing_language=true` 时，服务端才可在 `POST auth/start` 的 `owner`、`domain` 之外传入 `language`。仅接受字符串 `"zh-Hans"` 或 `"en"`，不裁剪空白。非法值或额外字段返回 400。省略时沿用网关默认语言。相同 owner 和 domain 重复启动会返回现有活动会话快照，语言保持不变。会话语言用于许可提示、地区列表和小米集成语言，原始许可正文和审批摘要保持不变。

每个 owner 在该次绑定中最多有一个活动会话，有效期十分钟。此时启动另一集成返回 409，结果顶层的 `error` 固定为 `authorization_conflict`。每个提交必须匹配当前步骤，成功后版本递增。客户端在 waiting 时可订阅不保留的 `state/auth_session_changed` 空对象并重新查询。此事件不含输入、身份和授权地址。内存重放保护只保存短期消息 ID，重启后旧会话失效。协议未提供跨重启的 start 时效证明，服务端须禁用过期命令重发。已提交的安装可能需要重启引擎。服务端事后复核不能回滚已执行的操作。

仅当网关通告 `integration_pairing_cancel=true` 时调用 `POST auth/cancel`。建议回传当前卡片的 `sessionId`（1–128 个 ASCII 字母、数字、下划线或连字符），以免取消后续会话。省略时作用于当前绑定下该 owner 的会话。重复字段、额外字段和非法值返回 400，重复消息 ID 返回 409。匹配活动会话时返回 200 和 `cancelled=true`，匹配已过期、done 或 failed 的卡片时移除卡片并返回 200 和 `cancelled=false`。两种情况都通知变更，状态立即变为 null，允许启动其他集成。不存在会话或 ID 不匹配时返回 200 和 `cancelled=false`，不修改状态或通知。取消不会卸载已经发布的集成。

社区集成安装复用本机许可预览和固定提交、许可摘要的确认流程。默认目录包含 [Midea Auto Cloud](https://github.com/sususweet/midea_auto_cloud)（`midea_auto_cloud`，Apache-2.0），可搜索“美的”或“midea”。首次安装需在 license 步骤提交 `{"accepted":true}`，激活后按引擎返回的表单继续。需要回调的登录在确认许可并选择区域后继续，回调由现有窗口校验并仅转发给本机引擎，无需在局域网开回调端口。完成后触发设备池刷新和目录同步。OAuth 链接以及账号输入仅供授权界面使用，不能写入聊天、审计详情或日志。

当前版本暂不提供的集成不会出现在搜索结果里，`note` 给出说明。对它发起 start 会得到 `failed` 会话，`code` 为 `unsupported_step`，`detail` 为“当前版本暂不提供此集成。”。`code` 取自固定集合，客户端应优先显示 `detail`。远程命令不能改变这项设置，见 [架构说明](ARCHITECTURE.md#暂缓提供的集成)。

上游当前只提供 domain 级的 start，没有用于选择已有账号的 entry ID 或专门的 reauth 指令。重新授权已有账号仍需通过本地界面完成。这里不提供任意仓库安装、移除、服务管理或任意引擎请求。不在契约内的表单会终止远端流程。

## 本人操作标记

网关默认把远程控制当作 AI 的操作，[高风险操作](ARCHITECTURE.md#高风险操作)一律拦截。只有 seenzus 的服务端标明“用户在 seenzus 界面上亲手点按一台设备上的一个控制项”，才放行这几类动作。

| 项 | 约定 |
| --- | --- |
| 字段 | `initiator` |
| 取值 | 字符串 `"user_direct"`，区分大小写，只有这一个值 |
| 默认 | 字段缺失、值不认识或类型不对，都按 AI 处理 |

**什么时候可以带。** 只有用户亲手点按界面上的控制时才带。对话里的 AI 即使按用户的明确要求去做，也不能带。自动化、联动、定时任务和没有真人点按的接口调用也不能带。服务端不能从已有的用户身份或权限字段推出这个标记，要在处理点按的接口里单独设置。AI 工具的参数里不要出现这个字段。

**位置一，MQTT 设备控制消息。** 放在信封顶层，和 `method`、`path` 并列，只用于 `/api/services/{domain}/{service}`：

```json
{"msgId":"…","method":"POST","path":"/api/services/lock/unlock","operationKey":"…","initiator":"user_direct","body":{"entity_id":"lock.front"}}
```

写在 `body` 里不生效，指令会因参数不符被拒绝。`/api/seenzus/` 下的管理消息字段数量固定，不能加。网关只在官方环境配对、来源完整并使用 `mqtts` 或 `wss` 的绑定上认这个标记，手动填写 Broker 和自定义环境的绑定都不认。即使自定义环境已获得管理权限也不例外。重复字段和 `resident_direct` 也不能证明是本人操作。

**位置二，局域网授权。** 放在每个目标的 `ticket` 载荷里，和 `userId`、`entityId`、`service` 并列。不能加到授权的 body、目标对象或 App 的局域网请求上。只有这份授权只给界面上的手动开关使用时才能带。

**放行范围。** 只接受一个直接目标。MQTT 的 `entity_id` 可以是一个实体 ID 或只有一项的数组。重复 ID 也算多项。局域网授权的 `targets` 必须只有一项，且票据要与目标匹配。网关会核对设备池里的实体和分组信息。多个普通目标仍可一起控制。批量请求里只要有一个受限操作，整批都不执行。动作白名单、设备范围、参数检查和状态回读照旧。

本人标记只在约定的字段范围内生效。MQTT 信封允许上例中的字段及 `correlationId`。局域网票据允许 `accountId`、`userId`、`sourceId`、`bridgeId`、`entityId`、`service`、`issuedAt`、`expiresAt` 和 `initiator`。多出的字段可能代表场景或其他目标，网关按未标记处理。

**云端签发边界。** 场景、组控、自动化和 AI 请求不能带本人标记。拆成多条单目标指令或单目标授权后也不能带。网关只能核对每次收到的指令和授权，无法判断几条独立指令是否来自同一次操作。

**被拦时的回执。** 指令没有发给设备，按未执行处理，不要自动重试。局域网里对应的 `outcome` 是 `rejected`。

```json
{"success":false,"status":403,"error":"manual_action_required","data":{"message":"这个操作请在设备上或原来的 App 里完成。"}}
```

**版本兼容。** 旧网关忽略这个字段，行为不变。新网关遇到不带标记的旧服务端，会把用户在 App 里的开锁和调空调也拦下。所以服务端先加标记，网关再发版。

路径中的 `{v2Namespace}` 指 `internal/connector/seenzus/gateway.go` 定义的固定四字节 ASCII 标识（十六进制 6d 6f 74 65），与配对 URI 的 scheme 相同。
