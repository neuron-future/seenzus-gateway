import { tr, useLang } from "./i18n";
import { render } from "preact";
import { useEffect, useRef, useState } from "preact/hooks";
import { api, ApiError, message, type Scope } from "./api";
import { AuthPage, consumePairingReturn } from "./auth";
import { Dashboard } from "./dashboard";
import { Brand, LangToggle, Login, Notice, Theme, type OwnerState } from "./ui";
import "./style.css";
import "./workspace.css";

const loopback = ["127.0.0.1", "localhost", "[::1]"].includes(location.hostname);
const authID = location.pathname.match(/^\/auth\/([\w-]+)$/)?.[1];
function takeTicket() {
  const f = new URLSearchParams(location.hash.slice(1));
  if (!f.has("ticket")) return null;
  history.replaceState(null, "", location.pathname + location.search);
  return f.getAll("ticket").length === 1 ? f.get("ticket") : "";
}
let ticket = takeTicket();
if (authID) consumePairingReturn(location.search);
function App() {
  const lang = useLang();
  const [owner, setOwner] = useState<OwnerState>();
  useEffect(() => {
    if (owner?.name) document.title = owner.name + " · " + location.host;
  }, [owner?.name, lang]);
  const mayBootstrap = useRef(true);
  const [scope, setScope] = useState<Scope | null | undefined>(undefined),
    [error, setError] = useState(""),
    [attempt, retry] = useState(0);
  useEffect(() => {
    const ctrl = new AbortController();
    setError("");
    let explicitTicket = false;
    const open = async () => {
      const state = await api<OwnerState>("owner-state", {}, ctrl.signal).catch((e) => {
        // Older token-only and reverse-proxy dashboards have no owner endpoint.
        if (e instanceof ApiError && ([401, 403, 404].includes(e.status) ||
          (ticket !== null && loopback && e.code === "owner_unavailable"))) return undefined;
        throw e;
      });
      if (ctrl.signal.aborted) return { scope: null };
      setOwner(state);
      if (ticket !== null) {
        explicitTicket = true;
        const value = ticket;
        ticket = null;
        mayBootstrap.current = false;
        if (!/^[0-9a-f]{64}$/.test(value))
          throw new ApiError(
            403,
            "ticket_invalid",
            "登录链接无效，请重新运行 seenzus-gateway ui。",
          );
        return api<{ scope: Scope }>(
          "ticket-login",
          { ticket: value },
          ctrl.signal,
        );
      }
      if (state?.pending) return { scope: null };
      try {
        return await api<{ scope: Scope }>("me", {}, ctrl.signal);
      } catch (e) {
        if (e instanceof ApiError && e.status === 401 && state && state.phase !== "login") {
          const fresh = await api<OwnerState>("owner-state", {}, ctrl.signal);
          if (ctrl.signal.aborted) return { scope: null };
          setOwner(fresh);
          if (fresh.pending || fresh.phase === "login") return { scope: null };
        }
        if (
          !(e instanceof ApiError) ||
          e.status !== 401 ||
          !mayBootstrap.current ||
          state?.phase === "login" ||
          !loopback
        )
          throw e;
        mayBootstrap.current = false;
        return api<{ scope: Scope }>("local-bootstrap", {}, ctrl.signal);
      }
    };
    open()
      .then((v) => { if (!ctrl.signal.aborted) setScope(v.scope); })
      .catch((e) => {
        if (ctrl.signal.aborted) return;
        if (e instanceof ApiError && [400, 401, 403, 404].includes(e.status)) {
          setScope(null);
          if (explicitTicket) setError("登录链接已失效，请重新运行 seenzus-gateway ui。");
        } else setError(message(e));
      });
    return () => ctrl.abort();
  }, [attempt]);
  useEffect(() => {
    const changed = () => {
      mayBootstrap.current = false;
      setScope(undefined);
      retry((n) => n + 1);
    };
    const link = () => {
      const next = takeTicket();
      if (next === null) return;
      ticket = next;
      setScope(undefined);
      retry((n) => n + 1);
    };
    window.addEventListener("hashchange", link);
    window.addEventListener("seenzus-gateway:expired", changed);
    window.addEventListener("seenzus-gateway:session-changed", changed);
    return () => {
      window.removeEventListener("hashchange", link);
      window.removeEventListener("seenzus-gateway:expired", changed);
      window.removeEventListener("seenzus-gateway:session-changed", changed);
    };
  }, []);
  const logout = async () => {
    try {
      await api("logout", {});
      setScope(null);
    } catch (e) {
      setError(message(e));
    }
  };
  if (scope === null)
    return (
      <Login
        owner={owner}
        onOwner={setOwner}
        notice={error}
        done={(v, claimed) => {
          if (claimed && owner) setOwner({ ...owner, pending: false, phase: "login", legacy: false });
          setError("");
          setScope(v);
        }}
      />
    );
  if (scope === undefined || error)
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
          <section class="gate-card">
            {error ? (
              <>
                <Notice text={error} />
                <button class="btn" onClick={() => retry((x) => x + 1)}>
                  {tr("重新连接", "Reconnect")}
                </button>
              </>
            ) : (
              <p role="status">{tr("正在连接网关…", "Connecting to the gateway…")}</p>
            )}
          </section>
        </main>
      </div>
    );
  if (authID && scope !== "admin")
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
          <section class="gate-card">
            <h1>{tr("需要管理员授权", "Administrator access required")}</h1>
            <p>{tr("当前使用只读凭据登录。请切换至此网关的管理员账号继续。", "You signed in with read-only access. Switch to an administrator account for this gateway to continue.")}</p>
            <button class="primary wide" onClick={logout}>
              {tr("切换账号", "Switch account")}
            </button>
          </section>
        </main>
      </div>
    );
  return authID ? (
    <AuthPage id={authID} />
  ) : (
    <Dashboard scope={scope} gatewayName={owner?.name}
      logout={loopback && scope === "admin" && owner?.phase !== "login" ? undefined : logout} />
  );
}
render(<App />, document.getElementById("app")!);
