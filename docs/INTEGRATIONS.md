# 配置集成与伴随服务

守护进程保存配置会话。CLI、脚本和 HTTP 客户端可以中断后用同一个 `flow_id` 续办。下列命令以当前网关为目标。

## 接入一个账号

1. 运行 `seenzus-gateway integration connect <domain> --request-id account-one --json`。为每个新账号指定不同的请求 ID。同一域和请求 ID 对应一次接入。若刚提交时连接中断，先用原请求 ID 核对结果。
2. 收到退出码 3 时检查 `data.type`。`form` 提供当前 `step_id` 和字段名，`menu` 提供可选步骤。带建议值、选项的完整表单保存在网关受限文件 `data.schema_file`。
3. 使用 `seenzus-gateway integration connect <domain> --flow-id <flow_id> --step <step_id> --data-file <private-input.json> --json` 提交当前步骤。输入文件形如 `{"data":{"region":"eu"}}`。菜单使用 `{"data":{"next_step_id":"<option>"}}`。也可用 `--stdin` 提交相同 JSON。
4. 遇到 `external` 时，由网关操作者在本地打开 `data.authorization_file` 中的 URL，完成授权。运行 `seenzus-gateway integration connect <domain> --flow-id <flow_id> --json` 继续。后台步骤自动轮询，超过 30 秒返回退出码 4 和会话 ID，可稍后续查。
5. 成功结果含 `entry_id` 和 `state: loaded`。使用 `seenzus-gateway integration list --json` 查看实例。若收到 `flow_expired`，先用列表核对是否已经建成实例，再决定是否用新的请求 ID 开始。

已提交的密码和授权 URL 通过本地受限文件传递。会话完成或终止后会清理完整表单和授权链接文件。使用远程 target 时，输出中的路径位于目标网关。配置实例的显示名称可能来自设备或集成账号，可通过 `entry_id` 区分同名实例。

## 重新授权与移除

`seenzus-gateway integration reauth <entry_id> --json` 接入引擎已为该实例创建的待处理授权会话。用相同的 `entry_id` 加 `--flow-id`、`--step` 和输入文件继续。没有待处理授权时返回 `reauth_not_pending`。移除指定实例使用 `seenzus-gateway integration remove <entry_id> --yes`。

## 伴随服务

| 服务 | 启用时的行为 | 数据目录 |
| --- | --- | --- |
| `mosquitto` | 生成独立的随机本地账号、启动启用认证的 broker，自动填写引擎 `mqtt` 配置并等待实例加载。 | `mosquitto/` |
| `zigbee2mqtt` | 启用本地 broker，首次写入带认证的配置并映射协调器。模板通过 `SEENZUS_GATEWAY_ZIGBEE_DEVICE` 选择宿主设备。 | `zigbee2mqtt/` |
| `matter-server` | 启动 Compose 内定义的宿主网络服务，并通过 `ws://host.docker.internal:5580/ws` 接入引擎的 `matter` 集成。原生 Linux 主机需具备 commissioning 所需的 IPv6 与 mDNS 条件。 | `matter/` |

`seenzus-gateway service enable mosquitto` 和 `seenzus-gateway service disable mosquitto` 可重复执行。停用会保留数据并禁用对应集成实例，再次启用沿用原 `entry_id`。Zigbee2MQTT 正在使用本地 broker 时，先停用 Zigbee2MQTT。上次启用的服务随下次 `seenzus-gateway up` 一起启动。

`seenzus-gateway service list --json` 返回 `enabled`、实际容器 `running` 和管理的 `entry_id`。`seenzus-gateway service logs <name> --limit 50 --json` 返回时间戳和分类后的生命周期事件。宿主数据目录中的 `private/mqtt.json` 保存本地 broker 凭据，`private/engine.json` 保存引擎管理凭据。
本地服务配置流在响应中断后会先核对引擎里的实例。新出现的 MQTT 实例必须与本机 broker 地址、端口和受限账号一致，Matter 实例必须使用本机服务 URL。找到唯一匹配项时沿用原 `entry_id`。多个匹配项需要操作者检查，持久注册表尚未写完时可稍后重试。

在使用 rootful Docker 的原生 Linux 上，以普通用户运行 seenzus-gateway 时，引擎和 broker 使用与守护进程相同的 UID/GID 写入各自的数据目录，密码校验文件权限保持 `0600`。旧 UID 创建的数据在首次接管时迁移文件所有者，再由同一宿主用户执行统一备份和恢复。
