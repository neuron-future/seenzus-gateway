import { feedback, toggleLanguage, tr } from "./i18n";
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
import { api, message, type Scope } from "./api";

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
export function Login({
  done,
  notice = "",
}: {
  done: (scope: Scope) => void;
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
          <h1>{tr("登录网关", "Sign in to gateway")}</h1>
          <p>
            {tr("在已配置此网关的终端运行", "On a terminal configured for this gateway, run")} <code>seenzus-gateway ui</code>{tr("，或让你的 Agent 生成一次性登录链接。", ", or ask your agent for a one-time sign-in link.")}
          </p>
          <Notice text={notice} />
          <details class="token-login">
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
          </details>
        </div>
        <span class="gate-host">
          <Radio size={13} />
          {location.host}
        </span>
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
