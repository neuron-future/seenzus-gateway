import { faultMessage, tr } from "./i18n";
import { useEffect, useRef, useState } from "preact/hooks";
import {
  ArrowUpRight,
  Monitor,
  RefreshCw,
} from "lucide-preact";
import {
  ApiError,
  command,
  date,
  message,
  safeLink,
  type Args,
} from "./api";
import { CopyButton, Dot, Notice } from "./ui";
import { QR } from "./qr";

type Mode = "lan" | "relay";
type Ticket = {
  mode: Mode;
  status: string;
  error?: string;
  machine_name?: string;
  environment?: string;
  expires_at?: string;
  qr_text?: string;
  connection_code?: string;
  authorization_url?: string;
  pending_commit?: boolean;
  bound?: boolean;
  invitation_id?: string;
  rid?: string;
  advertising?: boolean;
  lan_addresses?: string[];
  authorizing?: boolean;
  approval_id?: string;
  operator_review?: boolean;
  broker?: string;
  bridge_id?: string;
  topic_root?: string;
  source_name?: string;
};
const bind = (mode: Mode, operation: string, args: Args = {}) =>
  command<Ticket>("connector", "bind", {
    kind: "seenzus",
    mode,
    operation,
    ...args,
  });

function brokerLabel(value?: string) {
  if (!value) return "—";
  try {
    const u = new URL(value.includes("://") ? value : "mqtts://" + value);
    if (!u.host || !["mqtt:", "mqtts:", "ws:", "wss:"].includes(u.protocol))
      return "—";
    const path =
      u.protocol === "ws:" || u.protocol === "wss:" ? u.pathname : "";
    return u.protocol + "//" + u.host + path;
  } catch {
    return "—";
  }
}
// Keep this list in step with the catalog, states and presence that the
// connector publishes.
export function SyncScope() {
  return (
    <details>
      <summary>{tr("查看同步范围", "See what is synced")}</summary>
      <p>{tr(
        "生成配对链接时，网关会发送机器名称、安装标识、网关和引擎版本。",
        "Creating a pairing link sends the machine name, installation ID, gateway version and engine version.",
      )}</p>
      <p>{tr(
        "连接后，所有已接入设备和控制项的标识、名称、厂商、型号、区域、当前状态、读数和变化都会同步。各接入账号的名称和标识也会同步，名称里可能有登录名。",
        "Once connected, seenzus receives IDs and names for all connected devices and controls, manufacturer, model, area, current states, readings and changes. It also receives account IDs and titles, which may include login names.",
      )}</p>
      <p>{tr(
        "网关还会发送操作结果、在线情况、请求和错误次数，以及是否有更新。启用直连时，会发送局域网地址。",
        "The gateway also sends command results, online status, request and error counts, update availability and, when direct access is active, its local network address.",
      )}</p>
      <p>{tr(
        "网关不会上传本机保存的历史记录或你在本机页面填写的密码。如果你在 seenzus 里接入新账号，那次填写的登录信息会经过 seenzus 传到网关。",
        "The gateway does not upload locally stored history or passwords entered on its pages. If you connect a new account from within seenzus, the login details you enter there pass through seenzus to the gateway.",
      )}</p>
      <p>{tr("连接以后，你可以在 seenzus 里控制这些设备。随时可以解除绑定。", "Once connected, you can control these devices from seenzus. You can unpair at any time.")}</p>
    </details>
  );
}
function PairReview({
  ticket,
  busy,
  decide,
}: {
  ticket: Ticket;
  busy: boolean;
  decide: (approve: boolean) => void;
}) {
  const approve = ticket.status === "approval_required";
  return (
    <section class="pair-review" aria-label={tr("Agent 配对确认", "Agent pairing approval")}>
      <span class="pill">
        <Dot tone="warn" />
        {approve
          ? tr("等待管理员确认", "Awaiting admin approval")
          : ticket.mode === "relay"
            ? tr("等待云端授权", "Awaiting cloud authorization")
            : tr("等待设备认领", "Waiting for device claim")}
      </span>
      <h2>{approve ? tr("批准 Agent 请求的连接？", "Approve this agent connection?") : tr("Agent 已生成配对邀请", "Your agent created a pairing invitation")}</h2>
      <p>
        {approve
          ? tr("批准后，此网关将向以下 MQTT 服务同步设备。", "If you approve, this gateway will sync devices to the MQTT service below.")
          : ticket.mode === "relay"
            ? tr("请打开 Agent 发来的配对链接完成云端授权。此处会显示连接结果。", "Open the pairing link from your agent to authorize the connection. The result will appear here.")
            : tr("请使用 Agent 发来的二维码或配对码认领设备，再在此确认连接。", "Use the QR code or pairing code from your agent to claim the device, then confirm here.")}
      </p>
      {approve && (
        <>
          <dl class="facts">
            {[
              [tr("MQTT 服务", "MQTT service"), brokerLabel(ticket.broker)],
              [tr("桥接 ID", "Bridge ID"), ticket.bridge_id],
              [tr("主题根路径", "Topic root"), ticket.topic_root],
              [tr("来源", "Source"), ticket.source_name],
              [tr("环境", "Environment"), ticket.environment],
            ].map(([k, v]) => (
              <div key={k}>
                <dt>{k}</dt>
                <dd>{v || "—"}</dd>
              </div>
            ))}
          </dl>
          <SyncScope />
          <div class="actions">
            <button
              class="primary"
              disabled={busy || !ticket.approval_id}
              onClick={() => decide(true)}
            >
              {tr("确认连接", "Confirm connection")}
            </button>
            <button
              class="btn"
              disabled={busy || !ticket.approval_id}
              onClick={() => decide(false)}
            >
              {tr("暂不连接", "Not now")}
            </button>
          </div>
        </>
      )}
      <small>
        {!approve && ticket.environment && <>{tr("环境", "Environment")} {ticket.environment} · </>}
        {tr("有效至", "Valid until")} {date(ticket.expires_at, true)}
      </small>
    </section>
  );
}
export function PairPanel({
  machineName,
  bound,
  close,
}: {
  machineName?: string;
  bound: () => void;
  close: () => void;
}) {
  const presets = [
    ["cn", tr("国内正式", "China"), "app.seenzus.cn"],
    ["global", tr("境外正式", "Global"), "seenzus.ai"],
  ];
  const [environment, setEnvironment] = useState("cn"),
    [name, setName] = useState(machineName || ""),
    [savedName, setSavedName] = useState(machineName || ""),
    [data, setData] = useState<Ticket | null>(null),
    [addresses, setAddresses] = useState<string[]>([]),
    [busy, setBusy] = useState(true),
    [error, setError] = useState("");
  const generation = useRef(0),
    mounted = useRef(false),
    notified = useRef(false),
    onBound = useRef(bound);
  onBound.current = bound;
  const observe = (v: Ticket) => {
    if (v.status === "error") {
      setError(faultMessage(v.error ?? "pairing_failed"));
    }
    if (v.bound || v.status === "bound") {
      if (!notified.current) {
        notified.current = true;
        onBound.current();
      }
    }
  };
  async function loadChanged() {
    setData(null);
    const v = await bind("relay", "inspect");
    if (!mounted.current) return;
    if (v.status === "idle") {
      setError("当前没有有效邀请，可重新生成");
      return;
    }
    if (!v.pending_commit && (v.status === "waiting" || v.status === "approval_required"))
      setError("配对邀请已更新，已保留新邀请。请核对后再操作。");
    setData(v);
    if (v.environment && presets.some(([id]) => v.environment === id))
      setEnvironment(v.environment);
    observe(v);
  }
  async function run(current: Mode, operation: string, args: Args = {}) {
    const n = ++generation.current;
    setBusy(true);
    setAddresses([]);
    setError("");
    try {
      if (operation === "cancel" && !data?.invitation_id) {
        await loadChanged();
        return;
      }
      if (operation === "start" || operation === "discover") {
        // A CLI or Agent can create a new invitation between two polls.
        // Only replace an invitation the operator has already seen.
        const active = await bind("relay", "inspect");
        if (!mounted.current || n !== generation.current) return;
        const replacing = active.status === "waiting" &&
          !!active.invitation_id && active.invitation_id === data?.invitation_id;
        if (active.bound || active.pending_commit || active.operator_review ||
            (!replacing && active.status !== "idle" && active.status !== "error")) {
          setData(active);
          observe(active);
          return;
        }
      }
      const v = await bind(
        current,
        operation,
        operation === "cancel" ? { invitation_id: data!.invitation_id } : args,
      );
      if (!mounted.current || n !== generation.current) return;
      if (operation === "discover" && v.status === "select_interface") {
        setAddresses(v.lan_addresses ?? []);
        return;
      }
      if (operation === "inspect" || operation === "start") {
        if (v.environment && presets.some(([id]) => v.environment === id))
          setEnvironment(v.environment);
        setData(v);
      } else if (operation === "cancel" || operation === "reject") {
        setData(null);
      } else if (operation === "rename") {
        setName(v.machine_name || "");
        setSavedName(v.machine_name || "");
      } else setData(v);
      observe(v);
      return v;
    } catch (e) {
      if (mounted.current && n === generation.current) {
        if (e instanceof ApiError && e.code === "pairing_changed") {
          try {
            await loadChanged();
          } catch (err) {
            setError(message(err));
          }
        } else setError(message(e));
      }
    } finally {
      if (mounted.current && n === generation.current) setBusy(false);
    }
  }
  const start = () =>
    void run("relay", "start", {
      expected_invitation_id: data?.invitation_id ?? "",
      environment,
    });
  const discover = (ip?: string) =>
    void run("lan", "discover", {
      environment,
      expected_invitation_id: data?.invitation_id ?? "",
      lan_ip: ip,
    });
  useEffect(() => {
    mounted.current = true;
    // Opening the panel must never create or rotate an invitation.
    void run("relay", "inspect");
    return () => {
      mounted.current = false;
      generation.current++;
    };
  }, []);
  useEffect(() => {
    if (busy || notified.current || data?.bound || data?.status === "bound") return;
    const current = generation.current;
    const pendingMode = data?.mode || "relay";
    const deadline = data?.expires_at ? Date.parse(data.expires_at) : NaN;
    const interval = data?.expires_at ? 3000 : 4000;
    let timer: number;
    let stopped = false;
    async function poll() {
      if (stopped || current !== generation.current) return;
      if (!document.hidden && !data?.pending_commit && Number.isFinite(deadline) && Date.now() >= deadline) {
        generation.current++;
        setData(null);
        setError("配对码已到期，请重新生成。");
        return;
      }
      if (!document.hidden) {
        try {
          const v = await bind(pendingMode, "inspect");
          if (stopped || current !== generation.current) return;
          observe(v);
          if (
            v.invitation_id !== data?.invitation_id ||
            v.status !== data?.status ||
            v.approval_id !== data?.approval_id ||
            !!v.authorizing !== !!data?.authorizing ||
            !!v.pending_commit !== !!data?.pending_commit ||
            (v.expires_at && v.expires_at !== data?.expires_at)
          ) {
            generation.current++;
            setAddresses([]);
            if (v.status === "waiting" || v.status === "approval_required") setError("");
            setData(v);
            return;
          }
          // Inspect omits the private code. Only update the indicator for
          // the same, still unclaimed invitation held by this page.
          if (data?.rid && data.rid === v.rid && !v.authorizing &&
              v.status === "waiting" && v.advertising !== data.advertising) {
            setData({ ...data, advertising: v.advertising });
            return;
          }
        } catch (e) {
          if (!stopped && current === generation.current) setError(message(e));
        }
      }
      if (!stopped) timer = window.setTimeout(poll, interval);
    }
    timer = window.setTimeout(poll, interval);
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, [data, busy]);
  const existing =
    !!data &&
    data.status === "waiting" &&
    !data.qr_text &&
    !data.connection_code &&
    !data.authorization_url;
  const lan = data?.mode === "lan" && !!data.rid;
  const qr = (data?.mode === "relay" || lan) && data?.status === "waiting"
      ? data.qr_text || data.authorization_url
      : undefined,
    code = data?.connection_code || qr;
  async function changeEnvironment(env: string) {
    if (busy || data?.operator_review || environment === env) return;
    // Only cancel a link generated on this page, with its exact invitation ID.
    if (qr && !(await run(data!.mode, "cancel"))) return;
    setError("");
    setEnvironment(env);
  }
  const href = lan && code && /^[a-zA-Z0-9_-]+$/.test(code)
    ? "seenzus://pair?mode=lan&code=" + code
    : safeLink(data?.authorization_url);
  if (data?.pending_commit)
    return <section class="pair-card" role="status">{tr("正在等待 seenzus 确认，请勿重复授权。", "Waiting for seenzus to confirm. Do not authorize again.")}<Notice text={error} /></section>;
  if (data?.operator_review || data?.status === "approval_required")
    return (
      <section class="pair-card">
        <Notice text={error} />
        <PairReview
          ticket={data}
          busy={busy}
          decide={(ok) => {
            if (data.approval_id)
              void run(data.mode, ok ? "approve" : "reject", {
                approval_id: data.approval_id,
              });
          }}
        />
      </section>
    );
  return (
    <section class="pair-card">
      <div class="pair-machine">
        <div class="tile">
          <Monitor size={21} />
        </div>
        <form
          onSubmit={async (e) => {
            e.preventDefault();
            await run("relay", "rename", { machine_name: name.trim() });
          }}
        >
          <label>
            {tr("机器名称", "Machine name")}
            <input
              value={name}
              placeholder={machineName || tr("本机网关", "Local gateway")}
              onInput={(e) => setName(e.currentTarget.value)}
              maxLength={64}
            />
          </label>
          <button
            class="btn small"
            disabled={busy || !name.trim() || name.trim() === savedName}
          >
            {tr("保存", "Save")}
          </button>
        </form>
      </div>
      {data?.machine_name && data.machine_name !== savedName && (
        <p class="subtle" role="status">
          {tr("新名称将在下次生成配对链接时使用。", "The new name will be used for the next pairing link.")}
        </p>
      )}
      <div class="relay-setup">
        <label>{existing
          ? tr("重新生成时使用的环境", "Environment for the new invitation")
          : tr("配对环境", "Pairing environment")}</label>
        <div class="presets">
          {presets.map(([key, title, host]) => (
            <button
              aria-pressed={environment === key}
              disabled={busy}
              onClick={() => {
                void changeEnvironment(key);
              }}
              title={host}
            >
              {title}
              <small>{host}</small>
            </button>
          ))}
        </div>
      </div>
      <Notice text={error} />
      {lan && (
        <p role="status">
          {data.authorizing
            ? tr("已停止发现。请在 App 中核对网关和目标空间，完成授权。", "Discovery stopped. Confirm the gateway and destination space in the app.")
            : data.advertising
            ? tr("请在同一局域网的 App 中核对标识和目标空间，再确认认领。", "Match the ID and destination space in the app on this LAN before claiming.")
            : tr("自动发现不可用，请在同一局域网打开邀请或扫码。", "Discovery unavailable. Open the invitation or scan on the same LAN.")}
          {" "}<code>{data.rid}</code>
        </p>
      )}
      {existing && !data.authorizing && (
        <div class="existing-pair" role="status">
          <strong>{tr("已有配对邀请", "Existing pairing invitation")}</strong>
          <p>
            {data?.mode === "lan" ? tr("局域网配对码", "The LAN pairing code") : tr("云端配对链接", "The cloud pairing link")}
            {tr("仍可在原来的终端使用。重新生成后，原邀请将失效。", " still works in the original terminal. Generating a new link will invalidate it.")}
          </p>
          <small>
            {data.environment && <>{tr("环境", "Environment")} {data.environment} · </>}
            {tr("有效至", "Valid until")} {date(data.expires_at, true)}
          </small>
        </div>
      )}
      {qr && code ? (
        <div class="pair-output">
          <div class="qr-well">
            <QR url={qr} />
          </div>
          <div class="pair-fields">
            <span class="pill">
              <Dot tone="warn" />
              {tr("等待配对", "Waiting to pair")}
            </span>
            <h3>{tr("扫码或打开配对链接", "Scan or open the pairing link")}</h3>
            <p>{lan
              ? tr("仅限本人使用。无法打开时，可将配对码粘贴到 App。", "Keep this private. If the link fails, paste the code in the app.")
              : tr("手机可使用移动网络。授权完成后，网关会自动连接。", "You can use mobile data. The gateway connects automatically after authorization.")}</p>
            {href && (
              <a class="primary" href={href} target="_blank" rel="noreferrer noopener">
                  {lan ? tr("在 seenzus App 中打开", "Open in seenzus app") : tr("打开 seenzus 授权页", "Open seenzus authorization")} <ArrowUpRight size={14} />
                </a>
            )}
            <small>{tr("有效至", "Valid until")} {date(data?.expires_at, true)}</small>
            <div class="codebox">
              <code tabIndex={0} aria-label={tr("配对码", "Pairing code")}>
                {code}
              </code>
              <CopyButton
                value={code}
                label={tr("复制链接或码", "Copy link or code")}
              />
            </div>
          </div>
        </div>
      ) : null}
      {!qr && !data?.authorizing && <SyncScope />}
      {!qr && !existing && <p class="subtle">{tr("开启局域网发现后，附近设备可看到随机标识 5 分钟。认领仍需一次性邀请。", "LAN discovery advertises a random ID for five minutes. Claiming still requires a private invitation.")}</p>}
      {addresses.length > 0 && (
        <fieldset>
          <legend>{tr("选择与手机同一局域网的网关地址", "Select the gateway address on your phone’s LAN")}</legend>
          <div class="actions">
            {addresses.map(ip => (
              <button class="btn" key={ip} disabled={busy} onClick={() => discover(ip)}>{ip}</button>
            ))}
          </div>
        </fieldset>
      )}
      <div class="actions">
        <button
          class={qr ? "btn" : "primary"}
          disabled={busy}
          onClick={lan ? () => discover() : start}
        >
          {(qr || existing) && <RefreshCw size={15} />}
          {busy ? tr("处理中…", "Working…") : qr || existing ? tr("重新生成", "Regenerate") : tr("确认连接", "Confirm connection")}
        </button>
        {!qr && !existing && (
          <button class="btn" disabled={busy} onClick={() => discover()}>
            {tr("开启局域网发现", "Enable LAN discovery")}
          </button>
        )}
        {qr || lan ? (
          <button
            class="btn"
            disabled={busy}
            onClick={() => void run(data!.mode, "cancel")}
          >
            {tr("取消配对", "Cancel pairing")}
          </button>
        ) : (
          <button class="btn" onClick={close}>
            {tr("暂不连接", "Not now")}
          </button>
        )}
      </div>
    </section>
  );
}
