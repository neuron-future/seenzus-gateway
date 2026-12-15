import { useEffect, useState } from "preact/hooks";
import { sessionProof, subscribeProof } from "./session";

export function BrandIcon({ domain, name }: { domain: string; name: string }) {
  const [revision, refresh] = useState(0);
  useEffect(() => subscribeProof(() => refresh((n) => n + 1)), []);
  const [asset, setAsset] = useState<{ domain: string; url: string } | null>(
    null,
  );
  useEffect(() => {
    setAsset(null);
    if (!/^[a-z0-9_]{1,64}$/.test(domain)) return;
    const proof = sessionProof();
    if (!proof) return;
    const ctrl = new AbortController();
    let url = "";
    async function load() {
      try {
        const r = await fetch("/api/web/icon/" + domain, {
          headers: { "X-seenzus-gateway-Web": "1", "X-seenzus-gateway-Session-Proof": proof! },
          credentials: "same-origin",
          redirect: "error",
          signal: ctrl.signal,
        });
        if (
          !r.ok ||
          !["image/png", "image/webp"].includes(
            r.headers.get("Content-Type")?.split(";")[0] || "",
          )
        )
          return;
        const b = await r.blob();
        if (ctrl.signal.aborted) return;
        url = URL.createObjectURL(b);
        setAsset({ domain, url });
      } catch {
        /* The monogram is visible while offline or loading. */
      }
    }
    void load();
    return () => {
      ctrl.abort();
      if (url) URL.revokeObjectURL(url);
    };
  }, [domain, revision]);
  return (
    <span class="brand-icon" aria-hidden="true">
      {asset?.domain === domain ? (
        <img alt="" src={asset.url} onError={() => setAsset(null)} />
      ) : (
        Array.from(name.trim() || domain || "?")
          .slice(0, 1)
          .join("")
          .toUpperCase()
      )}
    </span>
  );
}
