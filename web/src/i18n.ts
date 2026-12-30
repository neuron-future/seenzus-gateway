import { useLayoutEffect, useState } from "preact/hooks";

type Language = "zh" | "en";
const key = "seenzus-gateway.lang";
const browserLanguage = (): Language =>
  /^zh/i.test(navigator.language || navigator.languages?.[0] || "") ? "zh" : "en";

function initialLanguage(): Language {
  try {
    const saved = localStorage.getItem(key);
    if (saved === "zh" || saved === "en") return saved;
  } catch { /* Storage can be disabled. */ }
  return browserLanguage();
}

let language = initialLanguage();
const listeners = new Set<(lang: Language) => void>();
export const tr = (zh: string, en: string) => language === "zh" ? zh : en;

export function downloadLabel(version?: string) {
  return version
    ? tr("seenzus-gateway v" + version + " 正在下载", "Downloading seenzus-gateway v" + version)
    : tr("正在下载更新", "Downloading update");
}

function apply(lang: Language) {
  language = lang;
  document.documentElement.lang = tr("zh-CN", "en");
  document.title = tr("seenzus-gateway · 本地网关", "seenzus-gateway · Local Gateway");
  for (const notify of listeners) notify(lang);
}
apply(language);

export function toggleLanguage() {
  const next = language === "zh" ? "en" : "zh";
  try {
    localStorage.setItem(key, next);
  } catch { /* Keep the selection in memory. */ }
  apply(next);
}

window.addEventListener("storage", (event) => {
  if (event.key !== key && event.key !== null) return;
  try {
    if (event.storageArea !== localStorage) return;
    // Read the latest preference even if several tab events are queued.
    const saved = localStorage.getItem(key);
    if (saved === "zh" || saved === "en") apply(saved);
    else if (saved === null) apply(browserLanguage());
  } catch { /* Keep this tab's in-memory selection. */ }
});

// Subscribe at the app root so the existing component tree and form state survive.
export function useLang() {
  const [lang, setLang] = useState(language);
  useLayoutEffect(() => {
    listeners.add(setLang);
    setLang(language);
    return () => { listeners.delete(setLang); };
  }, []);
  return lang;
}

// Local feedback can outlive a language switch. Keep server-provided fields intact.
const notices = new Map([
  ["无法连接本地网关，请检查网络后重试。", "Can't reach the local gateway. Check your network and try again."],
  ["网关响应无法读取。", "Couldn't read the gateway response."],
  ["操作未完成，请重试。", "The action didn't finish. Try again."],
  ["当前版本暂不提供此集成。", "This integration is not available in the current release."],
  ["授权会话地址无效。", "The authorization link is invalid."],
  ["操作未完成，请稍后重试。", "The action didn't finish. Try again later."],
  ["请复制小米登录后新页面的完整网址，再试一次。", "Copy the full URL from the page that opened after signing in to Xiaomi and try again."],
  ["浏览器未开放剪贴板权限，请直接在下方输入框按 Ctrl+V / ⌘V 粘贴。", "Clipboard access is unavailable. Paste in the field below using Ctrl+V or ⌘V."],
  ["配对回跳参数无效，请返回发起配对的页面。", "Invalid pairing response. Return to the page where you started pairing."],
  ["验证通过，指令可以执行。", "Command validated. It's ready to run."],
  ["指令已发送，已请求刷新设备状态。", "Command sent. Refreshing device status."],
  ["登录链接无效，请重新运行 seenzus-gateway ui。", "Invalid sign-in link. Run seenzus-gateway ui again."],
  ["登录链接已失效，请重新运行 seenzus-gateway ui。", "Sign-in link expired. Run seenzus-gateway ui again."],
  ["配对未完成，请核对环境并重新生成邀请。", "Pairing incomplete. Check the environment and generate a new invitation."],
  ["配对邀请已更新，已保留新邀请。请核对后再操作。", "The invitation changed. The new invitation is still active. Review it before continuing."],
  ["回调网址无效或已使用，请检查配对状态。", "The callback URL is invalid or has already been used. Check the pairing status."],
  ["请粘贴授权完成后浏览器地址栏里的完整回调网址。", "Paste the full callback URL from the address bar after authorization."],
  ["无法读取剪贴板，请在输入框内粘贴回调网址。", "Can't read the clipboard. Paste the callback URL into the field."],
  ["配对码已到期，请重新生成。", "Pairing code expired. Generate a new one."],
  ["登录证明已过期或无效，请重新登录。", "Your sign-in proof is invalid or expired. Sign in again."],
  ["未能忽略此版本，请重试。", "Couldn't dismiss this version. Try again."],
  ["更新未完成，请重新检查版本。", "Update incomplete. Check for updates again."],
  ["暂时无法检查更新，请稍后重试。", "Can't check for updates right now. Try again later."],
  ["当前没有有效邀请，可重新生成", "No active invitation. You can generate a new one."],
]);
// Only local copy is shown for gateway faults. Register each pair with
// feedback too so notices already on screen follow language changes.
const faults = new Map<string, string>();
function fault(codes: string, zh: string, en: string) {
  for (const code of codes.split(" ")) faults.set(code, zh);
  notices.set(zh, en);
}
fault("cleanup_pending", "远端暂未确认清理。服务可能离线，或数据源已在远端删除。网关会自动重试。", "Remote cleanup is unconfirmed. The service may be offline or the source may have been deleted. The gateway will retry.");
fault("unbind_offline", "无法连接云端，已保留本地绑定。网关将自动复查。", "The cloud is unreachable. The gateway kept the binding and will check again.");
fault("unbind_unverified", "云端尚未确认解绑，已保留本地绑定。", "Cloud removal is unconfirmed. The local binding has been kept.");
fault("unbind_revoking", "云端正在撤销旧连接，网关将自动复查。", "The cloud is revoking the old connection. The gateway will check again.");
fault("insufficient_permission", "权限不足或配对委托已撤销，已保留本地绑定。请在 seenzus App 中核对权限。", "Permission denied or the pairing delegation was revoked. The binding was kept. Check access in the seenzus app.");
fault("force_not_allowed", "仅在无法连接云端时可强制本地解绑。", "Force local removal is available only when the cloud is unreachable.");
fault("cloud_not_synced", "云端数据源尚未同步删除，请稍后在 seenzus App 中手动移除。", "Cloud deletion was not synced. The source may still appear in seenzus. Check the app and remove it manually if needed.");
fault("binding_changed", "seenzus 绑定已变更，请刷新并核对当前绑定后重试。", "The seenzus binding has changed. Refresh and check the current binding before retrying.");
fault("already_bound", "请先解除当前绑定，再重新配对。", "Unpair the current connector before pairing again.");
fault("pending_commit", "正在等待 seenzus 确认绑定，请勿重复授权。", "Waiting for seenzus to confirm pairing. Do not authorize again.");
fault("provisioning_busy", "正在配置无线网络，请稍后重试。", "Wi-Fi setup is in progress. Try again later.");
fault("pairing_busy", "配对或网络配置正在进行，请等待完成。", "Pairing or network setup is in progress. Wait for it to finish.");
fault("pairing_commit_rejected", "seenzus 未确认绑定，请重新配对。", "seenzus did not confirm the binding. Pair again.");
fault("pairing_denied", "配对授权被拒绝，请重新生成邀请。", "Pairing was denied. Generate a new invitation.");
fault("pairing_failed pairing_exchange_failed", "配对未完成，请核对环境并重新生成邀请。", "Pairing incomplete. Check the environment and generate a new invitation.");
fault("pairing_changed", "配对邀请已更新，请刷新后重试。", "The pairing invitation changed. Refresh and try again.");
fault("pairing_environment", "已有其他环境的配对邀请，请先取消该邀请。", "Cancel the existing invitation for the other environment first.");
fault("pairing_issuer_invalid", "配对管理员授权已失效，请重新登录。", "The pairing administrator's authorization expired. Sign in again.");
fault("device_flow_unsupported", "此服务尚不支持扫码配对，请升级服务后重试。", "Update the pairing service to use Device Flow.");
fault("broker_tls_required tls_required", "请使用加密连接。", "Use an encrypted connection.");
fault("lan_unavailable", "局域网不可用，请检查网络或使用中继配对。", "Check your local network or use relay pairing.");
fault("connector_unavailable", "连接器暂不可用，请检查存储和网络后重试。", "The connector is unavailable. Check storage and network connectivity.");
fault("invalid_binding kind", "连接器配置无效，请核对配对信息。", "Invalid connector settings. Check the pairing details.");
fault("unavailable not_running runtime_not_ready engine_not_ready activation_unavailable", "服务尚未就绪，请稍后重试。", "The service isn't ready. Try again later.");
fault("invalid_request invalid_argument invalid_json request missing_argument invalid_action invalid_agent invalid_catalog_request invalid_flow_arguments", "请求无效，请检查输入后重试。", "Invalid request. Check your input and try again.");
fault("invalid_login", "登录失败，请检查网关访问令牌。", "Sign-in failed. Check the gateway access token.");
fault("owner_denied", "请检查本地账号、密码或一次性确认码。若已完成设置，请刷新后登录。", "Check the local account, password or setup code. If setup is complete, reload to sign in.");
fault("owner_username", "账号区分大小写，限 1–32 位。以英文字母开头，可用英文字母、数字和 . _ -", "Use 1–32 case-sensitive characters. Start with a letter and use A–Z, a–z, digits or . _ -");
fault("owner_code_format", "请输入完整 26 位确认码，仅限英文字母和数字 2–7，勿填 6 位短码。", "Enter all 26 letters and digits 2–7, not a six-digit code.");
fault("owner_password", "密码去掉首尾空白后至少 12 个字符，原文最多 512 字节。", "Use at least 12 characters excluding outer whitespace and at most 512 UTF-8 bytes in total.");
fault("owner_limited", "尝试过多，请一分钟后再试。", "Too many attempts. Try again in one minute.");
fault("owner_unavailable", "无法读取本地账号，请在网关主机上检查数据目录。", "Check the owner record in the gateway data directory.");
fault("owner_install_mismatch", "请选择此网关安装实例的备份。", "Choose a backup of this gateway installation.");
fault("password_mismatch", "两次输入的密码不一致。", "The passwords do not match.");
fault("login_required session_unavailable", "会话已失效，请重新登录。", "Session expired. Sign in again.");
fault("authorization_required invalid_authorization", "请先完成授权。", "Complete authorization first.");
fault("read_only forbidden", "需要可写的管理员权限。", "Writable administrator access is required.");
fault("local_only", "请在网关所在的电脑上操作。", "Perform this action on the gateway computer.");
fault("confirmation_required", "请先确认此操作。", "Confirm this action first.");
fault("stale_revision flow_step_changed approval_changed", "当前步骤已更新，请刷新后重试。", "This step has changed. Refresh and try again.");
fault("authorization_busy authorization_conflict reauth_busy", "已有授权正在进行，请先完成或取消。", "Finish or cancel the active authorization first.");
fault("agent_limit session_limit ticket_limit", "已达到数量上限，请先清理不再使用的授权。", "Limit reached. Remove unused authorizations first.");
fault("not_found unknown_token", "找不到指定的项目，请刷新后重试。", "Item not found. Refresh and try again.");
fault("manual_action_required", "网关已拒绝这项高风险操作。请本人在设备上或原厂 App 中手动完成。", "The gateway blocked this high-risk action. Complete it yourself on the device or in the manufacturer's app.");
fault("readback_timeout", "设备状态尚未确认，请刷新后查看。", "Device state is unconfirmed. Refresh to check it.");
fault("invalid_backup", "备份无效，请检查备份文件。", "Invalid backup. Check the backup file.");
fault("restore_pending runtime_recovery_pending", "网关正在等待恢复，请先完成恢复。", "Gateway recovery is pending. Finish recovery first.");
// Translate the server's control advice rather than displaying arbitrary
// backend text. Older gateways may still suggest retrying a lost write.
const unconfirmedAdvice = "The action may already have taken effect. Read the current device state and timestamp first. Never automatically retry or resend the command.";
const uncertain = "控制结果未确认。请先查看设备当前状态与更新时间，勿盲目重复发送控制指令。";
const mayHaveActed = "指令可能已生效。请先查看设备当前状态与更新时间，勿盲目重复发送控制指令。";
notices.set(uncertain, "Command outcome unknown. Check the current device state and last update time first. Do not resend the command blindly.");
notices.set(mayHaveActed, "The action may already have taken effect. Check the current device state and last update time first. Do not resend the command blindly.");

export function controlFaultMessage(code: string, suggestion?: string) {
  if (code === "manual_action_required") return faultMessage(code);
  if (suggestion === unconfirmedAdvice) return feedback(mayHaveActed);
  if (["network", "invalid_response", "unavailable", "engine_unavailable", "timeout", "readback_timeout",
       "control_outcome_unknown", "outcome_unknown", "operation_failed"].includes(code) || !faults.has(code))
    return feedback(uncertain);
  return faultMessage(code);
}

export function faultMessage(code: unknown) {
  return feedback((typeof code === "string" && faults.get(code)) || "操作未完成，请重试。");
}
const originals = new Map(Array.from(notices, ([zh, en]) => [en, zh]));
export function feedback(text: string) {
  return (language === "zh" ? originals : notices).get(text) ?? text;
}
