# seenzus V2 局域网直连

原生 App 和 seenzus-gateway 在同一局域网时，已绑定的网关可直接响应诊断和少数快捷控制。配对、集成授权、需要参数或确认的指令仍走云端。发现不需要手填地址或扫描网段。

## 发现与授权

只有官方环境完成 `web_pair` 且使用 `mqtts` 或 `wss` 的绑定才启动服务。seenzus-gateway 选择一块可用的私网 IPv4 网卡，监听该地址的 TCP 45827。监听成功后，在线心跳携带 `capabilities.lan_v2`、`mqttTls` 和 `lanAddress`，并依赖集成管理能力 `capabilities.integration_pairing`。每 10 秒复查地址及监听状态，变更随下一次心跳生效。仓库提供的 Linux 宿主网络 Compose 显式声明 `SEENZUS_GATEWAY_HOST_NETWORK=1`。普通桥接容器及 WSL 不启用。端口占用、地址不符合条件或 App 无法握手时，云端路径仍可用。

seenzus 核对当前空间、来源和用户权限，经桥接指令 `POST /api/seenzus/{v2Namespace}/lan/grant` 下发短期授权。网关只回传匹配的 `grantId`。每份授权最多 1024 个目标，签发时间为 Unix 毫秒，允许 5 秒时钟差，有效期最多 120 秒。授权同时受绝对过期时间和本地单调时钟限制。断外网时只接受未过期的授权，云端权限变更最多延迟该窗口生效。重复下发不续期。解绑、换绑和重启均清空内存授权。

## 访问与操作历史

每条 TCP 短连接承载一个以 LF 结束的 SZL2 帧。AES-256-GCM 认证头部与载荷，请求和响应使用不同的 IV 最高位。重复 IV 或认证失败时断开连接。`hello` 返回来源、桥接标识和 5 秒内有效的一次性挑战。

- `info` 只返回集成分组及配套服务摘要。
- `control` 必须匹配已授权的设备、控制项和服务。只允许灯、开关、风扇的无参数开与关。实体由网关侧授权决定，设备池在执行时再次检查实体身份和控制权限。只有实际读回目标状态才返回 `confirmed`。普通的灯、插座和风扇不受高风险限制影响。每次只控制一个目标。受限动作要求整份授权只有一个目标，且对应票据带有[本人操作标记](GATEWAY_INTEGRATIONS.md#本人操作标记)。多目标授权仍可用于普通控制。受限动作不符合条件时返回 `{"outcome":"rejected","error":"manual_action_required","message":"这个操作请在设备上或原来的 App 里完成。"}`。
- 设备可能已经执行、但没有可靠结果时，网关关闭连接。App 会提示结果未知，避免通过云端再执行一次。

每次控制按 `operationId` 去重。网关把已知结果及对应的原始签名票据经同一桥的 `state/lan_control` 以 QoS 1 非保留消息上报。收到 `POST /api/seenzus/{v2Namespace}/lan/receipt/ack` 的匹配确认后才结束重试。补发间隔由 1 秒翻倍至最多 1 分钟，补报期限为 24 小时。回执队列只在内存中保存，最多 1024 项，满时停止接纳新写入。解绑、换绑或进程重启会丢弃尚未确认的回执。授权来自已认证的云端通道。网关只读取该授权中与目标匹配的票据，签名由云端核验。App 不能自行提交票据来取得控制权。

## 隔离验证

在独立临时副本和独立用户数据目录中执行，测试通过合成绑定、模拟设备池和临时回环端口覆盖加密报文、并发重放、越权、过期、操作去重与补报确认。无需真实 Broker、App 或设备。

```sh
go test -p 2 ./internal/connector/seenzus -run '^TestLocal(Exchange|AtomicReplay|LimitedActions|GrantScope|Receipts|RejectUntrusted|StrictWire|TicketScope)$'
```

路径中的 `{v2Namespace}` 指 `internal/connector/seenzus/gateway.go` 定义的固定四字节 ASCII 标识（十六进制 6d 6f 74 65），与配对 URI 的 scheme 相同。
