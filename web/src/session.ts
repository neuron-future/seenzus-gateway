import { feedback } from "./i18n";
// The proof is scoped by the browser to scheme, host and port. The HttpOnly
// cookie and server-side session are also required to authorize any request.
const key = "seenzus-gateway.web.session-proof.v1";
type StoredProof = { value: string; expires: number };
let memory: StoredProof | null = null;
let timer: number | undefined;
const proofListeners = new Set<() => void>();

// Notify without exposing credentials in an event, URL or component props.
export function subscribeProof(listener: () => void) {
  proofListeners.add(listener);
  return () => {
    proofListeners.delete(listener);
  };
}

function proofChanged() {
  for (const listener of proofListeners) listener();
}

function read(): StoredProof | null {
  try {
    const value = localStorage.getItem(key) || sessionStorage.getItem(key);
    return value ? JSON.parse(value) : memory;
  } catch {
    return memory;
  }
}

function clear() {
  memory = null;
  clearTimeout(timer);
  try {
    localStorage.removeItem(key);
    sessionStorage.removeItem(key);
  } catch {
    /* Memory-only browser mode. */
  }
  proofChanged();
}

function schedule(record: StoredProof) {
  clearTimeout(timer);
  timer = window.setTimeout(
    () => {
      if (read()?.value === record.value && Date.now() >= record.expires) {
        clear();
        window.dispatchEvent(new Event("seenzus-gateway:expired"));
      }
    },
    Math.max(0, record.expires - Date.now()) + 1,
  );
}

export function sessionProof(): string | undefined {
  const record = read();
  if (!record) return;
  if (
    typeof record.value !== "string" ||
    !/^[a-f0-9]{64}$/.test(record.value) ||
    !Number.isFinite(record.expires) ||
    record.expires <= Date.now()
  ) {
    clear();
    return;
  }
  schedule(record);
  return record.value;
}

export function rememberSession(data: {
  proof?: string;
  proof_expires_at?: string;
}, remember = true) {
  const expires = Date.parse(data?.proof_expires_at || "");
  if (
    typeof data?.proof !== "string" ||
    !/^[a-f0-9]{64}$/.test(data.proof) ||
    !Number.isFinite(expires) ||
    expires <= Date.now()
  ) {
    throw new Error(feedback("登录证明已过期或无效，请重新登录。"));
  }
  memory = { value: data.proof, expires };
  try {
    (remember ? sessionStorage : localStorage).removeItem(key);
    (remember ? localStorage : sessionStorage).setItem(key, JSON.stringify(memory));
  } catch {
    /* Keep in memory for this page. */
  }
  schedule(memory);
  proofChanged();
}

export function forgetSession(value?: string) {
  // A response from an old tab/session must not clear a newer sign-in.
  if (read()?.value !== value) return false;
  clear();
  return true;
}

window.addEventListener("storage", (e) => {
  if (e.storageArea !== localStorage || (e.key !== key && e.key !== null))
    return;
  memory = null;
  clearTimeout(timer);
  proofChanged();
  window.dispatchEvent(new Event("seenzus-gateway:session-changed"));
});
