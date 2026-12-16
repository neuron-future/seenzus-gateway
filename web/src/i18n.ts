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
const originals = new Map(Array.from(notices, ([zh, en]) => [en, zh]));
export function feedback(text: string) {
  return (language === "zh" ? originals : notices).get(text) ?? text;
}
