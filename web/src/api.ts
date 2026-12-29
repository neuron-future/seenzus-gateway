import { controlFaultMessage, faultMessage, feedback, tr } from "./i18n";
import { forgetSession, rememberSession, sessionProof } from "./session";
export type Args = Record<string, unknown>;
export type Scope = "admin" | "read_only";
export type Source = { id: string; domain: string; title: string };
export type Entity = {
  id: string;
  name: string;
  domain: string;
  state: string;
  available: boolean;
  attributes?: Record<string, unknown>;
  last_updated?: string;
  main_feature?: boolean;
};
export type Device = {
  id: string;
  name: string;
  online: boolean;
  integration_instance_id?: string;
  integration_domain?: string;
  sources?: Source[];
  entities?: Entity[];
  manufacturer?: string;
  model?: string;
};
export type Account = {
  managed_by_service?: string;
  entry_id: string;
  domain: string;
  title: string;
  state: string;
  device_count?: number;
  disabled_by?: string | null;
};
export type Service = {
  entry_id?: string;
  running_unknown?: boolean;
  name: string;
  running: boolean;
  enabled: boolean;
  disable_pending?: boolean;
};
export type Audit = {
  time?: string;
  at?: string;
  timestamp?: string;
  action?: string;
  group?: string;
  result?: string;
  code?: string;
  ok?: boolean;
  actor?: string;
  principal?: string;
};
export type Connector = {
  can_dismiss?: boolean;
  setup_choice?: string;
  catalog_ready?: boolean;
  catalog_removal_enabled?: boolean;
  catalog_removal_reason?: string;
  machine_name?: string;
  bound?: boolean;
  connected?: boolean;
  pending_cleanup?: boolean;
  unbind_supported?: boolean;
  unbind_state?: string;
  force_allowed?: boolean;
  pending_commit?: boolean;
  world_name?: string;
  source_name?: string;
  device_count?: number;
  bridge_id?: string;
  binding_id?: string;
  topic_root?: string;
  environment?: string;
  heartbeat_seconds?: number;
};
export type Update = {
  current_engine_version?: string;
  latest_engine_version?: string;
  engine_result?: string;
  engine_result_version?: string;
  engine_apply_allowed?: boolean;
  engine_locked?: boolean;
  engine_update_available?: boolean;
  signing_key_configured?: boolean;
  download_bytes?: number;
  download_total?: number;
  download_percent?: number;
  checked_at?: string;
  last_error?: string;
  upgrade_hint?: string;
  manual_install_required?: boolean;
  current_version: string;
  mode: "native" | "notify_only";
  state:
    | "idle"
    | "checking"
    | "downloading"
    | "ready"
    | "available"
    | "applying"
    | "rolled_back"
    | "error";
  latest_version?: string;
  failed_version?: string;
  dismissed_version?: string;
  notes_url?: string;
  notes_summary?: string;
};
export type Status = {
  dashboard?: { name: string };
  update?: Update;
  engine?: { managed?: boolean };
  pool?: { ready?: boolean; alerts?: { id?: string; state?: string }[] };
  connector?: Connector;
  memory_bytes?: number;
  integrations_available?: boolean;
  integrations?: Account[];
  services?: Service[];
  audit?: Audit[];
};
export type Token = {
  id: string;
  name: string;
  scope: Scope;
  created_at?: string;
  expires_at?: string;
};
export type Backup = { id: string; created: string; bytes: number };
export type Field = {
  name: string;
  type: string;
  required?: boolean;
  multiple?: boolean;
  default?: string | number | boolean | string[];
  options?: ({ value: string; label: string } | string)[];
  fields?: Field[];
  label?: string;
};
export type View = {
  callback_received?: boolean;
  callback_mode?: "probing" | "auto" | "manual";
  callback_reason?: "disabled" | "port_busy" | "lan_conflict" | "no_local_alias" | "listener_failed";
  reason?: string;
  state: string;
  kind: string;
  domain?: string;
  revision: number;
  stage: string;
  fields?: Field[];
  options?: string[];
  language?: string;
  title?: string;
  description?: string;
  name?: string;
  menu_options?: { value: string; label: string }[];
  regions?: { value: string; label: string }[];
  cloud_server?: string;
  authorization_url?: string;
  expires_at?: string;
  license?: {
    repository?: string;
    commit?: string;
    license_url?: string;
    license_sha256?: string;
    license?: string;
    license_text?: string;
    noncommercial_notice?: string;
  };
  summary?: { device_count?: number; entry_id?: string };
  error?: unknown;
};
export class ApiError extends Error {
  constructor(
    public status: number,
    public code: string,
    message: string,
    public suggestion?: string,
  ) {
    super(message);
  }
}
export async function api<T>(
  route: string,
  body: Args = {},
  signal?: AbortSignal,
): Promise<T> {
  let response: Response;
  const deviceWrite = route === "command" && body.group === "device" &&
    body.action === "call" && (body.args as Args | undefined)?.dry_run !== true;
  const login = ["login", "local-bootstrap", "ticket-login", "owner-setup", "owner-login"].includes(route);
  const proof = sessionProof();
  try {
    response = await fetch("/api/web/" + route, {
      method: "POST",
      credentials: "same-origin",
      cache: "no-store",
      redirect: "error",
      headers: {
        "Content-Type": "application/json",
        "X-seenzus-gateway-Web": "1",
        ...(proof ? { "X-seenzus-gateway-Session-Proof": proof } : {}),
      },
      body: JSON.stringify(body),
      signal,
    });
  } catch (e) {
    if (signal?.aborted) throw e;
    throw new ApiError(0, "network", deviceWrite
      ? controlFaultMessage("network")
      : feedback("无法连接本地网关，请检查网络后重试。"));
  }
  let msg;
  try {
    msg = await response.json();
  } catch {
    throw new ApiError(
      response.status,
      "invalid_response",
      deviceWrite ? controlFaultMessage("invalid_response") : feedback("网关响应无法读取。"),
    );
  }
  if (!response.ok || !msg?.ok) {
    if (
      response.status === 401 &&
      route !== "me" &&
      route !== "owner-state" &&
      !login &&
      forgetSession(proof)
    )
      window.dispatchEvent(new Event("seenzus-gateway:expired"));
    const code = typeof msg?.error?.code === "string" ? msg.error.code : "error";
    const suggestion = typeof msg?.error?.suggestion === "string" ? msg.error.suggestion : undefined;
    throw new ApiError(response.status, code,
      deviceWrite ? controlFaultMessage(code, suggestion) : faultMessage(code),
      suggestion,
    );
  }
  if (login) {
    rememberSession(msg.data, body.remember !== false);
    return { scope: msg.data.scope } as T;
  }
  if (route === "logout") forgetSession(proof);
  return msg.data as T;
}
export const command = <T>(
  group: string,
  action: string,
  args: Args = {},
  signal?: AbortSignal,
) => api<T>("command", { group, action, args }, signal);
export function safeLink(value: unknown, local = false): string | undefined {
  if (typeof value !== "string" || !value.trim()) return;
  try {
    const url = new URL(value, location.origin);
    if (url.username || url.password) return;
    if (local)
      return url.origin === location.origin &&
        /^\/auth\/[\w-]+$/.test(url.pathname) &&
        !url.search &&
        !url.hash
        ? url.pathname
        : undefined;
    if (!/^https?:\/\//i.test(value)) return;
    if (
      url.protocol === "https:" ||
      (url.protocol === "http:" &&
        ["localhost", "127.0.0.1", "[::1]"].includes(url.hostname))
    )
      return url.href;
  } catch {
    return;
  }
}
export async function startSession(args: Args) {
  const result = await api<{ auth_url: string }>("session", {
    action: "start",
    language: tr("zh-Hans", "en"),
    ...args,
  });
  const href = safeLink(result.auth_url, true);
  if (!href) throw new Error(feedback("授权会话地址无效。"));
  location.assign(href);
}
export function date(value?: string, short = false) {
  if (!value) return "—";
  const d = new Date(value);
  if (!Number.isFinite(d.getTime())) return "—";
  return new Intl.DateTimeFormat(
    tr("zh-CN", "en-US"),
    short
      ? { hour: "2-digit", minute: "2-digit", second: "2-digit", hour12: false }
      : {
          month: "short",
          day: "numeric",
          hour: "2-digit",
          minute: "2-digit",
          hour12: false,
        },
  ).format(d);
}
export const message = (e: unknown) =>
  feedback(e instanceof Error ? e.message : "操作未完成，请稍后重试。");
export const serviceName = (name: string) =>
  ({
    mosquitto: "Mosquitto",
    zigbee2mqtt: "Zigbee2MQTT",
    "matter-server": "Matter Server",
  })[name] || name;
export function health(a: Account) {
  return a.disabled_by
    ? tr("已停用", "Disabled")
    : {
        loaded: tr("正常", "Healthy"),
        not_loaded: tr("未加载", "Not loaded"),
        setup_error: tr("接入异常", "Setup error"),
        setup_retry: tr("正在重试", "Retrying"),
        reauth_required: tr("授权已过期", "Authorization expired"),
        failed_unload: tr("停用失败", "Failed to disable"),
      }[a.state] ||
        a.state ||
        tr("未知", "Unknown");
}
export const unhealthy = (a: Account) =>
  !a.disabled_by &&
  [
    "reauth_required",
    "setup_error",
    "setup_retry",
    "failed_unload",
    "migration_error",
  ].includes(a.state);
export const serviceHint = (name: string) =>
  ({
    mosquitto: tr("MQTT 消息代理", "MQTT broker"),
    zigbee2mqtt: tr("Zigbee 设备桥接", "Zigbee bridge"),
    "matter-server": tr("Matter 设备接入", "Matter devices"),
  })[name] || name;
