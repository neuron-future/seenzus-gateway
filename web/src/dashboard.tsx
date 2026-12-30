import { tr } from "./i18n";
import { useCallback, useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import {
  ArrowRight,
  Blocks,
  ChevronRight,
  CircleAlert,
  LayoutDashboard,
  Link2,
  LogOut,
  Menu,
  MemoryStick,
  Plus,
  RefreshCw,
  Server,
  ShieldCheck,
  Terminal,
  Trash2,
} from "lucide-preact";
import {
  command,
  health,
  message,
  serviceName,
  startSession,
  unhealthy,
  type Account,
  type Device,
  type Scope,
  type Service,
  type Status,
} from "./api";
import { belongs, Devices } from "./devices";
import {
  AccessPanel,
  AgentGuide,
  Confirm,
  LogsPanel,
  removalReason,
  ServicePanel,
  type Confirmation,
} from "./manage";
import { UpdateCard } from "./update";
import { BrandIcon } from "./brand-icon";
import { Back, Brand, Dot, LangToggle, Notice, Switch, Theme } from "./ui";

export function Dashboard({
  scope,
  logout,
  gatewayName,
}: {
  scope: Scope;
  gatewayName?: string;
  logout?: () => void;
}) {
  const [selection, setSelection] = useState(
      location.hash === "#pair" ? "access" : "all",
    ),
    [pairRequest, setPairRequest] = useState(location.hash === "#pair" ? 1 : 0),
    [nav, setNav] = useState(false),
    [status, setStatus] = useState<Status>(),
    [updateOpen, setUpdateOpen] = useState(false),
    [checkRequest, setCheckRequest] = useState(0),
    lastCheckClick = useRef(-Infinity),
    [restarting, setRestarting] = useState(""),
    [devices, setDevices] = useState<Device[]>([]),
    [inventoryReady, setReady] = useState(false),
    [error, setError] = useState(""),
    [commandError, setCommandError] = useState(""),
    [removal, setRemoval] = useState<{ removal_sync?: string; removal_reason?: string }>(),
    [busy, setBusy] = useState(false),
    [agentGuideOpen, setAgentGuideOpen] = useState(false),
    [confirm, setConfirm] = useState<Confirmation | null>(null),
    [revision, setRevision] = useState(0),
    [tick, setTick] = useState(0);
  const openAgentGuide = () => setAgentGuideOpen(true),
    closeAgentGuide = () => setAgentGuideOpen(false);
  const advance = () => setRevision((n) => n + 1),
    refresh = () => setTick((n) => n + 1);
  const admin = scope === "admin",
    update = status?.update,
    version = update?.current_version ? "v" + update.current_version : "",
    hasUpdate =
      update?.latest_version &&
      ((update.mode === "native" && update.state === "ready") ||
        ((update.mode === "notify_only" || update.manual_install_required) && update.state === "available")),
    services = status?.services || [],
    accounts = (status?.integrations || []).map((a) => {
      const owner = a.managed_by_service ||
        services.find((s) => s.entry_id && s.entry_id === a.entry_id)?.name;
      const managed =
        (owner === "mosquitto" && a.domain === "mqtt") ||
        (owner === "matter-server" && a.domain === "matter");
      return { ...a, managed_by_service: managed ? owner : undefined };
    }),
    conn = status?.connector,
    identity = status?.dashboard?.name || gatewayName,
    account = accounts.find((a) => "account:" + a.entry_id === selection),
    svc = services.find((s) => "service:" + s.name === selection);
  useLayoutEffect(() => {
    if (identity) document.title = identity + " · " + location.host;
  });
  useLayoutEffect(() => {
    // The new daemon has a fresh session store. Don't let a status 401
    // unmount the dashboard before the unauthenticated restart check finishes.
    if (restarting) return;
    const c = new AbortController();
    let timer: number;
    async function read() {
      setBusy(true);
      let statusError = "", deviceError = "", poolReady = false;
      await Promise.all([
        command<Status>("gateway", "status", { section: "all" }, c.signal)
          .then((value) => {
            if (c.signal.aborted) return;
            poolReady = !!value.pool?.ready;
            setStatus(value);
            setConfirm((item) => item?.localUnbind &&
              (!value.connector?.bound || value.connector.bridge_id !== item.localUnbind.bridgeID ||
                value.connector.binding_id !== item.localUnbind.bindingID)
              ? null : item);
          })
          .catch((e) => {
            if (c.signal.aborted) return;
            statusError = message(e);
            // A successful device list cannot confirm the current binding or catalog.
            setStatus((prev) => prev && { ...prev, connector: undefined });
            setConfirm((item) => item?.localUnbind ? null : item);
          }),
        command<Device[]>("device", "list", {}, c.signal)
          .then((value) => {
            if (c.signal.aborted) return;
            setDevices(value || []);
            setReady(true);
          })
          .catch((e) => {
            if (c.signal.aborted) return;
            setReady(false);
            deviceError = message(e);
          }),
      ]);
      if (c.signal.aborted) return;
      setError([statusError, poolReady && deviceError].filter(Boolean).join(" "));
      advance();
      setBusy(false);
      timer = window.setTimeout(() => {
        if (!document.hidden) void read();
      }, 12000);
    }
    const visible = () => {
      if (!document.hidden) refresh();
    };
    document.addEventListener("visibilitychange", visible);
    void read();
    return () => {
      c.abort();
      clearTimeout(timer);
      document.removeEventListener("visibilitychange", visible);
    };
  }, [tick, restarting]);
  useEffect(() => {
    const link = () => {
      if (location.hash === "#pair") {
        setSelection("access");
        setNav(false);
        setPairRequest((n) => n + 1);
      }
    };
    window.addEventListener("hashchange", link);
    return () => window.removeEventListener("hashchange", link);
  }, []);
  const select = useCallback((v: string) => {
    if (location.hash === "#pair") {
      history.replaceState(null, "", location.pathname + location.search);
      setPairRequest(0);
    }
    setSelection(v);
    setNav(false);
    setCommandError("");
  }, []);
  function toggle(s: Service) {
    setConfirm({
      title: () => (s.enabled ? tr("停用 ", "Disable ") : tr("启用 ", "Enable ")) + serviceName(s.name),
      description: () => s.enabled
        ? tr("依赖此服务的设备可能暂时离线。", "Devices that depend on this service may go offline temporarily.")
        : tr("网关将启动此服务并准备连接。", "The gateway will start the service and prepare the connection."),
      label: () => s.enabled ? tr("确认停用", "Confirm disable") : tr("确认启用", "Confirm enable"),
      run: async () => {
        await command("service", s.enabled ? "disable" : "enable", {
          id: s.name,
          yes: true,
        });
        refresh();
      },
    });
  }
  const reauth = (a: Account) =>
    void startSession({
      kind: "reauth",
      entry_id: a.entry_id,
      domain: a.domain,
    }).catch((e) => setCommandError(message(e)));
  const remove = (a: Account) =>
    setConfirm({
      title: () => tr("移除集成账号", "Remove integration account"),
      description: () => tr("「", "“") + a.title + tr("」和其提供的设备将从网关移除。", "” and its devices will be removed from the gateway.") +
        (conn?.bound && conn.catalog_removal_enabled === false ? removalReason(conn.catalog_removal_reason) : ""),
      label: () => tr("确认移除", "Confirm removal"),
      run: async () => {
        const result = await command<NonNullable<typeof removal>>("integration", "remove", { id: a.entry_id, yes: true });
        setRemoval(result);
        select("all");
        refresh();
      },
    });
  const alerts = accounts.filter(unhealthy);
  const manage = (a: Account) => select("service:" + a.managed_by_service);
  const tabs = (v: string) => "nav-btn " + (v === selection ? "selected" : "");
  return (
    <div class={"shell " + (nav ? "show-nav" : "show-detail")}>
      <header class="topbar">
        <div class="top-inner">
          <a href="/" aria-label={tr("seenzus-gateway 首页", "seenzus-gateway home")}>
            <Brand />
          </a>
          <span class="brand-rule" />
          <span class="top-title">{tr("本地网关", "Local Gateway")}</span>
          <div class="telemetry">
            <span title={tr("引擎状态", "Engine status")}>
              <Dot tone={status?.engine?.managed ? "good" : "muted"} />
              {tr("引擎", "Engine")}{" "}
              {status ? (status.engine?.managed ? tr("运行中", "Running") : tr("已停止", "Stopped")) : "—"}
            </span>
            <span title={tr("Go 运行时内存", "Go runtime memory")} aria-label={tr("Go 运行时内存", "Go runtime memory")}>
              <MemoryStick size={13} />
              {status?.memory_bytes !== undefined
                ? (status.memory_bytes / 1048576).toFixed(1) + " MiB"
                : "—"}
            </span>
            <span class="top-conn">
              <Dot tone={conn?.connected ? "good" : "muted"} />
              seenzus {!conn ? tr("状态无法确认", "Status unavailable") : conn.pending_commit ? tr("等待确认", "Awaiting confirmation") : conn.environment || (!conn.bound ? tr("未绑定", "Not paired") : tr("已绑定", "Paired"))}
              {conn?.bound &&
                typeof conn.heartbeat_seconds === "number" &&
                tr(" · 心跳 ", " · heartbeat ") + conn.heartbeat_seconds + " s"}
            </span>
          </div>
          <div class="top-actions">
            <button
              class="icon-btn"
              aria-label={tr("刷新数据", "Refresh data")}
              disabled={busy}
              onClick={refresh}
            >
              <RefreshCw size={16} />
            </button>
            <LangToggle />
            <Theme />
            {logout && (
              <button
                class="icon-btn"
                aria-label={tr("退出登录", "Sign out")}
                title={tr("退出登录", "Sign out")}
                onClick={logout}
              >
                <LogOut size={16} />
              </button>
            )}
          </div>
        </div>
      </header>
      {status?.update && (
        <UpdateCard
          update={status.update}
          admin={admin}
          open={updateOpen}
          checkRequest={checkRequest}
          setOpen={setUpdateOpen}
          restarting={restarting}
          setRestarting={setRestarting}
          refresh={(result) => {
            if (result) setStatus((prev) => prev && { ...prev, update: result });
            refresh();
          }}
        />
      )}
      <div class="workspace">
        <aside class="sidebar">
          <a href="/" class="side-brand" aria-label={tr("seenzus-gateway 首页", "seenzus-gateway home")}>
            <Brand />
          </a>
          <div class="side-top">
            {identity && <div class="gateway-id"><strong>{identity}</strong><code>{location.host}</code></div>}
            <button
              aria-current={selection === "all" ? "page" : undefined}
              class={tabs("all")}
              onClick={() => select("all")}
            >
              <LayoutDashboard size={17} />
              <strong>{tr("设备总览", "Device overview")}</strong>
              <ChevronRight size={14} />
            </button>
          </div>
          <div class="nav-section">
            <div class="section-label">
              <span>
                <Blocks size={13} />
                {tr("集成与账号", "Integrations & accounts")}
              </span>
              {admin && (
                <button
                  class="icon-btn"
                  aria-label={tr("通过 Agent 添加", "Add via agent")}
                  title={tr("通过 Agent 添加", "Add via agent")}
                  onClick={openAgentGuide}
                >
                  <Plus size={15} />
                </button>
              )}
            </div>
            {accounts.map((a) => (
              <div class="account-block" key={a.entry_id}>
                <button
                  aria-current={
                    selection === "account:" + a.entry_id ? "page" : undefined
                  }
                  class={tabs("account:" + a.entry_id)}
                  onClick={() => select("account:" + a.entry_id)}
                >
                  <BrandIcon domain={a.domain} name={a.domain} />
                  <span class="fill">
                    <strong>{a.title || a.domain}</strong>
                    <small>
                      <Dot
                        tone={
                          unhealthy(a)
                            ? "warn"
                            : a.state === "loaded"
                              ? "good"
                              : "muted"
                        }
                      />
                      {a.domain} · {health(a)}
                    </small>
                  </span>
                  <span class="count">
                    {inventoryReady
                      ? devices.filter((d) => belongs(d, a)).length
                      : (a.device_count ?? "—")}
                  </span>
                </button>
                {unhealthy(a) && admin && (
                  <div class="nav-tools">
                    {a.managed_by_service ? (
                      <button onClick={() => manage(a)}>{tr("管理本地服务", "Manage local service")}</button>
                    ) : (
                      <>
                        <button onClick={() => reauth(a)}>{tr("重新授权", "Reauthorize")}</button>
                        <button
                          onClick={() => remove(a)}
                          aria-label={tr("移除 ", "Remove ") + a.title}
                        >
                          <Trash2 size={12} />
                        </button>
                      </>
                    )}
                  </div>
                )}
              </div>
            ))}
            {!accounts.length && (
              <p class="side-empty">
                {status?.integrations_available === false
                  ? tr("账号清单暂不可用", "Account list unavailable")
                  : tr("暂无已连接账号", "No accounts connected")}
              </p>
            )}
            {admin && (
              <button class="add-btn" onClick={openAgentGuide}>
                <Plus size={14} />
                {tr("通过 Agent 添加", "Add via agent")}
              </button>
            )}
          </div>
          <div class="nav-section">
            <div class="section-label">
              <span>
                <Server size={13} />
                {tr("本地伴随服务", "Local services")}
              </span>
            </div>
            {services.map((s) => (
              <div
                class={"svc-row " + (svc?.name === s.name ? "active" : "")}
                key={s.name}
              >
                <button
                  aria-label={serviceName(s.name) + tr(" 详情", " details")}
                  onClick={() => select("service:" + s.name)}
                >
                  <Dot tone={s.running && !s.running_unknown ? "good" : "muted"} />
                  {serviceName(s.name)}
                </button>
                <Switch
                  value={s.enabled}
                  disabled={!admin}
                  label={(s.enabled ? tr("停用 ", "Disable ") : tr("启用 ", "Enable ")) + serviceName(s.name)}
                  onChange={() => toggle(s)}
                />
              </div>
            ))}
          </div>
          <div class="nav-section nav-bottom">
            <button class={tabs("access")} onClick={() => select("access")}>
              <Link2 size={17} />
              <strong>{tr("seenzus 与 Agent 接入", "seenzus & agents")}</strong>
            </button>
            <button class={tabs("logs")} onClick={() => select("logs")}>
              <Terminal size={17} />
              <strong>{tr("实时日志与备份", "Logs & backups")}</strong>
            </button>
          </div>
          <div class="side-foot">
            <ShieldCheck size={14} />
            {admin ? tr("管理员会话", "Admin session") : tr("只读会话", "Read-only session")}
            {admin && update && (
              <button
                class="update-entry"
                title={tr("检查软件更新", "Check for software updates")}
                aria-label={version ? version + tr("，检查软件更新", ", check for software updates") : tr("检查软件更新", "Check for software updates")}
                onClick={() => {
                  setUpdateOpen(true);
                  const now = performance.now();
                  // Measure from every click, including those merged into this burst.
                  const rapid = now - lastCheckClick.current < 500;
                  lastCheckClick.current = now;
                  if (!hasUpdate && update.state !== "available" &&
                      update.state !== "applying" && update.state !== "rolled_back" &&
                      !restarting && !rapid) {
                    setCheckRequest((n) => n + 1);
                  }
                  setNav(false);
                  window.scrollTo({ top: 0 });
                }}
              >
                {update.state === "rolled_back" ? (
                  <Dot tone="warn" />
                ) : hasUpdate ? (
                  <Dot tone="good" />
                ) : null}
                {version || tr("软件更新", "Software updates")}
              </button>
            )}
            {!admin && version && (
              <span class="update-version">{version}</span>
            )}
          </div>
        </aside>
        <main class="main">
          <div class="breadcrumbs">
            <button onClick={() => setNav(true)}>
              <Menu size={14} />
              <span>{tr("网关", "Gateway")}</span>
            </button>
            <ChevronRight size={13} />
            <span>
              {account?.title ||
                (svc
                  ? serviceName(svc.name)
                  : selection === "access"
                    ? tr("接入管理", "Connections")
                    : selection === "logs"
                      ? tr("日志与备份", "Logs & backups")
                      : tr("设备总览", "Device overview"))}
            </span>
          </div>
          <div class="mobile-nav-button">
            <Back go={() => setNav(true)} />
          </div>
          <Notice text={commandError || error} />
          {removal && <div role="status" class="pad">
            {removal.removal_sync === "queued"
              ? tr("本地已移除，独占设备已排队同步至云端，尚未确认删除。", "Removed locally. Exclusive devices are queued for cloud deletion, awaiting confirmation.")
              : removal.removal_sync === "unknown"
                ? tr("本地已移除，云端排队状态未知。请核对云端设备清单，无需重复移除。", "Removed locally. Cloud queue status is unknown. Check the cloud device list without repeating removal.")
                : tr("仅本地移除。", "Removed locally only. ") + removalReason(removal.removal_reason || removal.removal_sync)}
            <button class="btn small" onClick={() => setRemoval(undefined)}>{tr("知道了", "Dismiss")}</button>
          </div>}
          {alerts.length > 0 && (
            <div class="alert-banner">
              <CircleAlert size={16} />
              <span>
                {alerts[0].title} · {health(alerts[0])}
              </span>
              <button
                onClick={() =>
                  alerts[0].managed_by_service
                    ? manage(alerts[0])
                    : admin
                      ? reauth(alerts[0])
                      : select("account:" + alerts[0].entry_id)
                }
              >
                {alerts[0].managed_by_service ? tr("管理本地服务", "Manage local service") : admin ? tr("重新授权", "Reauthorize") : tr("查看", "View")} <ArrowRight size={13} />
              </button>
            </div>
          )}
          {selection === "access" ? (
            <AccessPanel
              connector={conn}
              openRequest={pairRequest}
              admin={admin}
              confirm={setConfirm}
              refresh={refresh}
            />
          ) : selection === "logs" ? (
            <LogsPanel
              audit={status?.audit || []}
              admin={admin}
              confirm={setConfirm}
              revision={revision}
            />
          ) : svc ? (
            <ServicePanel
              svc={svc}
              admin={admin}
              toggle={() => toggle(svc)}
              revision={revision}
            />
          ) : (
            <Devices
              key={selection}
              devices={devices}
              account={account}
              admin={admin}
              ready={inventoryReady}
              revision={revision}
              onManage={() => account && manage(account)}
              onRemove={() => account && remove(account)}
              onReauth={() => account && reauth(account)}
            />
          )}
        </main>
      </div>
      {admin && agentGuideOpen && (
        <AgentGuide
          close={closeAgentGuide}
          access={() => {
            closeAgentGuide();
            select("access");
            requestAnimationFrame(() =>
              document
                .getElementById("mcp-access")
                ?.scrollIntoView({ block: "center" }),
            );
          }}
        />
      )}{" "}
      {confirm && <Confirm item={confirm} close={() => setConfirm((item) => item === confirm ? null : item)} />}
    </div>
  );
}
