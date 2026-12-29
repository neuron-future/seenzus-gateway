import { feedback, tr } from "./i18n";
import { useEffect, useState } from "preact/hooks";
import { ChevronRight, Search, Zap } from "lucide-preact";
import {
  command,
  date,
  health,
  message,
  type Account,
  type Device,
  type Entity,
} from "./api";
import { Dot, Empty, Modal, Notice } from "./ui";

export const belongs = (d: Device, a: Account) =>
  d.integration_instance_id === a.entry_id ||
  d.sources?.some((s) => s.id === a.entry_id);
function stateLabel(state: string) {
  const labels: Record<string, string> = {
    on: tr("开启", "On"), off: tr("关闭", "Off"),
    unavailable: tr("不可用", "Unavailable"), unknown: tr("未知", "Unknown"),
  };
  return Object.hasOwn(labels, state) ? labels[state] : state;
}
function reading(e?: Entity) {
  if (!e) return "—";
  const unit = e.attributes?.unit_of_measurement;
  return (
    stateLabel(e.state) + (typeof unit === "string" ? " " + unit : "")
  );
}
type Point = { entity_id: string; state: string; last_updated: string };
function Drawer({
  id,
  close,
  admin,
  revision,
}: {
  id: string;
  close: () => void;
  admin: boolean;
  revision: number;
}) {
  const [device, setDevice] = useState<Device>(),
    [history, setHistory] = useState<Point[]>([]),
    [histError, setHistError] = useState(""),
    [error, setError] = useState(""),
    [controlError, setControlError] = useState(""),
    [note, setNote] = useState(""),
    [busy, setBusy] = useState(false),
    [control, setControl] = useState<Entity | null>(null),
    [tick, setTick] = useState(0);
  useEffect(() => {
    const c = new AbortController();
    command<Device>("device", "get", { id }, c.signal)
      .then((v) => {
        setDevice(v);
        setError("");
      })
      .catch((e) => {
        if (!c.signal.aborted) setError(message(e));
      });
    return () => c.abort();
  }, [id, tick, revision]);
  useEffect(() => {
    const c = new AbortController();
    command<Point[][]>("device", "history", { id }, c.signal)
      .then((v) => {
        setHistory(
          v.flat().sort((a, b) => b.last_updated.localeCompare(a.last_updated)),
        );
        setHistError("");
      })
      .catch((e) => {
        if (!c.signal.aborted) setHistError(message(e));
      });
    return () => c.abort();
  }, [id, tick]);
  async function call(e: Entity, dry: boolean) {
    setBusy(true);
    setNote("");
    setControlError("");
    try {
      const service =
        e.domain + "." + (e.state === "on" ? "turn_off" : "turn_on");
      await command("device", "call", { id: e.id, service, dry_run: dry });
      setNote(
        dry ? "验证通过，指令可以执行。" : "指令已发送，已请求刷新设备状态。",
      );
      setTick((x) => x + 1);
    } catch (err) {
      // A background device refresh must not erase the command outcome.
      setControlError(message(err));
    } finally {
      setControl(null);
      setBusy(false);
    }
  }
  return (
    <Modal title={device?.name || tr("设备详情", "Device details")} close={close} drawer>
      <Notice text={controlError} />
      <Notice text={error} />
      {device && (
        <>
          <div class="detail-meta">
            <span class="pill">
              <Dot tone={device.online ? "good" : "muted"} />
              {device.online ? tr("在线", "Online") : tr("离线", "Offline")}
            </span>
            <code>{device.id}</code>
          </div>
          <h3>
            {tr("实体", "Entities")} <small>{device.entities?.length || 0}</small>
          </h3>
          {device.entities?.map((e) => (
            <article class="entity-card" key={e.id}>
              <div class="line">
                <strong>{e.name || e.id}</strong>
                <span class="value">{reading(e)}</span>
              </div>
              <code>{e.id}</code>
              <small>{tr("更新于", "Updated")} {date(e.last_updated)}</small>
              {admin &&
                e.available &&
                ["switch", "light", "fan"].includes(e.domain) && (
                  <div class="actions">
                    <button
                      class="btn small"
                      disabled={busy}
                      onClick={() => void call(e, true)}
                    >
                      {tr("验证指令", "Validate command")}
                    </button>
                    <button
                      class="btn small"
                      disabled={busy}
                      onClick={() => setControl(e)}
                    >
                      <Zap size={13} />
                      {e.state === "on" ? tr("测试关闭", "Test off command") : tr("测试开启", "Test on command")}
                    </button>
                  </div>
                )}
            </article>
          ))}
          {control && (
            <section class="confirmation">
              <strong>
                {tr("向「", "Send a real command to “")}{control.name || control.id}{tr("」发送实际控制指令？", "”?")}
              </strong>
              <div class="actions">
                <button
                  class="btn"
                  disabled={busy}
                  onClick={() => setControl(null)}
                >
                  {tr("取消", "Cancel")}
                </button>
                <button
                  class="primary"
                  disabled={busy}
                  onClick={() => void call(control, false)}
                >
                  {tr("确认执行", "Run command")}
                </button>
              </div>
            </section>
          )}
          {note && (
            <p role="status" class="success">
              {feedback(note)}
            </p>
          )}
          <h3>
            {tr("最近 24 小时", "Last 24 hours")} <small>{history.length} {tr("条状态记录", history.length === 1 ? "state change" : "state changes")}</small>
          </h3>
          <Notice text={histError} />
          {history.length ? (
            <ul class="events">
              {history.slice(0, 12).map((p, i) => (
                <li key={i}>
                  <time>{date(p.last_updated, true)}</time>
                  <code>{p.entity_id}</code>
                  <strong>{stateLabel(p.state)}</strong>
                </li>
              ))}
            </ul>
          ) : (
            !histError && <Empty>{tr("暂无历史记录", "No history yet")}</Empty>
          )}
        </>
      )}
    </Modal>
  );
}
export function Devices({
  devices,
  account,
  admin,
  ready,
  revision,
  onManage,
  onRemove,
  onReauth,
}: {
  devices: Device[];
  account?: Account;
  admin: boolean;
  ready: boolean;
  revision: number;
  onManage: () => void;
  onRemove: () => void;
  onReauth: () => void;
}) {
  const [query, setQuery] = useState(""),
    [online, setOnline] = useState("all"),
    [detail, setDetail] = useState("");
  const all = account ? devices.filter((d) => belongs(d, account)) : devices;
  const shown = all.filter(
    (d) =>
      (online === "all" || (online === "on") === d.online) &&
      (
        d.name +
        " " +
        d.id +
        " " +
        (d.manufacturer || "") +
        " " +
        (d.model || "")
      )
        .toLocaleLowerCase()
        .includes(query.trim().toLocaleLowerCase()),
  );
  const count = all.filter((d) => d.online).length;
  return (
    <>
      <div class="page-head">
        <div>
          <h1>{account?.title || tr("设备总览", "Device overview")}</h1>
          {account && (
            <p>
              {account.domain} · {health(account)}
            </p>
          )}
        </div>
        {account?.managed_by_service ? (
          <button class="btn small" onClick={onManage}>
            {tr("管理本地服务", "Manage local service")}
          </button>
        ) : account && admin && (
          <div class="actions">
            <button class="btn small" onClick={onReauth}>
              {tr("重新授权", "Reauthorize")}
            </button>
            <button class="btn small" onClick={onRemove}>
              {tr("移除", "Remove")}
            </button>
          </div>
        )}
      </div>
      <section aria-label={tr("设备清单", "Devices")}>
        <div class="inventory-tools">
          <div class="filter-pills" role="group" aria-label={tr("连接状态", "Connection status")}>
            {(
              [
                ["all", tr("全部设备", "All devices"), all.length],
                ["on", tr("在线", "Online"), count],
                ["off", tr("离线", "Offline"), all.length - count],
              ] as const
            ).map(([v, title, n]) => (
              <button
                key={v}
                aria-pressed={online === v}
                onClick={() => setOnline(v)}
              >
                {title}
                <b>{ready ? n : "—"}</b>
              </button>
            ))}
          </div>
          <label class="search">
            <Search size={16} />
            <input
              aria-label={tr("搜索设备", "Search devices")}
              type="search"
              placeholder={tr("搜索设备或型号", "Device or model")}
              value={query}
              onInput={(e) => setQuery(e.currentTarget.value)}
            />
          </label>
        </div>
        <div class="inventory-head">
          <h2>{tr("设备清单", "Devices")}</h2>
          <span>{ready ? shown.length + tr(" 台", shown.length === 1 ? " device" : " devices") : tr("同步中", "Syncing")}</span>
        </div>
        {shown.length > 0 && (
          <div class="device-list">
            <div class="device-list-head" aria-hidden="true">
              <span>{tr("设备", "Device")}</span>
              <span>{tr("来源", "Source")}</span>
              <span>{tr("实体", "Entities")}</span>
              <span>{tr("状态", "Status")}</span>
              <span>{tr("最近更新", "Last updated")}</span>
              <span />
            </div>
            {shown.map((d) => {
              const entities = d.entities || [];
              const last = entities
                .map((x) => x.last_updated || "")
                .sort()
                .at(-1);
              const meta =
                [d.manufacturer, d.model].filter(Boolean).join(" · ") || d.id;
              const source =
                d.sources?.[0]?.title || d.integration_domain || "—";
              return (
                <button
                  key={d.id}
                  class="device-row"
                  onClick={() => setDetail(d.id)}
                >
                  <span class="device-main">
                    <strong>{d.name}</strong>
                    <small>{meta}</small>
                  </span>
                  <span class="device-source">{source}</span>
                  <span class="device-entities">
                    {entities.length} {tr("个实体", entities.length === 1 ? "entity" : "entities")}
                  </span>
                  <span class="device-status">
                    <Dot tone={d.online ? "good" : "muted"} />
                    {d.online ? tr("在线", "Online") : tr("离线", "Offline")}
                  </span>
                  <time title={tr("最后更新", "Last updated")}>{date(last, true)}</time>
                  <ChevronRight size={14} class="device-chevron" />
                </button>
              );
            })}
          </div>
        )}
        {!shown.length && (
          <Empty>
            {!ready
              ? tr("等待设备池同步", "Waiting for devices to sync")
              : all.length
                ? tr("没有匹配的设备", "No matching devices")
                : tr("此处尚无设备", "No devices yet")}
          </Empty>
        )}
      </section>
      {detail && (
        <Drawer
          id={detail}
          admin={admin}
          close={() => setDetail("")}
          revision={revision}
        />
      )}
    </>
  );
}
