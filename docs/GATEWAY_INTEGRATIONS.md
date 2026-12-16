# 网关集成接入

seenzus-gateway 在官方环境完成云端配对且使用带认证的 MQTT TLS 或安全 WebSocket 时，才通告 `capabilities.integration_pairing`。绑定必须包含世界、来源和桥接 ID。普通设备控制仍使用原有目录和白名单。局域网授权见 [V2 局域网直连](GATEWAY_LAN.md)。

## 传输边界

seenzus 的服务端在请求前后核对来源管理权限。Broker ACL 必须限制命令发布者为受信任的服务端，限制结果订阅者，禁止保留命令及记录负载。网关拒绝收到的 retained 命令。命令主题 `command/{msgId}` 与 JSON 的 `msgId` 须一致，响应发往 `result/{msgId}`。版本及更新信息随在线心跳发送。以下路径位于 `/api/seenzus/{v2Namespace}/` 下，body 都需要服务端给出的 64 位小写十六进制 `owner`，表示账号、用户、来源和会话的组合。该摘要只用于会话归属，不能替代 Broker ACL。

| 方法与路径 | 其他参数 | 结果 |
| --- | --- | --- |
| GET integrations | 无 | groups、companions |
| GET integrations/search | query | 最多 40 个 domain、name，可带 note |
| POST auth/start | domain | 只启动本地目录内的集成 |
| GET auth/status | 无 | 当前会话或 null |
| POST auth/submit | sessionId、revision、stepId、data | 许可、区域、凭据或家庭选择 |
| POST auth/callback | sessionId、revision、stepId、data | 仅接收该次登录的 code 和 state |

每个 owner 在该次绑定中最多有一个活动会话，有效期十分钟。每个提交必须匹配当前步骤，成功后版本递增。客户端在 waiting 时可订阅不保留的 `state/auth_session_changed` 空对象并重新查询。此事件不含输入、身份和授权地址。内存重放保护只保存短期消息 ID，重启后旧会话失效。协议未提供跨重启的 start 时效证明，服务端须禁用过期命令重发。已提交的安装可能需要重启引擎。服务端事后复核不能回滚已执行的操作。

社区集成安装复用本机许可预览和固定提交、许可摘要的确认流程。需要回调的登录在确认许可并选择区域后继续，回调由现有窗口校验并仅转发给本机引擎，无需在局域网开回调端口。完成后触发设备池刷新和目录同步。OAuth 链接以及账号输入仅供授权界面使用，不能写入聊天、审计详情或日志。

当前版本暂不提供的集成不会出现在搜索结果里，`note` 给出说明。对它发起 start 会得到 `failed` 会话，`code` 为 `unsupported_step`，`detail` 为“当前版本暂不提供此集成。”。`code` 取自固定集合，客户端应优先显示 `detail`。远程命令不能改变这项设置，见 [架构说明](ARCHITECTURE.md#暂缓提供的集成)。

上游当前只提供 domain 级的 start，没有用于选择已有账号的 entry ID 或专门的 reauth 指令。重新授权已有账号仍需通过本地界面完成。这里不提供任意仓库安装、移除、服务管理或任意引擎请求。不在契约内的表单会终止远端流程。

路径中的 `{v2Namespace}` 指 `internal/connector/seenzus/gateway.go` 定义的固定四字节 ASCII 标识（十六进制 6d 6f 74 65），与配对 URI 的 scheme 相同。
