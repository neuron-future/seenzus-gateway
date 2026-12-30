import { faultMessage, feedback, toggleLanguage, tr } from "./i18n";
import type { ComponentChildren } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import {
  ArrowLeft,
  Box,
  Check,
  Copy,
  LockKeyhole,
  LogIn,
  Moon,
  Radio,
  Sun,
  X,
} from "lucide-preact";
import { api, ApiError, message, type Scope } from "./api";

export function Brand() {
  return (
    <span class="brand" lang="en">
      <span class="brand-mark" aria-hidden="true">
        <i />
        <i />
        <i />
      </span>
      seenzus-gateway
    </span>
  );
}
export function Dot({
  tone = "muted",
}: {
  tone?: "good" | "bad" | "warn" | "muted";
}) {
  return <i class={"dot " + tone} aria-hidden="true" />;
}
export function Empty({ children }: { children: ComponentChildren }) {
  return (
    <div class="empty">
      <Box size={24} />
      <span>{children}</span>
    </div>
  );
}
export function Notice({ text }: { text: string }) {
  return text ? (
    <p class="notice" role="alert">
      {feedback(text)}
    </p>
  ) : null;
}
export function LangToggle() {
  const label = tr("切换到英文", "Switch to Chinese");
  return (
    <button type="button" class="icon-btn lang-toggle" aria-label={label}
      title={label} onClick={toggleLanguage}>
      <span lang={tr("en", "zh-CN")}>{tr("EN", "中")}</span>
    </button>
  );
}

const themeKey = "seenzus-gateway.theme";
try {
  const t = localStorage.getItem(themeKey);
  if (t === "dark" || t === "light") document.documentElement.dataset.theme = t;
} catch {}
export function Theme() {
  const [dark, set] = useState(() =>
    document.documentElement.dataset.theme
      ? document.documentElement.dataset.theme === "dark"
      : matchMedia("(prefers-color-scheme: dark)").matches,
  );
  useEffect(() => {
    const media = matchMedia("(prefers-color-scheme: dark)");
    const change = () => {
      if (!document.documentElement.dataset.theme) set(media.matches);
    };
    media.addEventListener("change", change);
    return () => media.removeEventListener("change", change);
  }, []);
  return (
    <button
      class="icon-btn"
      aria-label={dark ? tr("切换浅色外观", "Switch to light mode") : tr("切换深色外观", "Switch to dark mode")}
      title={dark ? tr("浅色外观", "Light mode") : tr("深色外观", "Dark mode")}
      onClick={() => {
        document.documentElement.dataset.theme = dark ? "light" : "dark";
        try {
          localStorage.setItem(themeKey, dark ? "light" : "dark");
        } catch {}
        set(!dark);
      }}
    >
      {dark ? <Sun size={16} /> : <Moon size={16} />}
    </button>
  );
}
export type OwnerState = {
  phase: "migration" | "setup" | "login" | "locked";
  name: string;
  legacy: boolean;
  pending: boolean;
};

function OwnerForm({ state, done, onOwner }: {
  state: OwnerState;
  done: (scope: Scope, claimed?: boolean) => void;
  onOwner: (state: OwnerState) => void;
}) {
  const [busy, setBusy] = useState(false);
  const [error, setError] = useState("");
  const setup = state.phase !== "login";
  const [username, setUsername] = useState("owner");
  if (state.phase === "locked")
    return <p>{tr("只读模式无法设置本地密码，请联系网关管理员。", "Ask the gateway administrator to enable setup outside read-only mode.")}</p>;
  return <>
    {setup && <p>
      {state.phase === "migration" && tr("补设密码会保留设备、集成和绑定。", "Setup keeps your devices, integrations and pairing. ")}
      {state.pending
        ? tr("请输入完整的 26 位确认码，勿填 6 位短码。预置码从首次初始化起 24 小时内有效。", "Enter the complete 26-character code, not a six-digit code. Preinstalled codes expire 24 hours after initialization.")
        : tr("本机尚未签发确认码或确认码已过期。", "No active setup code. The code may have expired.")}
      {" "}{tr("如需新码，请在网关主机对应数据目录的管理终端运行", "For a new code, run this in a trusted terminal for this gateway")}{" "}
      <code>seenzus-gateway owner-code</code>{tr("。新码 5 分钟内有效，旧码立即失效。", ". The new code replaces the previous one and expires in five minutes.")}
    </p>}
    <form class="owner-form" onSubmit={async (e) => {
      e.preventDefault();
      if (busy) return;
      const form = e.currentTarget;
      const fields = new FormData(form);
      const password = String(fields.get("password"));
      const code = String(fields.get("code") ?? "").trim();
      if (!/^[A-Za-z][A-Za-z0-9._-]{0,31}$/.test(String(fields.get("username")))) {
        setError(faultMessage("owner_username"));
        return;
      }
      if (setup && !/^[a-zA-Z2-7]{26}$/.test(code)) {
        setError(faultMessage("owner_code_format"));
        return;
      }
      if ((setup && [...password.replace(/^\p{White_Space}+|\p{White_Space}+$/gu, "")].length < 12) ||
          new TextEncoder().encode(password).length > 512) {
        setError(faultMessage("owner_password"));
        return;
      }
      if (setup && password !== fields.get("confirm")) {
        setError(faultMessage("password_mismatch"));
        return;
      }
      setBusy(true);
      setError("");
      try {
        const result = await api<{scope: Scope}>(setup ? "owner-setup" : "owner-login", {
          username: fields.get("username"), password, remember: fields.has("remember"),
          ...(setup ? {code} : {}),
        });
        form.reset();
        done(result.scope, true);
      } catch (err) {
        // Another origin may already have completed enrollment.
        if (setup && err instanceof ApiError && err.status === 401) {
          const fresh = await api<OwnerState>("owner-state", {}).catch(() => null);
          if (fresh && form.isConnected) {
            onOwner(fresh);
            if (fresh.phase === "login") return;
          }
        }
        setError(message(err));
      } finally {
        setBusy(false);
      }
    }}>
      <label>{tr("本地管理员账号", "Local administrator")}
        <input name="username" autoComplete="username" autoCapitalize="none" spellcheck={false}
          value={username} onInput={e => setUsername(e.currentTarget.value)} required />
        {setup && <small>{faultMessage("owner_username")}</small>}
      </label>
      {setup && <label>{tr("一次性确认码", "One-time setup code")}
        <input name="code" autoComplete="one-time-code" required spellcheck={false}
          placeholder={tr("26 位 Base32，字母和数字 2–7", "26 Base32 characters (A–Z, 2–7)")} />
      </label>}
      <label>{setup ? tr("新密码（至少 12 个字符）", "New password (at least 12 characters)") : tr("本地密码", "Local password")}
        <input name="password" type="password" autoComplete={setup ? "new-password" : "current-password"} required minLength={setup ? 12 : undefined} />
      </label>
      {setup && <label>{tr("确认新密码", "Confirm new password")}
        <input name="confirm" type="password" autoComplete="new-password" required />
      </label>}
      <label class="remember"><input name="remember" type="checkbox" />
        {tr("在此浏览器记住登录，最长 7 天", "Remember this browser for up to 7 days")}
      </label>
      <Notice text={error} />
      <button class="primary wide" disabled={busy}>
        <LogIn size={16} />
        {busy ? tr("正在验证…", "Verifying…") : setup ? tr("设置密码并登录", "Set password and sign in") : tr("登录网关", "Sign in to gateway")}
      </button>
    </form>
    {!setup && <details><summary>{tr("忘记密码？", "Forgot password?")}</summary>
      <p>{tr("请联系宿主管理员核对备份。恢复出厂会清除网关数据，不能用确认码重置密码。", "Ask the host administrator to verify backups. A factory reset erases gateway data. Setup codes cannot reset a password.")}</p>
    </details>}
  </>;
}

export function Login({
  done,
  owner,
  onOwner,
  notice = "",
}: {
  done: (scope: Scope, claimed?: boolean) => void;
  owner?: OwnerState;
  onOwner: (state: OwnerState) => void;
  notice?: string;
}) {
  const [busy, setBusy] = useState(false),
    [error, setError] = useState("");
  const ref = useRef<HTMLInputElement>(null);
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
        <div class="gate-card">
          <span class="gate-icon">
            <LockKeyhole size={26} />
          </span>
          <h1>{owner?.phase === "migration" ? tr("升级本地登录", "Upgrade local sign-in") :
            owner?.phase === "setup" ? tr("设置本地管理员", "Set up local owner") : tr("登录网关", "Sign in to gateway")}</h1>
          {owner && <p class="gateway-id"><strong>{owner.name}</strong><code>{location.host}</code></p>}
          {!owner && <p>
            {tr("在已配置此网关的终端运行", "On a terminal configured for this gateway, run")} <code>seenzus-gateway ui</code>{tr("，或让你的 Agent 生成一次性登录链接。", ", or ask your agent for a one-time sign-in link.")}
          </p>}
          <Notice text={notice} />
          {owner && <OwnerForm key={owner.phase} state={owner} done={done} onOwner={onOwner} />}
          {(!owner || owner.legacy) && <details class="token-login">
            <summary>{tr("使用网关访问令牌", "Use a gateway access token")}</summary>
            <form
              onSubmit={async (e) => {
                e.preventDefault();
                if (busy || !ref.current?.value.trim()) return;
                setBusy(true);
                setError("");
                try {
                  const v = await api<{ scope: Scope }>("login", {
                    token: ref.current.value.trim(),
                  });
                  ref.current.value = "";
                  done(v.scope);
                } catch (err) {
                  setError(message(err));
                } finally {
                  setBusy(false);
                }
              }}
            >
              <label>
                {tr("网关访问令牌", "Gateway access token")}
                <input
                  type="password"
                  required
                  ref={ref}
                  autoComplete="off"
                  spellcheck={false}
                  placeholder={tr("输入访问令牌", "Enter access token")}
                />
              </label>
              <Notice text={error} />
              <button class="primary wide" disabled={busy}>
                <LogIn size={16} />
                {busy ? tr("正在登录…", "Signing in…") : tr("登录网关", "Sign in to gateway")}
              </button>
            </form>
          </details>}
        </div>
        {!owner && <span class="gate-host">
          <Radio size={13} />
          {location.host}
        </span>}
      </main>
    </div>
  );
}
export function Modal({
  title,
  close,
  children,
  drawer = false,
}: {
  title: string;
  close: () => void;
  children: ComponentChildren;
  drawer?: boolean;
}) {
  const ref = useRef<HTMLDialogElement>(null);
  useEffect(() => {
    const d = ref.current;
    d?.showModal();
    return () => d?.close();
  }, []);
  return (
    <dialog
      ref={ref}
      class={drawer ? "sheet" : "modal"}
      onCancel={(e) => {
        e.preventDefault();
        close();
      }}
      onClick={(e) => {
        if (e.target === e.currentTarget) {
          const r = e.currentTarget.getBoundingClientRect();
          if (
            e.clientX < r.left ||
            e.clientX > r.right ||
            e.clientY < r.top ||
            e.clientY > r.bottom
          )
            close();
        }
      }}
      aria-label={title}
    >
      <header class="modal-head">
        <h2>{title}</h2>
        <button aria-label={tr("关闭", "Close")} class="icon-btn" onClick={close}>
          <X size={18} />
        </button>
      </header>
      <div class="modal-body">{children}</div>
    </dialog>
  );
}
export function CopyButton({
  value,
  label = tr("复制", "Copy"),
}: {
  value: string;
  label?: string;
}) {
  const [status, set] = useState("");
  const timer = useRef<number>();
  useEffect(() => () => clearTimeout(timer.current), []);
  async function copy() {
    try {
      await navigator.clipboard.writeText(value);
      set("copied");
    } catch {
      set("manual");
    }
    clearTimeout(timer.current);
    timer.current = window.setTimeout(() => set(""), 2000);
  }
  return (
    <button class="btn small" onClick={copy}>
      {status === "copied" ? <Check size={14} /> : <Copy size={14} />}{" "}
      {status === "copied" ? tr("已复制", "Copied") : status ? tr("请手动复制", "Copy manually") : label}
    </button>
  );
}
export function Switch({
  value,
  disabled,
  onChange,
  label,
}: {
  value: boolean;
  disabled?: boolean;
  onChange: () => void;
  label: string;
}) {
  return (
    <button
      role="switch"
      class={"switch " + (value ? "on" : "")}
      aria-checked={value}
      aria-label={label}
      disabled={disabled}
      onClick={onChange}
    >
      <i />
    </button>
  );
}
export function Back({ go }: { go: () => void }) {
  return (
    <button class="mobile-back" onClick={go}>
      <ArrowLeft size={16} /> {tr("返回网关", "Back to gateway")}
    </button>
  );
}
