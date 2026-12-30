import { faultMessage, tr } from "./i18n";
import { useEffect, useState } from "preact/hooks";
import {
  Archive,
  ArrowRight,
  ClipboardList,
  DatabaseBackup,
  ChevronRight,
  KeyRound,
  Link2,
  Plus,
  Server,
  Terminal,
} from "lucide-preact";
import {
  api,
  ApiError,
  command,
  date,
  message,
  serviceHint,
  serviceName,
  type Audit,
  type Backup,
  type Connector,
  type Service,
  type Token,
} from "./api";
import { PairPanel } from "./pair";
import { CopyButton, Dot, Empty, Modal, Notice, Switch } from "./ui";

export function removalReason(reason?: string) {
  switch (reason) {
    case "unbound": return tr("网关尚未配对。", "The gateway is not paired.");
    case "pairing_missing_catalog_removal_proof": return tr("当前配对缺少同步删除授权。", "This pairing lacks permission to delete cloud devices.");
    case "pairing_not_authorized": return tr("当前配对未获授权。", "This pairing is not authorized.");
    case "cloud_disabled": return tr("云端未开启同步删除。", "Cloud deletion is disabled.");
    case "disabled_or_unverified": return tr("云端未开启同步删除或尚未验证。", "Cloud deletion is disabled or unverified.");
    case "baseline_pending": return tr("设备目录基线尚未就绪。", "The initial device catalog is not ready.");
    case "ledger_paused": return tr("同步账本已暂停。", "The sync ledger is paused.");
    case "catalog_frame_too_large": return tr("设备目录请求超过 4 MiB，已暂停同步删除。目录缩小后，云端设备的自动删除可能恢复。", "Automatic deletion is paused because the catalog request exceeds 4 MiB. It may resume when the catalog shrinks.");
    case "catalog_http_413": return tr("云端拒绝了设备目录请求（413）。同步删除已停止，请核对请求大小限制。", "The server rejected the catalog request (413). Automatic deletion has stopped. Check the request size limit.");
    case "non_exclusive": return tr("没有此集成独占的设备。", "No devices belong exclusively to this integration.");
    case "ownership_unproven": return tr("暂时无法确认设备归属。", "Device ownership could not be verified.");
    case "already_absent": return tr("该集成此前已不存在。", "This integration was already absent.");
    case "intent_invalidated": return tr("配对或设备归属已变化。", "Pairing or device ownership changed.");
    default: return tr("请核对云端设备清单。", "Check the cloud device list.");
  }
}

export type Confirmation = {
  title: () => string;
  description: () => string;
  label: () => string;
  run: () => Promise<void>;
  localUnbind?: { bridgeID: string; bindingID: string; pending: boolean; cloud: boolean; run: () => Promise<void> };
};
export function Confirm({
  item,
  close,
}: {
  item: Confirmation;
  close: () => void;
}) {
  const [pending, setPending] = useState(item.localUnbind?.pending),
    [localConfirm, setLocalConfirm] = useState(false),
    [stale, setStale] = useState(false),
    [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  async function submit(run: () => Promise<void>) {
    setBusy(true);
    setError("");
    try {
      await run();
      close();
    } catch (e) {
      setLocalConfirm(false);
      if (item.localUnbind && e instanceof ApiError && (e.code === "cleanup_pending" || e.code === "unbind_offline"))
        setPending(true);
      else {
        if (item.localUnbind?.cloud) setPending(false);
        if (item.localUnbind && e instanceof ApiError && e.code === "binding_changed") {
          setPending(false);
          setStale(true);
        }
        setError(message(e));
      }
    } finally {
      setBusy(false);
    }
  }
  return (
    <Modal
      title={item.title()}
      close={() => {
        if (!busy) close();
      }}
    >
      <p>{localConfirm ? tr("确认仅清除本机绑定？", "Remove the local binding only?") : item.description()}</p>
      {pending && item.localUnbind && (
        <>
          <Notice text={faultMessage(item.localUnbind.cloud ? "unbind_offline" : "cleanup_pending")} />
          <p>{faultMessage("cloud_not_synced")}</p>
        </>
      )}
      <Notice text={error} />
      <div class="actions end">
        <button class="btn" disabled={busy} onClick={close}>
          {tr("取消", "Cancel")}
        </button>
        <button
          class="danger"
          disabled={busy || stale}
          onClick={() => submit(localConfirm ? item.localUnbind!.run : item.run)}
        >
          {busy ? tr("执行中…", "Working…") : localConfirm ? tr("确认仅解绑本机", "Confirm local removal") : item.label()}
        </button>
        {pending && item.localUnbind && !localConfirm && (
          <button class="danger" disabled={busy} onClick={() => setLocalConfirm(true)}>
            {tr("强制仅解绑本地", "Force local unbind")}
          </button>
        )}
      </div>
    </Modal>
  );
}
export function AgentGuide({
  close,
  access,
}: {
  close: () => void;
  access: () => void;
}) {
  const [permission, setPermission] = useState<"configurable" | "read_only">();
  const phrases = [
    tr("帮我接入家里的智能设备", "Connect my smart home devices"),
    tr("帮我开启本地 Mosquitto 并接入 MQTT", "Start Mosquitto locally and connect MQTT"),
    tr("列出当前可接入的第三方集成", "List available third-party integrations"),
  ];
  return (
    <Modal title={tr("通过 Agent 添加", "Add via agent")} close={close}>
      <p>
        {tr("复制一条口令，发送给已连接 seenzus-gateway 的 Agent。需要授权时，Agent 会发来专属链接。", "Copy a prompt and send it to an agent connected to seenzus-gateway. If authorization is needed, the agent will send you a private link.")}
      </p>
      <div class="agent-phrases">
        {phrases.map((p) => (
          <div key={p}>
            <span>{p}</span>
            <CopyButton value={p} label={tr("复制口令", "Copy prompt")} />
          </div>
        ))}
      </div>
      <p>
        {tr("请在此网关所在的电脑上运行配置命令。当前网关地址为 ", "Run the setup command on the computer hosting this gateway at ")}
        <code>{location.host}</code>
        {tr("。在其他电脑上运行会指向那台电脑的本地网关。", ". Running it elsewhere targets that computer’s local gateway.")}
      </p>
      <fieldset>
        <legend>{tr("选择本机 MCP 权限", "Choose local MCP access")}</legend>
        <label class="check-label">
          <input type="radio" name="mcp-access" checked={permission === "configurable"} onChange={() => setPermission("configurable")} />
          {tr("本机配置并接入设备（含设备控制）", "Configure locally and add devices (includes device control)")}
        </label>
        <label class="check-label">
          <input type="radio" name="mcp-access" checked={permission === "read_only"} onChange={() => setPermission("read_only")} />
          {tr("仅查看", "View only")}
        </label>
      </fieldset>
      <div class="actions">
        <button class="primary" onClick={access}>
          {tr("Agent / MCP 接入", "Connect an agent via MCP")} <ArrowRight size={15} />
        </button>
        {permission && (
          <CopyButton
            key={permission}
            value={"seenzus-gateway mcp config --client codex --target local" + (permission === "read_only" ? " --read-only" : "")}
            label={tr("复制配置命令", "Copy setup command")}
          />
        )}
      </div>
    </Modal>
  );
}
export function ServicePanel({
  svc,
  admin,
  toggle,
  revision,
}: {
  svc: Service;
  admin: boolean;
  toggle: () => void;
  revision: number;
}) {
  const eventText: Record<string, string> = {
    service_message: tr("服务消息", "Service message"),
    listening: tr("开始监听", "Listening"),
    starting: tr("正在启动", "Starting"),
    stopping: tr("正在停止", "Stopping"),
    warning: tr("警告", "Warning"),
    error: tr("错误", "Error"),
    client_connected: tr("客户端已连接", "Client connected"),
    client_disconnected: tr("客户端已断开", "Client disconnected"),
  };
  const [rows, setRows] = useState<{ time?: string; event: string }[]>([]),
    [error, setError] = useState("");
  useEffect(() => {
    const c = new AbortController();
    command<typeof rows>(
      "service",
      "logs",
      { id: svc.name, limit: 30 },
      c.signal,
    )
      .then((v) => {
        setRows(v);
        setError("");
      })
      .catch((e) => {
        if (!c.signal.aborted) setError(message(e));
      });
    return () => c.abort();
  }, [svc.name, revision]);
  return (
    <>
      <div class="page-head">
        <div>
          <span class="eyebrow">
            <Server size={14} />
            {tr("本地伴随服务", "Local services")}
          </span>
          <h1>{serviceName(svc.name)}</h1>
          <p>{serviceHint(svc.name)}</p>
        </div>
      </div>
      <section class="panel pad">
        <div class="line">
          <span class="stack">
            <strong>{tr("启用服务", "Enable service")}</strong>
            <small>
              <Dot tone={svc.running && !svc.running_unknown ? "good" : "muted"} />
              {svc.disable_pending
                ? tr("正在停用", "Disabling")
                : svc.running_unknown
                  ? tr("运行状态待确认", "Checking status")
                  : svc.running
                    ? tr("正在运行", "Running")
                    : tr("已停止", "Stopped")}
            </small>
          </span>
          <Switch
            value={svc.enabled}
            disabled={!admin}
            onChange={toggle}
            label={tr("启用服务", "Enable service")}
          />
        </div>
      </section>
      <section class="panel">
        <div class="panel-head">
          <h2>
            <Terminal size={17} />
            {tr("近期服务日志", "Recent service logs")}
          </h2>
        </div>
        <Notice text={error} />
        {rows.length ? (
          <ul class="events">
            {rows
              .slice()
              .reverse()
              .map((r, i) => (
                <li key={i}>
                  <time>{date(r.time, true)}</time>
                  <span>{eventText[r.event] || r.event}</span>
                </li>
              ))}
          </ul>
        ) : (
          !error && <Empty>{tr("暂无服务日志", "No service logs yet")}</Empty>
        )}
      </section>
    </>
  );
}
export function AccessPanel({
  connector,
  openRequest,
  admin,
  confirm,
  refresh,
}: {
  connector?: Connector;
  openRequest: number;
  admin: boolean;
  confirm: (c: Confirmation) => void;
  refresh: () => void;
}) {
  const [pairing, setPairing] = useState(openRequest > 0);
  const [localOnly, setLocalOnly] = useState(false);
  useEffect(() => {
    if (openRequest) setPairing(true);
  }, [openRequest]);
  const [tokens, setTokens] = useState<Token[]>([]),
    [modal, setModal] = useState(false),
    [secret, setSecret] = useState(""),
    [show, setShow] = useState(false),
    [error, setError] = useState(""),
    [formError, setFormError] = useState(""),
    [busy, setBusy] = useState(false);
  const address = location.origin + "/mcp";
  const bridgeID = connector?.bridge_id, bindingID = connector?.binding_id;
  const showStandalone = admin && connector?.can_dismiss && !connector.bound && !pairing;
  const independent = connector?.setup_choice === "independent";
  async function chooseStandalone() {
    setBusy(true);
    setError("");
    try {
      await command("connector", "dismiss", {});
      refresh();
    } catch (e) {
      setError(message(e));
    } finally {
      setBusy(false);
    }
  }
  async function unbind(bridge_id: string, binding_id: string, force = false) {
    const result = await command<{ local_only?: boolean }>("connector", "unbind", {
      kind: "seenzus",
      yes: true,
      bridge_id,
      binding_id,
      ...(force ? { force: true } : {}),
    });
    setLocalOnly(!!result.local_only);
    setPairing(false);
    refresh();
  }
  const config = JSON.stringify(
    {
      mcpServers: {
        "seenzus-gateway": {
          type: "http",
          url: address,
          headers: { Authorization: "Bearer <SEENZUS_GATEWAY_AGENT_TOKEN>" },
        },
      },
    },
    null,
    2,
  );
  async function load() {
    if (!admin) return;
    try {
      setTokens((await api<Token[]>("tokens", { action: "list" })) || []);
      setError("");
    } catch (e) {
      setError(message(e));
    }
  }
  useEffect(() => {
    void load();
  }, [admin]);
  function close() {
    setModal(false);
    setSecret("");
    setShow(false);
    setFormError("");
  }
  return (
    <>
      <div class="page-head">
        <div>
          <h1>{tr("seenzus 与 Agent 接入", "seenzus & agents")}</h1>
        </div>
      </div>
      <Notice text={error} />
      <section class="panel">
        <div class="panel-head">
          <h2>
            <Link2 size={17} />
            {tr("seenzus 连接器", "seenzus connector")}
          </h2>
          <span class="pill">
            <Dot tone={connector?.connected ? "good" : "muted"} />
            {!connector ? tr("状态无法确认", "Status unavailable")
              : connector.pending_commit ? tr("等待确认", "Awaiting confirmation") : connector.pending_cleanup
              ? tr("等待解绑", "Unpairing")
              : connector.connected
                ? tr("已连接", "Connected")
                : connector.bound
                  ? tr("未连接", "Disconnected")
                  : tr("未绑定", "Not paired")}
          </span>
        </div>
        {localOnly && !connector?.bound && <Notice text={faultMessage("cloud_not_synced")} />}
        {connector?.unbind_state && <Notice text={faultMessage(connector.unbind_state)} />}
        {connector && <div class="pad line connector-row">
          <div class="stack">
            <strong>
              {connector.bound
                ? [connector.environment, connector.world_name].filter(Boolean).join(" · ") || tr("已绑定", "Paired")
                : connector.machine_name || tr("本机网关", "Local gateway")}
            </strong>
            <small>
              {connector.bound ? tr("桥接 ID · ", "Bridge ID · ") + connector.bridge_id : connector.pending_commit ? tr("正在等待 seenzus 确认", "Waiting for seenzus to confirm") : tr("可选，用于远程控制、自动化和成员共享", "Optional. For control while away, automations and sharing with members")}
            </small>
            {showStandalone && independent && (
              <small>{tr("已选择独立使用 Gateway，仍可随时连接 seenzus。", "Using Gateway independently. You can still connect seenzus later.")}</small>
            )}
            {connector.bound && (
              <small>
                {connector.source_name && connector.source_name + " · "}
                {!connector.connected
                  ? tr("离线，等待重新同步", "Offline, waiting to sync again")
                  : connector.catalog_ready && typeof connector.device_count === "number"
                    ? <>{tr("目录已发布", "Catalog published")} · {connector.device_count} {tr("台设备", connector.device_count === 1 ? "device" : "devices")}</>
                    : tr("等待设备目录", "Waiting for device catalog")}
                {connector.connected && typeof connector.heartbeat_seconds === "number" &&
                  tr(" · 心跳 ", " · heartbeat ") + connector.heartbeat_seconds + tr(" 秒前", connector.heartbeat_seconds === 1 ? " second ago" : " seconds ago")}
              </small>
            )}
            {connector.bound && connector.catalog_removal_enabled === false && (
              <small>
                {removalReason(connector.catalog_removal_reason)}
                {["pairing_missing_catalog_removal_proof", "pairing_not_authorized", "cloud_disabled", "ledger_paused", "catalog_http_413"].includes(connector.catalog_removal_reason || "") &&
                  tr("移除集成时，云端设备不会自动删除。", " Cloud devices will not be deleted automatically on removal.")}
              </small>
            )}
          </div>
          {admin && !connector.pending_commit &&
            (connector.bound ? (
              <button
                class="btn"
                disabled={!bridgeID || !bindingID}
                onClick={() => bridgeID && bindingID &&
                  confirm({
                    title: () => tr("解绑 seenzus", "Unpair from seenzus"),
                    description: () => connector.unbind_supported
                      ? tr("解绑将直接删除 seenzus 云端数据源，并停止同步此来源的设备。", "Unpairing will delete this cloud source from seenzus and stop syncing its devices.")
                      : tr("此绑定不支持同步删除。请在 seenzus App 中核对数据源。", "This binding does not support synced removal. Check the source in the seenzus app."),
                    label: () => tr("确认解绑", "Confirm unpairing"),
                    run: () => unbind(bridgeID, bindingID),
                    localUnbind: { bridgeID, bindingID, cloud: !!connector.unbind_supported, pending: connector.unbind_supported ? !!connector.force_allowed : !!connector.pending_cleanup, run: () => unbind(bridgeID, bindingID, true) },
                  })
                }
              >
                {tr("解除绑定", "Unpair")}
              </button>
            ) : (
              <div class="actions end">
                {showStandalone && !independent && (
                  <button class="btn" disabled={busy} onClick={chooseStandalone}>
                    {tr("独立使用 Gateway", "Use Gateway standalone")}
                  </button>
                )}
                <button
                  class="primary"
                  onClick={() => setPairing((v) => !v)}
                  aria-expanded={pairing}
                >
                  {pairing ? tr("收起配对", "Hide pairing") : tr("连接 seenzus", "Connect seenzus")}{" "}
                  <ChevronRight size={14} />
                </button>
              </div>
            ))}
        </div>}
        {connector && pairing && !connector.bound && admin && (
          <PairPanel
            machineName={connector.machine_name}
            close={() => setPairing(false)}
            bound={() => {
              setPairing(false);
              refresh();
            }}
          />
        )}
      </section>
      <section class="panel" id="mcp-access">
        <div class="panel-head">
          <h2>
            <Terminal size={17} />
            {tr("MCP 接入", "MCP setup")}
          </h2>
        </div>
        <div class="pad stack">
          <label>{tr("服务地址", "Service URL")}</label>
          <div class="codebox">
            <code>{address}</code>
            <CopyButton value={address} />
          </div>
          <details>
            <summary>{tr("客户端配置", "Client configuration")}</summary>
            <pre>{config}</pre>
            <CopyButton value={config} label={tr("复制配置", "Copy configuration")} />
          </details>
        </div>
      </section>
      <section class="panel">
        <div class="panel-head">
          <h2>
            <KeyRound size={17} />
            {tr("Agent 令牌", "Agent tokens")}
          </h2>
          {admin && (
            <button class="btn small" onClick={() => setModal(true)}>
              <Plus size={14} />
              {tr("签发令牌", "Issue token")}
            </button>
          )}
        </div>
        {admin ? (
          tokens.length ? (
            tokens.map((t) => (
              <div class="list-row" key={t.id}>
                <span class="tile">
                  <KeyRound size={16} />
                </span>
                <span class="fill">
                  <strong>{t.name}</strong>
                  <small>
                    {t.scope === "admin" ? tr("管理员", "Administrator") : tr("只读", "Read-only")} ·{" "}
                    {t.expires_at ? tr("到期 ", "Expires ") + date(t.expires_at) : tr("长期有效", "No expiration")}
                  </small>
                </span>
                <button
                  class="btn small"
                  onClick={() =>
                    confirm({
                      title: () => tr("吊销令牌", "Revoke token"),
                      description: () =>
                        tr("使用「", "Apps using “") + t.name + tr("」的应用将失去访问权限。", "” will lose access."),
                      label: () => tr("确认吊销", "Confirm revocation"),
                      run: async () => {
                        await api("tokens", { action: "revoke", id: t.id });
                        await load();
                      },
                    })
                  }
                >
                  {tr("吊销", "Revoke")}
                </button>
              </div>
            ))
          ) : (
            <Empty>{tr("尚未签发 Agent 令牌", "No agent tokens yet")}</Empty>
          )
        ) : (
          <Empty>{tr("需要管理员权限查看和管理令牌", "Administrator access is required to view and manage tokens.")}</Empty>
        )}
      </section>
      {modal && (
        <Modal
          title={secret ? tr("保存新令牌", "Save your new token") : tr("签发 Agent 令牌", "Issue agent token")}
          close={() => {
            if (!busy) close();
          }}
        >
          {secret ? (
            <>
              <p>{tr("此密钥仅展示一次。请复制到客户端的凭据设置中。", "This token is shown only once. Copy it to your client's credential settings.")}</p>
              <input
                aria-label={tr("新令牌", "New token")}
                readOnly
                type={show ? "text" : "password"}
                value={secret}
                autoComplete="off"
              />
              <div class="actions">
                <button class="btn" onClick={() => setShow(!show)}>
                  {show ? tr("隐藏", "Hide") : tr("显示", "Show")}
                </button>
                <CopyButton value={secret} />
                <button class="primary" onClick={close}>
                  {tr("完成", "Done")}
                </button>
              </div>
            </>
          ) : (
            <form
              onSubmit={async (e) => {
                e.preventDefault();
                const f = new FormData(e.currentTarget);
                setBusy(true);
                setFormError("");
                try {
                  const dateValue = String(f.get("expires") || "");
                  const v = await api<{ token: string }>("tokens", {
                    action: "issue",
                    name: f.get("name"),
                    scope: f.get("scope"),
                    ...(dateValue
                      ? { expires_at: new Date(dateValue).toISOString() }
                      : {}),
                  });
                  setSecret(v.token);
                  await load();
                } catch (err) {
                  setFormError(message(err));
                } finally {
                  setBusy(false);
                }
              }}
            >
              <label>
                {tr("名称", "Name")}
                <input
                  name="name"
                  required
                  maxLength={80}
                  placeholder={tr("例如，桌面助手", "For example, Desktop assistant")}
                />
              </label>
              <label>
                {tr("权限", "Access")}
                <select name="scope">
                  <option value="read_only">{tr("只读", "Read-only")}</option>
                  <option value="admin">{tr("管理员", "Administrator")}</option>
                </select>
              </label>
              <label>
                {tr("到期日期", "Expiration date")} <small>{tr("可选", "Optional")}</small>
                <input type="datetime-local" name="expires" />
              </label>
              <Notice text={formError} />
              <button class="primary" disabled={busy}>
                {tr("签发令牌", "Issue token")}
              </button>
            </form>
          )}
        </Modal>
      )}
    </>
  );
}
export function LogsPanel({
  audit,
  admin,
  confirm,
  revision,
}: {
  audit: Audit[];
  admin: boolean;
  confirm: (c: Confirmation) => void;
  revision: number;
}) {
  const [backups, setBackups] = useState<Backup[]>([]),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [tick, setTick] = useState(0);
  useEffect(() => {
    const c = new AbortController();
    command<Backup[]>("backup", "list", {}, c.signal)
      .then((v) => {
        setBackups(v || []);
        setError("");
      })
      .catch((e) => {
        if (!c.signal.aborted) setError(message(e));
      });
    return () => c.abort();
  }, [tick, revision]);
  return (
    <>
      <div class="page-head">
        <div>
          <span class="eyebrow">
            <ClipboardList size={14} />
            {tr("网关维护", "Gateway maintenance")}
          </span>
          <h1>{tr("实时日志与备份", "Logs & backups")}</h1>
          <p>{tr("查看近期操作，创建和恢复统一快照。", "Review recent activity and create or restore gateway snapshots.")}</p>
        </div>
      </div>
      <section class="panel">
        <div class="panel-head">
          <h2>
            <Terminal size={17} />
            {tr("近期操作", "Recent activity")}
          </h2>
          <span class="subtle">{tr("自动刷新", "Auto-refresh")}</span>
        </div>
        {audit.length ? (
          <ul class="events">
            {audit.slice(0, 30).map((a, i) => (
              <li key={i}>
                <time>{date(a.time, true)}</time>
                <code>
                  {a.group} / {a.action}
                </code>
                <span>
                  <Dot tone={a.ok ? "good" : "warn"} />
                  {a.ok ? tr("成功", "Success") : tr("失败", "Failed")}
                </span>
              </li>
            ))}
          </ul>
        ) : (
          <Empty>{tr("暂无操作记录", "No activity yet")}</Empty>
        )}
      </section>
      <section class="panel">
        <div class="panel-head">
          <h2>
            <DatabaseBackup size={17} />
            {tr("网关快照", "Gateway snapshots")}
          </h2>
          {admin && (
            <button
              class="btn small"
              disabled={busy}
              onClick={async () => {
                setBusy(true);
                try {
                  await command("backup", "create", { yes: true });
                  setTick((x) => x + 1);
                } catch (e) {
                  setError(message(e));
                } finally {
                  setBusy(false);
                }
              }}
            >
              <Plus size={14} />
              {busy ? tr("正在创建…", "Creating…") : tr("创建快照", "Create snapshot")}
            </button>
          )}
        </div>
        <Notice text={error} />
        {backups.length
          ? backups.map((b) => (
              <div class="list-row" key={b.id}>
                <span class="tile">
                  <Archive size={16} />
                </span>
                <div class="fill">
                  <strong>{date(b.created)}</strong>
                  <small>
                    {b.id} · {(b.bytes / 1048576).toFixed(2)} MiB
                  </small>
                </div>
                {admin && (
                  <button
                    class="btn small"
                    onClick={() =>
                      confirm({
                        title: () => tr("恢复网关快照", "Restore gateway snapshot"),
                        description: () =>
                          tr("当前配置和设备数据将被快照「", "Replace the current settings and device data with snapshot “") +
                          b.id +
                          tr("」替换。服务将按快照状态重新启动。", "”? Services will restart according to the snapshot."),
                        label: () => tr("确认恢复", "Confirm restore"),
                        run: async () => {
                          await command("backup", "restore", {
                            id: b.id,
                            yes: true,
                          });
                          setTick((x) => x + 1);
                        },
                      })
                    }
                  >
                    {tr("恢复", "Restore")}
                  </button>
                )}
              </div>
            ))
          : !error && <Empty>{tr("尚未创建快照", "No snapshots yet")}</Empty>}
      </section>
    </>
  );
}
