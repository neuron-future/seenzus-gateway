import { feedback, tr } from "./i18n";
import type { ComponentChildren } from "preact";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import { QR } from "./qr";
import { BrandIcon } from "./brand-icon";
import { SyncScope } from "./pair";
import {
  ArrowRight,
  ChevronRight,
  Clock3,
  ExternalLink,
  CircleCheck,
  RefreshCw,
  ShieldCheck,
} from "lucide-preact";
import {
  api,
  ApiError,
  date,
  message,
  safeLink,
  type Args,
  type Field,
  type View,
} from "./api";
import { Brand, LangToggle, Notice, Theme } from "./ui";

let pairingReturn: { code: string; state: string } | null | undefined;
export function consumePairingReturn(search: string) {
  if (!search && !location.hash) return;
  const query = new URLSearchParams(search),
    code = query.get("code"),
    state = query.get("state");
  history.replaceState(null, "", location.pathname);
  if (!query.has("code") && !query.has("state")) return;
  pairingReturn = null;
  if (
    code &&
    state &&
    code.length <= 4096 &&
    state.length <= 4096 &&
    query.getAll("code").length === 1 &&
    query.getAll("state").length === 1
  )
    pairingReturn = { code, state };
}
function FormFields({
  fields,
  prefix = "",
}: {
  fields: Field[];
  prefix?: string;
}) {
  const words: Record<string, string> = {
    username: tr("用户名", "Username"),
    password: tr("密码", "Password"),
    broker: tr("Broker 地址", "Broker address"),
    bridge_id: tr("桥接 ID", "Bridge ID"),
    topic_root: tr("主题根路径", "Topic root"),
    port: tr("端口", "Port"),
    host: tr("主机", "Host"),
    name: tr("名称", "Name"),
    api_base: tr("配对服务地址", "Pairing service URL"),
    code: tr("配对码", "Pairing code"),
    state: tr("配对状态", "Pairing status"),
    url: tr("回调地址", "Callback URL"),
    client_id: tr("客户端 ID", "Client ID"),
    client_secret: tr("客户端密钥", "Client secret"),
    url_text: tr("新页面的网址", "URL of the new page"),
    home_infos: tr("家庭", "Home"),
    area_name_rule: tr("区域命名规则", "Area naming rules"),
    advanced_options: tr("高级选项", "Advanced options"),
    next_step_id: tr("选择下一步", "Choose the next step"),
  };
  return (
    <>
      {fields.map((f) => {
        if (
          !f.name ||
          ["__proto__", "constructor", "prototype"].includes(f.name)
        )
          return null;
        const key = prefix ? prefix + "." + f.name : f.name;
        if (f.fields?.length)
          return (
            <fieldset key={key}>
              <legend>
                {f.label ||
                  words[f.name] ||
                  f.name
                    .replaceAll("_", " ")
                    .replace(/^./, (c) => c.toUpperCase())}
              </legend>
              <FormFields fields={f.fields} prefix={key} />
            </fieldset>
          );
        const title =
          f.label ||
          words[f.name] ||
          f.name.replaceAll("_", " ").replace(/^./, (c) => c.toUpperCase());
        if (f.multiple && f.options?.length) {
          return (
            <fieldset
              class="option-cards"
              key={key}
              data-required={f.required ? "yes" : undefined}
            >
              <legend>{title}</legend>
              {f.options.map((o) => {
                const value = typeof o === "string" ? o : o.value,
                  label = typeof o === "string" ? o : o.label;
                return (
                  <label key={value}>
                    <input
                      type="checkbox"
                      name={key}
                      value={value}
                      defaultChecked={
                        Array.isArray(f.default)
                          ? f.default.includes(value)
                          : value === f.default
                      }
                      onChange={(e) => {
                        const fieldset = e.currentTarget.closest("fieldset");
                        fieldset?.querySelector("input")?.setCustomValidity("");
                      }}
                    />
                    <span>{label}</span>
                  </label>
                );
              })}
            </fieldset>
          );
        }
        if (f.type === "boolean")
          return (
            <label class="check-label" key={key}>
              <input
                name={key}
                type="checkbox"
                defaultChecked={f.default === true}
              />
              {title}
            </label>
          );
        return (
          <label key={key}>
            {title}
            {!f.required && <small>{tr("可选", "Optional")}</small>}
            {f.options?.length ? (
              <select aria-label={title} name={key} required={f.required}>
                {!f.multiple && <option value="">{tr("请选择", "Select an option")}</option>}
                {f.options.map((o) => {
                  const value = typeof o === "string" ? o : o.value;
                  return (
                    <option
                      value={value}
                      selected={
                        f.default !== undefined && value === String(f.default)
                      }
                    >
                      {typeof o === "string" ? o : o.label}
                    </option>
                  );
                })}
              </select>
            ) : (
              <input
                name={key}
                required={f.required}
                type={
                  /password|secret|token|code|state|url/i.test(f.name) ||
                  f.type === "password"
                    ? "password"
                    : f.type === "number" || f.type === "integer"
                      ? "number"
                      : "text"
                }
                defaultValue={
                  f.type === "number" && typeof f.default === "number"
                    ? String(f.default)
                    : undefined
                }
                step={f.type === "number" ? "any" : undefined}
                autoComplete="off"
                spellcheck={false}
              />
            )}
          </label>
        );
      })}
    </>
  );
}
function read(form: HTMLFormElement, fields: Field[], prefix = ""): Args {
  const data: Args = Object.create(null);
  for (const f of fields) {
    if (!f.name || ["__proto__", "constructor", "prototype"].includes(f.name))
      continue;
    const key = prefix ? prefix + "." + f.name : f.name;
    if (f.fields?.length) {
      data[f.name] = read(form, f.fields, key);
      continue;
    }
    if (f.multiple && f.options?.length) {
      data[f.name] = new FormData(form).getAll(key).map(String);
      continue;
    }
    const el = form.elements.namedItem(key) as HTMLInputElement | null;
    if (!el) continue;
    if (f.type === "boolean") {
      data[f.name] = el.checked;
      continue;
    }
    if (el.value !== "")
      data[f.name] = el.type === "number" ? el.valueAsNumber : el.value;
  }
  return data;
}
function EntryForm({
  fields,
  submit,
  text,
  busyText,
  busy,
}: {
  fields: Field[];
  submit: (a: Args) => Promise<unknown>;
  text: string;
  busyText?: string;
  busy: boolean;
}) {
  const form = useRef<HTMLFormElement>(null);
  const required = tr("请至少选择一项。", "Select at least one option.");
  useLayoutEffect(() => {
    for (const input of form.current!.querySelectorAll<HTMLInputElement>("fieldset[data-required] input")) {
      if (input.validity.customError) input.setCustomValidity(required);
    }
  }, [required]);
  return (
    <form
      ref={form}
      onSubmit={async (e) => {
        e.preventDefault();
        if (busy) return;
        const el = e.currentTarget;
        for (const fs of el.querySelectorAll<HTMLFieldSetElement>(
          "fieldset[data-required]",
        )) {
          if (!fs.querySelector("input:checked")) {
            const first = fs.querySelector("input");
            first?.setCustomValidity(required);
            first?.reportValidity();
            return;
          }
        }
        const data = read(el, fields);
        el.reset();
        await submit(data);
      }}
    >
      <FormFields fields={fields} />
      <button class="primary wide" disabled={busy}>
        {busy && busyText ? (
          <>
            <RefreshCw size={15} class="spin" />
            {busyText}
          </>
        ) : (
          <>
            {text}
            <ArrowRight size={15} />
          </>
        )}
      </button>
    </form>
  );
}
// Match the literal callback before URL parsing can normalize paths or hosts.
// The gateway alone verifies the session's exact webhook and state.
function validCallback(url: string) {
  if (
    url.length > 4096 || new TextEncoder().encode(url).length > 4096 ||
    !/^http:\/\/homeassistant\.local:8123\/api\/webhook\/[A-Za-z0-9_-]{1,128}\?[^#;\s\\]+$/.test(url) ||
    /[\x00-\x20\x7f]|%(?![a-f\d]{2})/i.test(url)
  ) return false;
  const query = new URL(url).searchParams;
  return query.size === 2 && ["code", "state"].every((key) => {
    const value = query.get(key);
    return value && value.trim() && !/[\x00\r\n\ufffd]/.test(value);
  });
}

function XiaomiPaste({ busy, submit }: { busy: boolean; submit: (url: string) => void }) {
  const field = useRef<HTMLInputElement>(null);
  const [hint, setHint] = useState("");
  const [reading, setReading] = useState(false);
  const readID = useRef(0);
  const send = (url: string) => {
    const input = field.current;
    if (!input || input.disabled) return;
    ++readID.current;
    setReading(false);
    input.value = "";
    if (!validCallback(url)) {
      setHint("请复制小米登录后新页面的完整网址，再试一次。");
      return;
    }
    setHint("");
    submit(url);
  };
  const paste = async () => {
    if (busy || reading) return;
    const request = ++readID.current;
    setReading(true);
    try {
      const text = await navigator.clipboard.readText();
      // A permission prompt may outlive the step, or the LAN callback may win.
      if (request === readID.current) send(text);
    } catch {
      if (request === readID.current && field.current && !field.current.disabled) {
        setHint("浏览器未开放剪贴板权限，请直接在下方输入框按 Ctrl+V / ⌘V 粘贴。");
        field.current.focus();
      }
    } finally {
      if (request === readID.current && field.current) setReading(false);
    }
  };
  return (
    <form onSubmit={(e) => {
      e.preventDefault();
      if (field.current) send(field.current.value);
    }}>
      <p>{tr("登录后，即使新页面无法访问，也请复制地址栏的完整网址。", "After signing in, copy the full URL from the address bar, even if the new page won't load.")}</p>
      <p>{tr("Windows 按 Ctrl+L → Ctrl+C，macOS 按 ⌘L → ⌘C。", "On Windows, press Ctrl+L then Ctrl+C. On macOS, press ⌘L then ⌘C.")}</p>
      <p>{tr("仅提交到本地网关，请勿将网址发给 Agent 或他人。", "This URL goes only to your local gateway. Don't share it with your agent or anyone else.")}</p>
      <button class="primary wide" type="button" disabled={busy || reading} onClick={paste}>
        {tr("粘贴并继续", "Paste and continue")}
      </button>
      {hint && !busy && <p role="alert">{feedback(hint)}</p>}
      <label>
        {tr("新页面的网址", "URL of the new page")}
        <input
          ref={field}
          type="password"
          autoComplete="off"
          spellcheck={false}
          disabled={busy}
          required
          onPaste={(e) => {
            e.preventDefault();
            send(e.clipboardData?.getData("text/plain") ?? "");
          }}
        />
      </label>
      <button class="btn wide" disabled={busy}>
        {busy ? <><RefreshCw size={15} class="spin" />{tr("正在验证授权…", "Verifying authorization…")}</> : tr("提交网址", "Submit URL")}
      </button>
    </form>
  );
}

function LicenseDetails({
  license: l,
}: {
  license: NonNullable<View["license"]>;
}) {
  const href = safeLink(l.license_url);
  const notice =
    l.noncommercial_notice ===
    "This integration has non-commercial or personal-use restrictions. Review the original license."
      ? tr("此集成包含非商业或个人用途限制，安装前请审阅原始上游许可。", "This integration restricts use to personal or noncommercial purposes. Read the original license before installing.")
      : l.noncommercial_notice ===
          "Review the terms in the original upstream license before installation."
        ? tr("安装前请审阅原始上游许可条款。", "Read the original license terms before installing.")
        : l.noncommercial_notice;
  return (
    <>
      {notice && <p class="warning">{notice}</p>}
      <details class="license">
        <summary>
          {l.license === "Upstream Xiaomi license"
            ? tr("小米官方上游许可协议", "Xiaomi upstream license")
            : l.license || tr("查看安装许可", "View installation license")}
        </summary>
        <dl class="facts">
          {[
            [tr("上游仓库", "Source repository"), l.repository],
            [tr("固定提交", "Pinned commit"), l.commit],
            [tr("许可 SHA-256", "License SHA-256"), l.license_sha256],
          ].map(
            ([k, v]) =>
              v && (
                <div key={k}>
                  <dt>{k}</dt>
                  <dd>
                    <code>{v}</code>
                  </dd>
                </div>
              ),
          )}
        </dl>
        <pre>{l.license_text || tr("未提供许可正文", "License text unavailable")}</pre>
        {href && (
          <a href={href} target="_blank" rel="noreferrer noopener">
            {tr("查看上游许可", "View original license")} <ExternalLink size={13} />
          </a>
        )}
      </details>
    </>
  );
}
function Finish({ view, handoff }: { view: View; handoff: boolean }) {
  const [blocked, setBlocked] = useState(false);
  return (
    <>
      {!handoff && view.summary?.entry_id && (
        <div class="result-line" aria-live="polite">
          {typeof view.summary.device_count === "number" ? (
            <>
              {tr("新增设备", "Devices added")} <strong>{view.summary.device_count}</strong>
            </>
          ) : (
            tr("设备同步中，可回到 Agent 查看结果。", "Syncing devices. You can check the results with your agent.")
          )}
        </div>
      )}
      <button
        class="primary wide"
        onClick={() => {
          try {
            window.close();
          } finally {
            setBlocked(true);
          }
        }}
      >
        {tr("关闭此页面", "Close this page")}
      </button>
      {blocked && (
        <p role="status" class="close-hint">
          {tr("请直接关闭此标签页。", "Close this tab in your browser.")}
        </p>
      )}
      <a class="dashboard-link" href="/">
        {tr("打开仪表盘", "Open dashboard")}
      </a>
    </>
  );
}
const failureReasons = () => new Map([
  ["already_in_progress", tr("该账号已有未完成的接入流程，请重新发起授权。", "Setup is already in progress for this account. Restart authorization.")],
  ["already_configured", tr("该账号已接入当前网关，无需重复添加。", "This account is already connected to this gateway.")],
  ["oauth_aborted", tr("此次登录已取消。如需接入，请重新发起授权。", "Sign-in canceled. Restart authorization to connect.")],
  ["install_failed", tr("连接组件准备失败，请检查网络后重试。", "Couldn't prepare the connector. Check your network and try again.")],
  ["engine_unavailable", tr("网关暂时不可用，请检查网关状态后重试。", "Gateway unavailable. Check its status and try again.")],
  ["flow_aborted", tr("接入流程已结束，请重新发起授权。", "Setup ended. Restart authorization.")],
  ["upstream_error", tr("授权服务暂时不可用，请稍后重新发起授权。", "Authorization service unavailable. Try again later.")],
]);

export function AuthPage({ id }: { id: string }) {
  const [view, setView] = useState<View | null>(null),
    [error, setError] = useState(""),
    [busy, setBusy] = useState(false),
    [pendingAction, setPendingAction] = useState(""),
    [pairPreset, setPairPreset] = useState("app.seenzus.cn"),
    [region, setRegion] = useState("");
  const active = useRef(false);
  const generation = useRef(0);
  const refreshing = useRef<number | null>(null);
  const [pastedURL, setPastedURL] = useState<string>();
  const launchAfterProbe = useRef<string>();
  const mounted = useRef(true);
  const [isCallback] = useState(() => pairingReturn !== undefined);
  const viewSession = useCallback(async (ticket = generation.current) => {
    setError("");
    try {
      const v = await api<View>("session", { action: "view", session_id: id });
      if (mounted.current && generation.current === ticket) setView(v);
    } catch (e) {
      if (mounted.current && generation.current === ticket) setError(message(e));
    }
  }, [id]);
  useEffect(() => {
    mounted.current = true;
    if (!isCallback) void viewSession();
    else {
      const data = pairingReturn;
      pairingReturn = undefined;
      if (!data) setError("配对回跳参数无效，请返回发起配对的页面。");
      else
        api<View>("session", {
          action: "pairing_callback",
          session_id: id,
          ...data,
        })
          .then((v) => {
            if (mounted.current) setView(v);
          })
          .catch((e) => {
            if (mounted.current) setError(message(e));
          });
    }
    return () => {
      mounted.current = false;
    };
  }, [id, isCallback, viewSession]);
  const act = useCallback(
    async (action: string, data?: Args) => {
      if (!view || active.current) return;
      const background = action === "refresh";
      const ticket = background ? generation.current : ++generation.current;
      if (background) {
        if (refreshing.current === ticket) return;
        refreshing.current = ticket;
      } else {
        active.current = true;
        setBusy(true);
        setPendingAction(action);
      }
      const current = () => mounted.current && ticket === generation.current;
      setError("");
      try {
        const v = await api<View>("session", {
          action: "submit",
          session_id: id,
          input: { action, revision: view.revision, ...(data ? { data } : {}) },
        });
        if (current()) {
          if (action === "login" && v.stage === "xiaomi")
            launchAfterProbe.current = safeLink(v.authorization_url);
          if (action === "paste" && v.stage === "xiaomi" && !v.error)
            setPastedURL(v.authorization_url ?? "");
          else if (v.stage !== "xiaomi" || v.error) setPastedURL(undefined);
          setView(v);
          return v;
        }
      } catch (e) {
        if (!current()) return;
        if (e instanceof ApiError && e.code === "stale_revision")
          await viewSession(ticket);
        else {
          setPastedURL(undefined);
          setError(message(e));
        }
      } finally {
        if (background) {
          if (refreshing.current === ticket) refreshing.current = null;
        } else active.current = false;
        if (!background && current()) {
          setBusy(false);
          setPendingAction("");
        }
      }
    },
    [id, view, viewSession],
  );
  const stage =
    view &&
    (["completed", "failed", "expired"].includes(view.state)
      ? view.state
      : view.stage);
  const verifying = stage === "xiaomi" && !error && !view?.error &&
    (pendingAction === "paste" || view?.callback_received === true ||
      pastedURL === (view?.authorization_url ?? ""));
  const probing = stage === "xiaomi" && view?.callback_mode === "probing";
  const needsPaste = stage === "xiaomi" && view?.callback_mode === "manual";
  useEffect(() => {
    if (!launchAfterProbe.current || probing) return;
    const url = launchAfterProbe.current;
    launchAfterProbe.current = undefined;
    if (stage === "xiaomi" && !verifying && !error && !view?.error && !view?.callback_received &&
        view?.callback_mode === "auto" && view.authorization_url === url &&
        new URL(url).origin === "https://account.xiaomi.com") {
      try {
        window.open(url, "_blank", "noopener,noreferrer");
      } catch {
        // A direct link remains available when popups are blocked.
      }
    }
  }, [view, stage, probing, verifying, error]);
  useEffect(() => {
    if (
      error ||
      !stage ||
      !["oauth", "xiaomi", "pairing", "progress"].includes(stage)
    )
      return;
    const t = window.setInterval(() => {
      if (!document.hidden) void act("refresh");
    }, verifying ? 1000 : probing ? 500 : 4000);
    return () => clearInterval(t);
  }, [stage, act, error, verifying, probing]);
  const entryID = view?.summary?.entry_id;
  useEffect(() => {
    if (stage !== "completed" || !entryID || isCallback) return;
    let stopped = false,
      timer: number,
      remaining = 8;
    const poll = async () => {
      if (stopped) return;
      await viewSession();
      if (!stopped && --remaining > 0) timer = window.setTimeout(poll, 1000);
    };
    timer = window.setTimeout(poll, 1000);
    return () => {
      stopped = true;
      clearTimeout(timer);
    };
  }, [stage, entryID, isCallback, viewSession]);
  const stages: Record<string, [string, string]> = {
    start: [tr("开始授权", "Start authorization"), tr("确认后继续连接此账户。", "Confirm to connect this account.")],
    license: [tr("安装协议", "Installation license"), tr("请核对来源、版本并阅读原始许可。", "Check the source and version and read the original license.")],
    form: [tr("填写连接信息", "Connection details"), tr("这些信息将直接提交到本地网关。", "These details go directly to your local gateway.")],
    menu: [tr("选择接入方式", "Choose a setup method"), tr("选择集成提供的下一步。", "Select the next step for this integration.")],
    oauth: [tr("继续外部授权", "Continue authorization"), tr("在服务提供方完成授权，然后回到此页面。", "Finish authorization with the provider, then return here.")],
    xiaomi_login: [tr("登录小米账号", "Sign in to Xiaomi"), tr("选择米家账号所在的云地区。", "Select the cloud region for your Xiaomi Home account.")],
    xiaomi: [tr("在小米完成登录", "Finish signing in to Xiaomi"), tr("完成小米账号登录后，这里会自动更新。", "This page will update automatically after you sign in.")],
    agent_handoff: [tr("账号登录成功", "Signed in"), tr("请关闭此页面，回到 Agent 继续选择。", "Close this page and return to your agent to finish selecting devices.")],
    connector: [tr("连接 seenzus", "Connect seenzus"), tr("可选，用于远程控制、自动化和成员共享。选择配对环境，使用手机或本机浏览器授权。", "Optional. For control while away, automations and sharing with members. Choose a region and authorize on your phone or in this browser.")],
    pairing: [tr("完成配对", "Complete pairing"), tr("扫描二维码或打开配对链接，在服务提供方完成授权。", "Scan the QR code or open the pairing link, then authorize with the provider.")],
    progress: [tr("正在连接", "Connecting"), tr("网关正在等待集成完成设置。", "Waiting for the integration to finish setup.")],
    completed: [tr("授权已完成", "Authorization complete"), tr("可以关闭此页面，回到 Agent 继续。", "You can close this page and return to your agent.")],
    failed: [tr("授权未完成", "Authorization incomplete"), tr("请回到发起应用，重新开始授权。", "Return to the original app to restart authorization.")],
    expired: [tr("授权已过期", "Authorization expired"), tr("请回到发起应用，获取新的授权链接。", "Return to the original app for a new authorization link.")],
  };
  const [fallbackTitle, fallbackSub] =
    stages[stage || ""] ||
    (isCallback
      ? [
          tr("配对回跳", "Pairing callback"),
          error ? tr("请返回发起配对的设备查看当前状态。", "Check the status on the device where you started pairing.") : tr("正在验证配对结果…", "Verifying pairing…"),
        ]
      : [tr("账户授权", "Account authorization"), view ? tr("等待网关响应。", "Waiting for the gateway.") : tr("正在读取授权会话…", "Loading authorization session…")]);
  const translated =
    stage === "form" ||
    stage === "menu" ||
    stage === "progress";
  const title = (translated && view?.title) || fallbackTitle,
    sub = stage === "failed"
      ? failureReasons().get(view?.reason ?? "") ?? fallbackSub
      : needsPaste && !verifying
        ? tr("当前需要手动粘贴网址。请先登录小米账号，再回到这里继续。", "Manual paste is required. Sign in to Xiaomi first, then return here.")
        : probing
          ? tr("正在检查能否自动接收小米登录结果…", "Checking whether this gateway can receive the Xiaomi sign-in result automatically…")
          : (translated && view?.description) || fallbackSub;
  const domain = view?.domain || (view?.kind === "connector" ? "seenzus" : "");
  const friendly =
    domain === "xiaomi_home"
      ? tr("小米米家 · Xiaomi Home", "Xiaomi Home")
      : view?.name ||
        (
          { mqtt: "MQTT", seenzus: "seenzus", tod: tr("时段传感器", "Time of day") } as Record<
            string,
            string
          >
        )[domain] ||
        domain
          .split("_")
          .map((s) => s.charAt(0).toUpperCase() + s.slice(1))
          .join(" ");
  const go = (action: string, label: string) => (
    <button
      class="primary wide"
      disabled={busy}
      onClick={() => void act(action)}
    >
      {label}
      <ChevronRight size={16} />
    </button>
  );
  const integrationError =
    stage !== "failed" && typeof view?.error === "string"
      ? (
          {
            invalid_input: tr("请核对输入后重试。", "Check your input and try again."),
            authorization_failed: tr("授权未完成，请回到 Agent 重新发起。", "Authorization incomplete. Return to your agent and try again."),
            cancelled: tr("此次授权已取消。", "Authorization canceled."),
          } as Record<string, string>
        )[view.error] || view.error
      : "";
  const external = safeLink(view?.authorization_url);
  let body: ComponentChildren = null;
  if (view && stage)
    switch (stage) {
      case "start":
        body = go("start", tr("继续", "Continue"));
        break;
      case "license":
        body = (
          <>
            {view.license && <LicenseDetails license={view.license} />}{" "}
            {go("confirm", tr("接受许可并继续", "Accept license and continue"))}
          </>
        );
        break;
      case "xiaomi_login": {
        const selected =
          region || view.cloud_server || view.regions?.[0]?.value || "";
        body = (
          <>
            <label class="region-label">
              {tr("小米云地区", "Xiaomi cloud region")}
              <select
                value={selected}
                onChange={(e) => setRegion(e.currentTarget.value)}
              >
                {view.regions?.map((r) => (
                  <option value={r.value} key={r.value}>
                    {r.label}
                  </option>
                ))}
              </select>
            </label>
            {view.license && <LicenseDetails license={view.license} />}
            <p class="agreement">{tr("继续即表示你同意此集成的小米用户协议。", "By continuing, you agree to the Xiaomi user agreement for this integration.")}</p>
            <button
              class="primary wide"
              disabled={busy || !selected}
              onClick={() => void act("login", { cloud_server: selected })}
            >
              {busy
                ? tr("正在准备登录…", "Preparing sign-in…")
                : view.license
                  ? tr("同意许可并前往小米登录", "Accept license and sign in to Xiaomi")
                  : tr("前往小米登录", "Sign in to Xiaomi")}
              <ArrowRight size={16} />
            </button>
          </>
        );
        break;
      }
      case "form":
        body = (
          <EntryForm
            key={view.revision}
            fields={view.fields || []}
            busy={busy}
            text={tr("提交并继续", "Submit and continue")}
            submit={(d) => act("submit", d)}
          />
        );
        break;
      case "menu":
        body = (
          <div class="stack">
            {(
              view.menu_options ||
              view.options?.map((value) => ({
                value,
                label: value.replaceAll("_", " "),
              }))
            )?.map(({ value, label }) => (
              <button
                class="btn"
                disabled={busy}
                onClick={() => void act("submit", { next_step_id: value })}
              >
                {label}
                <ChevronRight size={14} />
              </button>
            ))}
          </div>
        );
        break;
      case "oauth":
      case "xiaomi":
      case "pairing":
        body = (
          <>
            {needsPaste && view.callback_reason === "lan_conflict" && (
              <p class="warning" role="alert">
                {tr("检测到局域网内可能已有另一台 Home Assistant，授权回跳可能发送到其他设备，请确认网络环境后再继续。", "Another gateway may be running on this network. The authorization response could go to a different device. Check your network before continuing.")}
              </p>
            )}
            {external && !probing && (
              <>
                {stage === "pairing" && <QR url={external} />}
                <a class="primary wide" href={external} target="_blank" rel="noreferrer noopener">
                  {stage === "xiaomi" ? tr("打开小米登录页", "Open Xiaomi sign-in") : tr("打开授权页面", "Open authorization page")}{" "}
                  <ExternalLink size={15} />
                </a>
              </>
            )}
            {stage === "xiaomi" && !probing && (
              <details class="fallback-login" open={needsPaste}>
                <summary>{needsPaste ? tr("粘贴登录后的网址", "Paste the URL after signing in") : tr("登录后新页面无法访问？", "Can't open the page after signing in?")}</summary>
                <XiaomiPaste
                  key={view.authorization_url}
                  busy={busy || verifying || !!view.callback_received}
                  submit={(url) => void act("paste", { url })}
                />
              </details>
            )}
            <button
              class="btn wide"
              disabled={busy}
              onClick={() => void act("refresh")}
            >
              <RefreshCw size={15} />
              {tr("检查授权状态", "Check authorization status")}
            </button>
          </>
        );
        break;
      case "connector":
        body = (
          <form onSubmit={(e) => {
            e.preventDefault();
            void act("pair", { api_base: "https://" + pairPreset + "/api/seenzus" });
          }}>
            <label>
              {tr("配对环境", "Pairing environment")}
              <select value={pairPreset} onChange={(e) => setPairPreset(e.currentTarget.value)}>
                <option value="app.seenzus.cn">{tr("国内正式 · app.seenzus.cn", "China · app.seenzus.cn")}</option>
                <option value="seenzus.ai">{tr("境外正式 · seenzus.ai", "Global · seenzus.ai")}</option>
              </select>
            </label>
            <SyncScope />
            <button class="primary" disabled={busy}>
              {tr("确认连接", "Confirm connection")}
            </button>
            <a class="btn" href="/">
              {tr("暂不连接", "Not now")}
            </a>
          </form>
        );
        break;
      case "progress":
        body = (
          <button
            class="btn wide"
            disabled={busy}
            onClick={() => void act("refresh")}
          >
            <RefreshCw size={14} />
            {tr("刷新进度", "Refresh status")}
          </button>
        );
        break;
      case "agent_handoff":
      case "completed":
        body = <Finish view={view} handoff={stage === "agent_handoff"} />;
        break;
      case "expired":
      case "failed":
        body = (
          <a class="btn wide" href="/">
            {tr("打开仪表盘", "Open dashboard")} <ArrowRight size={16} />
          </a>
        );
        break;
    }
  return (
    <div class="gate">
      <div class="gate-head">
        <Brand />
        <div class="gate-actions">
          <LangToggle />
          <Theme />
        </div>
      </div>
      <main class="gate-main">
        <div
          class={
            "gate-card auth-card " +
            (["completed", "agent_handoff"].includes(stage || "")
              ? "auth-success"
              : "")
          }
        >
          {domain && (
            <div class="auth-brand">
              <BrandIcon domain={domain} name={friendly} />
              <strong>{friendly}</strong>
            </div>
          )}
          {["completed", "agent_handoff"].includes(stage || "") && (
            <span class="done-icon">
              <CircleCheck size={36} />
            </span>
          )}
          <h1>{title}</h1>
          <p>{sub}</p>
          {error ? <Notice text={error} /> : integrationError && <p class="notice" role="alert">{integrationError}</p>}
          {(pendingAction || verifying) && (
            <div class="auth-loading" role="status" aria-live="polite">
              <RefreshCw size={15} class="spin" />
              <span>
                {verifying
                  ? tr("正在验证小米授权并同步家庭列表，请稍候…", "Verifying Xiaomi authorization and syncing homes…")
                  : pendingAction === "login"
                    ? view?.license
                      ? tr("首次接入，正在准备连接组件（约需 15–25 秒），请稍候…", "Preparing the connector for first use. This takes about 15–25 seconds.")
                      : tr("正在准备小米登录页，请稍候…", "Preparing Xiaomi sign-in…")
                    : pendingAction === "confirm"
                      ? tr("正在安装并初始化集成，请稍候…", "Installing and starting the integration…")
                      : tr("正在提交到网关，请稍候…", "Sending to the gateway…")}
              </span>
            </div>
          )}
          {error && !isCallback && (
            <button class="btn" onClick={() => void viewSession()}>
              {tr("重新读取会话", "Reload session")}
            </button>
          )}
          {body}
          {view?.expires_at &&
            !["completed", "failed", "expired"].includes(stage || "") && (
              <div class="session-foot">
                <Clock3 size={13} /> {tr("到期时间", "Expires")} {date(view.expires_at)}
              </div>
            )}
        </div>
        <span class="gate-host">
          <ShieldCheck size={14} />
          {location.host}
        </span>
      </main>
    </div>
  );
}
