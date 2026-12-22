import { downloadLabel, feedback, tr } from "./i18n";
import { useEffect, useLayoutEffect, useRef, useState } from "preact/hooks";
import {
  ArrowUpRight,
  CircleArrowUp,
  CircleAlert,
  CircleCheck,
  LoaderCircle,
  Minus,
  X,
} from "lucide-preact";
import { ApiError, command, date, type Update } from "./api";
import { CopyButton } from "./ui";


// Only link directly to this project's release pages. Never turn an arbitrary
// manifest string (including a redirect URL) into a navigation target.
function releaseLink(raw?: string) {
  if (typeof raw !== "string") return;
  const releases = "https://github.com/neuron-future/seenzus-gateway-releases/releases";
  if (raw === releases) return raw;
  const prefix = releases + "/tag/v";
  if (!raw.startsWith(prefix)) return;
  const version = raw.slice(prefix.length);
  if (version.length <= 64 && /^(0|[1-9]\d*)(\.(0|[1-9]\d*)){2}$/.test(version)) return raw;
}

type Props = {
  update: Update;
  admin: boolean;
  open: boolean;
  checkRequest: number;
  setOpen: (open: boolean) => void;
  restarting: string;
  setRestarting: (version: string) => void;
  refresh: (result?: Update) => void;
};

export function UpdateCard({
  update: dashboard,
  admin,
  open,
  checkRequest,
  setOpen,
  restarting,
  setRestarting,
  refresh,
}: Props) {
  const [hidden, setHidden] = useState(""),
    [localResult, setEngineResult] = useState(""),
    [pending, setPending] = useState(""),
    [sample, setSample] = useState<Update>(),
    [minimized, setMinimized] = useState(false),
    [error, setError] = useState(""),
    [timedOut, setTimedOut] = useState(false);
  const active = useRef(false);
  const attempt = useRef<{ start: Update; nativeDownload: boolean; running?: Update; settled?: Update }>();
  const [terminal, setTerminal] = useState<Update>();
  const update = terminal ?? dashboard;
  const engineResult = pending === "engine" ? "" : localResult || update.engine_result;
  const checkedAt = Date.parse(update.checked_at || "");
  const observed = useRef({ checkedAt, state: update.state });
  const failedCheck = useRef<typeof observed.current | null>(null);
  const progressRequest = useRef<AbortController>();
  const handled = useRef(checkRequest);
  const card = useRef<HTMLElement>(null);
  const [confirmed, setConfirmed] = useState("");
  const {
    state,
    mode,
    latest_version: version,
    current_version: current,
  } = update;
  const native = mode === "native",
    replacePackage = native && update.manual_install_required === true && !!version && (state === "available" || state === "ready"),
    ready = native && !replacePackage && state === "ready" && !!version,
    upgrade = update.upgrade_hint || "",
    container = mode === "notify_only" && state === "available" && !!version,
    offer = ready || container || replacePackage,
    rollback = state === "rolled_back",
    applying = !!restarting || state === "applying",
    waiting = state === "checking" || state === "downloading",
    busy = applying || !!pending || waiting,
    key = rollback ? "rollback/" + update.failed_version : version,
    dismissed = key === hidden || (offer && version === update.dismissed_version),
    href = releaseLink(update.notes_url);
  const stage = native && !replacePackage && state === "available" && !!version;
  const checking = !applying && (pending === "check" || pending === "download" || waiting);
  const manual = pending === "check" || pending === "download";
  const downloading = checking && (pending === "download" || state === "downloading" ||
    (manual && !!sample));
  const progress = sample ?? update;
  const percent = progress.download_percent;
  const pct = typeof percent === "number" && Number.isFinite(percent)
    ? Math.max(0, Math.min(100, Math.trunc(percent))) : 0;
  const progressLink = releaseLink(progress.notes_url);
  const rollbackReason = rollback && (update.last_error === "rollback" || update.last_error === "version_blocked");
  const statusError = state === "error" || (!!update.last_error && !rollbackReason);
  const failed = !checking && !applying && (!!error || statusError);
  const latest = (!busy || pending === "settled") && !timedOut && !failed && state === "idle" &&
    !!update.checked_at && !!current && version === current;
  const autoClose = open && !update.engine_update_available && latest && confirmed === update.checked_at;

  useLayoutEffect(() => {
    if (handled.current === checkRequest) return;
    // Consume even while busy. An overlapping click must never queue another check.
    handled.current = checkRequest;
    if (open && !offer && !stage && !rollback) void perform("check");
  }, [checkRequest]);

  // A check owns the write guard until its HTTP request ends, but its
  // outcome may already be visible through either of the two read paths.
  function observeCheck(next: Update) {
    const check = attempt.current;
    if (!check || check.settled) return false;
    if (next.state === "checking" || next.state === "downloading") {
      check.running = next;
      return false;
    }
    // An offer read during an explicit native download may predate the
    // request, even in the same second. Only the check reply can confirm it.
    if (check.nativeDownload && !next.manual_install_required && next.state === "available") return false;
    const { start, running } = check;
    const stamp = Date.parse(next.checked_at || "");
    if (stamp < Date.parse((running || start).checked_at || "")) return false;
    // Before the gateway starts work, a poll can still return the exact
    // idle/error/available snapshot that was on screen when we clicked.
    const unchanged = next.state === start.state && next.checked_at === start.checked_at &&
      next.latest_version === start.latest_version && next.last_error === start.last_error;
    // checked_at has second precision. An old dashboard read can therefore
    // repeat the starting offer even after a download sample. A native
    // download only finishes as ready or error, never as its old offer.
    if (unchanged && (!next.checked_at || running?.checked_at !== next.checked_at ||
        (running.state === "downloading" && next.state !== "error"))) return false;

    check.settled = next;
    progressRequest.current?.abort();
    setSample(undefined);
    setPending("settled");
    setTerminal(next);
    if (next.state === "error") setOpen(true);
    if (next.state === "idle" && next.latest_version === next.current_version && !next.last_error)
      setConfirmed(next.checked_at || "");
    return true;
  }

  useLayoutEffect(() => {
    if (attempt.current) observeCheck(dashboard);
    else setTerminal(undefined);
  }, [dashboard]);

  // Keep polling even when minimized. Never overlap reads or publish a
  // sample from an earlier phase after the check or dashboard has settled.
  useLayoutEffect(() => {
    if (!admin || applying || (!manual && state !== "downloading")) {
      setSample(undefined);
      return;
    }
    const ctrl = new AbortController();
    progressRequest.current = ctrl;
    let timer = window.setTimeout(poll, 400);
    async function poll() {
      try {
        const status = await command<Update>("update", "status", {}, ctrl.signal);
        if (ctrl.signal.aborted) return;
        if (manual && observeCheck(status)) {
          refresh(status);
          return;
        }
        if (status.state === "downloading") {
          setSample(status);
        } else if (!manual) {
          // A background download has no check response of its own.
          refresh(status);
          return;
        }
      } catch {
        // Transient sample failures must not change the outcome of a check.
      }
      if (!ctrl.signal.aborted) timer = window.setTimeout(poll, 400);
    }
    return () => {
      clearTimeout(timer);
      ctrl.abort();
    };
  }, [admin, applying, manual, state, update.checked_at]);

  useLayoutEffect(() => {
    if (!downloading || open) setMinimized(false);
  }, [downloading, open]);

  // Only a successful manual check may time out. Background polls do not
  // restart the clock. Pause while the user is reading or using the card.
  useLayoutEffect(() => {
    const el = card.current;
    if (!autoClose || !el) {
      setConfirmed("");
      return;
    }
    let remaining = 5000, started = 0, timer = 0;
    function pause() {
      if (!timer) return;
      clearTimeout(timer);
      timer = 0;
      remaining -= performance.now() - started;
    }
    function resume() {
      if (timer || el?.matches(":hover, :focus-within")) return;
      started = performance.now();
      timer = window.setTimeout(() => setOpen(false), remaining);
    }
    function blur(event: FocusEvent) {
      if (!el?.contains(event.relatedTarget as Node | null)) resume();
    }
    el.addEventListener("mouseenter", pause);
    el.addEventListener("mouseleave", resume);
    el.addEventListener("focusin", pause);
    el.addEventListener("focusout", blur);
    resume();
    return () => {
      pause();
      el.removeEventListener("mouseenter", pause);
      el.removeEventListener("mouseleave", resume);
      el.removeEventListener("focusin", pause);
      el.removeEventListener("focusout", blur);
    };
  }, [autoClose, setOpen]);
  useLayoutEffect(() => {
    // Compare gateway timestamps, not the browser clock. Polls of the same
    // old success must not erase a local failure or arm the manual timer.
    observed.current = { checkedAt: Number.isFinite(checkedAt) ? checkedAt : -Infinity, state };
    const failure = failedCheck.current;
    const idle = state === "idle" && !!current && version === current;
    const available = stage && version !== current && /^(0|[1-9]\d*)(\.(0|[1-9]\d*)){2}$/.test(version);
    const recovered = failure && !update.last_error && (idle || available) && (
      checkedAt > failure.checkedAt ||
      (failure.state === "checking" && checkedAt === failure.checkedAt)
    );
    if (offer || rollback || recovered) {
      failedCheck.current = null;
      setError("");
    }
  }, [key, offer, rollback, stage, state, checkedAt, current, update.last_error]);
  // An update started by the operator elsewhere also invalidates this session.
  useEffect(() => {
    if (!restarting && state === "applying" && version && version !== current)
      setRestarting(version);
  }, [state, version, current, restarting]);
  useEffect(() => {
    if (!restarting) return;
    const ctrl = new AbortController();
    let timer: number;
    const timeout = window.setTimeout(() => {
      ctrl.abort();
      clearTimeout(timer);
      setTimedOut(true);
    }, 120000);
    async function poll() {
      try {
        const response = await fetch("/api/v1/health", {
          credentials: "omit",
          cache: "no-store",
          redirect: "error",
          signal: ctrl.signal,
        });
        if (response.ok) {
          const health = await response.json();
          if (health.ready === true && (health.version === restarting || health.rolled_back === true)) {
            if (!ctrl.signal.aborted) location.reload();
            return;
          }
        }
      } catch {
        // The listener can be absent between the two processes.
      }
      if (!ctrl.signal.aborted) timer = window.setTimeout(poll, 1500);
    }
    timer = window.setTimeout(poll, 1200);
    return () => {
      clearTimeout(timer);
      clearTimeout(timeout);
      ctrl.abort();
    };
  }, [restarting]);

  if (!open && !applying && (downloading ? minimized || !admin : dismissed || (!offer && !rollback))) return null;

  async function perform(action: "check" | "apply" | "dismiss" | "engine", download = false) {
    if (!admin || active.current || busy) return;
    if (action === "engine" && (!update.engine_apply_allowed || update.engine_locked || !version || !update.latest_engine_version ||
      !window.confirm(tr("升级将重启引擎并短暂中断设备同步。请先备份。继续升级到 ", "This restarts the engine and pauses device sync. Back up first. Upgrade to ") + update.latest_engine_version + "?"))) return;
    setEngineResult("");
    active.current = true;
    failedCheck.current = null;
    setSample(undefined);
    setPending(download ? "download" : action);
    setConfirmed("");
    if (action === "check") {
      attempt.current = { start: update, nativeDownload: native && download };
      setTerminal(undefined);
      setOpen(true);
    }
    setError("");
    try {
      if (action === "engine") {
        const result = await command<Update>("update", "apply", {
          yes: true, engine: true, version, engine_version: update.latest_engine_version,
        });
        setTerminal(undefined);
        refresh(result);
        setEngineResult("success");
      } else if (action === "apply" && ready && version) {
        setRestarting(version);
        const next = await command<Update>("update", "apply", {
          yes: true,
          version,
        });
        if (next?.state === "error") throw new Error();
      } else if (action === "dismiss" && offer && version) {
        await command("update", "dismiss", { version });
        setHidden(version);
        setOpen(false);
        refresh();
      } else if (action === "check") {
        const result = await command<Update>("update", "check", download ? { download: true } : {});
        const early = attempt.current?.settled;
        if (early) {
          // A read may have captured the previous failure before this check.
          // Keep a terminal result over progress, and a newer success over an older reply.
          if (result.state === "checking" || result.state === "downloading" || result.state === "applying") return;
          if (early.state !== "error" && !early.last_error &&
              Date.parse(early.checked_at || "") > Date.parse(result.checked_at || "")) return;
          setTerminal(undefined);
          setError("");
        }
        refresh(result);
        const latest = result.state === "idle" && result.latest_version === result.current_version && !result.last_error;
        setConfirmed(latest ? result.checked_at || "" : "");
        const nextVersion = result.latest_version;
        if (nextVersion && nextVersion !== hidden && nextVersion !== result.dismissed_version &&
            (result.state === "ready" || ((result.mode === "notify_only" || result.manual_install_required) && result.state === "available")))
          setOpen(true);
      }
    } catch (e) {
      if (action === "engine") {
        setEngineResult(e instanceof ApiError ? e.code : "unknown");
        setTerminal(undefined);
        refresh();
        return;
      }
      if (attempt.current?.settled) return;
      // If the old process stopped before replying, keep watching health.
      if (
        action === "apply" && e instanceof ApiError &&
        (e.status === 0 || (e.status === 200 && e.code === "invalid_response"))
      ) return;
      setOpen(true);
      setRestarting("");
      if (action === "check") {
        const running = attempt.current?.running;
        failedCheck.current = running?.checked_at
          ? { state: running.state, checkedAt: Date.parse(running.checked_at) }
          : observed.current;
      }
      setError(
        action === "dismiss"
          ? "未能忽略此版本，请重试。"
          : action === "apply"
            ? "更新未完成，请重新检查版本。"
            : "暂时无法检查更新，请稍后重试。",
      );
      refresh();
    } finally {
      progressRequest.current?.abort();
      setSample(undefined);
      attempt.current = undefined;
      active.current = false;
      setPending("");
    }
  }
  const dismissible = offer && admin && !dismissed;
  const failureMessage = feedback(error) || tr("更新检查失败，请稍后重试。", "Update check failed. Try again later.");
  const title = downloading ? tr("下载更新", "Downloading update") : checking ? tr("软件更新", "Software updates") : rollback
    ? tr("更新已回滚", "Update rolled back")
    : applying
      ? tr("正在更新", "Updating")
      : offer || stage
        ? tr("可用更新", "Update available")
        : tr("软件更新", "Software updates");
  return (
    <section ref={card} class="update-card" aria-label={tr("软件更新", "Software updates")} aria-live="polite">
      <header class="line">
        <h2>
          <span class={"update-mark " + (checking ? "loading" : latest ? "success" : failed || timedOut ? "failure" : "")}>
            {checking ? <LoaderCircle class="spin" size={17} />
              : latest ? <CircleCheck size={18} />
              : rollback || failed || timedOut ? <CircleAlert size={17} />
              : <CircleArrowUp size={17} />}
          </span>
          {title}
        </h2>
        {downloading ? (
          <button
            class="icon-btn"
            aria-label={tr("最小化更新窗口", "Minimize update window")}
            onClick={() => {
              setMinimized(true);
              setOpen(false);
            }}
          >
            <Minus size={17} />
          </button>
        ) : !applying && (
          <button
            class="icon-btn"
            aria-label={dismissible ? tr("忽略此版本", "Dismiss this version") : tr("关闭更新提示", "Close update notice")}
            disabled={!!pending}
            onClick={() => {
              if (dismissible) return void perform("dismiss");
              if (key) setHidden(key);
              setOpen(false);
            }}
          >
            <X size={17} />
          </button>
        )}
      </header>
      <div class="update-body">
        <p>{tr("引擎", "Engine")} · {tr("当前版本", "Current")} {update.current_engine_version || tr("未知", "Unknown")}<br />
          {update.signing_key_configured === false ? tr("未配置信任公钥", "No trusted signing key") :
            !update.latest_engine_version ? tr("暂无已验证的引擎版本", "No verified engine version") :
            <>{tr("清单版本", "Manifest")} {update.latest_engine_version}
              {update.current_engine_version === update.latest_engine_version && tr("（已是最新）", " (up to date)")}</>}
        </p>
        {update.engine_locked && !replacePackage && <p>{tr("引擎已锁定，请使用配套安装包升级。", "Engine pinned. Upgrade with the matching ZIP.")}</p>}
        {admin && update.engine_apply_allowed && !update.engine_locked && !replacePackage && !checking && !applying &&
          <button class="btn wide" disabled={busy} onClick={() => void perform("engine")}>
            {tr("仅升级引擎", "Upgrade engine only")}
          </button>}
        {pending === "engine" && <p role="status">{tr("正在拉取、重启并验证引擎…", "Pulling, restarting and verifying the engine…")}</p>}
        {engineResult && !localResult && update.engine_result_version &&
          <p>{tr("上次升级目标", "Last upgrade target")} {update.engine_result_version}</p>}
        {engineResult && (engineResult === "success" ?
          <p role="status">{tr("引擎已升级，设备同步已恢复。", "Engine updated. Device sync resumed.")}</p> :
          <p role="alert">{engineResult === "update_engine_rolled_back" ?
            tr("升级失败，已自动回滚至原引擎。此镜像已停用，请等待新镜像。", "Upgrade failed. Previous engine restored automatically. This image is blocked until replaced.") :
            engineResult === "update_engine_rollback_failed" ?
              tr("自动回滚失败，请按安装指南恢复。", "Automatic rollback failed. Follow the recovery guide.") :
              engineResult === "update_engine" ?
                tr("未能切换引擎，请检查原引擎、网络和镜像摘要后重试。", "Engine switch failed. Check the running engine, network and image digest, then retry.") :
              tr("未能确认引擎升级，请刷新并核对版本。", "Engine upgrade unconfirmed. Refresh and check the version.")}</p>)}

        {downloading ? (
          <>
            <strong role="status">{downloadLabel(progress.latest_version)}</strong>
            {progressLink && (
              <a href={progressLink} rel="noopener noreferrer" target="_blank">
                {tr("发行说明", "Release notes")} <ArrowUpRight size={14} />
              </a>
            )}
            <div class="download-track" role="progressbar" aria-label={title}
              aria-valuemin={0} aria-valuemax={100} aria-valuenow={pct}>
              <span style={{ width: pct + "%" }} />
            </div>
            <p>{tr("下载中... ", "Downloading... ")}{pct}%</p>
          </>
        ) : checking ? (
          <strong role="status">{tr("正在检查更新…", "Checking for updates…")}</strong>
        ) : latest ? (
          <>
            <strong role="status">{tr("已是最新版本", "You're up to date")}</strong>
            <p>seenzus-gateway v{current} · {tr("检查于", "Checked at")} {date(update.checked_at, false)}</p>
          </>
        ) : failed && !rollback && !offer && !stage && !timedOut ? (
          <>
            <strong role="alert">{failureMessage}</strong>
            <p>seenzus-gateway v{current}</p>
          </>
        ) : (
          <>
            <strong>
              {rollback
                ? tr("已恢复至 seenzus-gateway v", "Restored seenzus-gateway v") + current
                : applying
                  ? "seenzus-gateway v" + (restarting || version || current)
                  : offer || stage
                    ? "seenzus-gateway v" + version + (ready ? tr(" 已准备就绪", " is ready") : tr(" 可用", " is available"))
                    : tr("当前版本 seenzus-gateway v", "Current version seenzus-gateway v") + current}
            </strong>
            {rollback ? (
              <p>
                {update.failed_version && "v" + update.failed_version + " "}
                {tr("未能正常启动，已保留原有配置与数据。", "failed to start. Your settings and data were preserved.")}
              </p>
            ) : replacePackage ? (
              <p>{tr("引擎摘要已变化。请从发行说明下载并核验对应 ZIP，按包内安装指南保留数据手动换装。", "The engine digest changed. Download and verify the matching ZIP from the release notes. Follow the included guide to reinstall while keeping your data.")}</p>
            ) : (offer || stage || applying) && (
              <p>{tr("更新期间你的设备配置与数据不会丢失", "Your device settings and data will be preserved.")}</p>
            )}
            {!applying && !timedOut && !failed && state === "idle" && (
                !update.checked_at ? (
                  <p>{tr("尚未检查过更新，点击下方按钮检查新版本。", "No checks yet. Use the button below to check for updates.")}</p>
                ) : (
                  <p role="status">{tr("上次检查于", "Last checked at")} {date(update.checked_at, true)}{tr("，请重新检查当前通道更新", ". Check the current channel again.")}</p>
                )
              )}
            {!applying && (offer || stage) && (
              href ? (
                <a href={href} rel="noopener noreferrer" target="_blank">
                  {tr("发行说明", "Release notes")} <ArrowUpRight size={14} />
                </a>
              ) : typeof update.notes_summary === "string" && update.notes_summary && (
                <details>
                  <summary>{tr("发行说明", "Release notes")}</summary>
                  <p>{update.notes_summary.slice(0, 320)}</p>
                </details>
              )
            )}
            {container && upgrade && <code>{upgrade}</code>}
            {timedOut ? (
              <p role="alert">{tr("网关重启时间较长，请刷新页面确认更新结果。", "The gateway is taking longer to restart. Refresh the page to check the result.")}</p>
            ) : failed && (
              <p role="alert">{failureMessage}</p>
            )}
          </>
        )}
      </div>
      {timedOut ? (
        <button class="btn wide" onClick={() => location.reload()}>{tr("刷新页面", "Refresh page")}</button>
      ) : !admin || checking || latest ? null : applying ? (
        <button class="primary wide" disabled>
          <LoaderCircle class="spin" size={16} /> {tr("正在更新并重启…", "Updating and restarting…")}
        </button>
      ) : rollback || (failed && !offer) ? (
        <button class="btn wide" disabled={busy} onClick={() => void perform("check", stage)}>
          {rollback ? tr("重新检查", "Check again") : tr("重试", "Retry")}
        </button>
      ) : replacePackage ? null : container ? (
        upgrade && <CopyButton value={upgrade} label={tr("复制升级命令", "Copy upgrade command")} />
      ) : (
        <button
          class="primary wide"
          disabled={busy}
          onClick={() => void perform(ready ? "apply" : "check", stage)}
        >
          {ready ? tr("更新", "Update") : stage ? tr("下载更新", "Download update") : tr("检查更新", "Check for updates")}
        </button>
      )}
    </section>
  );
}
