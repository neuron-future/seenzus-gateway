import { tr } from "./i18n";
import { useState, useRef, useEffect } from "preact/hooks";
import qr from "qrcode-generator";

// Byte mode defaults to truncating UTF-16 code units to eight bits.
const utf8 = new TextEncoder();
qr.stringToBytes = (text) => Array.from(utf8.encode(text));
export function QR({ url }: { url: string }) {
  const canvas = useRef<HTMLCanvasElement>(null);
  const [valid, set] = useState(false);
  useEffect(() => {
    const el = canvas.current;
    if (!el) return;
    try {
      // Version 40 holds 2331 bytes at M and 2953 at L. Keep legacy
      // invitations intact when they exceed the M byte-mode capacity.
      const code = utf8.encode(url).length > 2331 ? qr(0, "L") : qr(0, "M");
      code.addData(url);
      code.make();
      const n = code.getModuleCount(),
        quiet = 6,
        modules = n + 2 * quiet,
        scale = 8;
      el.width = el.height = modules * scale;
      const ctx = el.getContext("2d");
      if (!ctx) return;
      ctx.fillStyle = "#ffffff";
      ctx.fillRect(0, 0, el.width, el.height);
      ctx.fillStyle = "#000000";
      for (let y = 0; y < n; y++)
        for (let x = 0; x < n; x++)
          if (code.isDark(y, x))
            ctx.fillRect((x + quiet) * scale, (y + quiet) * scale, scale, scale);
      // Fit whole physical pixels per module, including on a zoomed display.
      const parent = el.parentElement!;
      const fit = () => {
        const width = parent.getBoundingClientRect().width;
        const ratio = window.devicePixelRatio || 1;
        const pixels = Math.max(1, Math.floor((Math.min(width, 320) * ratio) / modules));
        el.style.width = `${(modules * pixels) / ratio}px`;
      };
      fit();
      const observer = new ResizeObserver(fit);
      observer.observe(parent);
      window.addEventListener("resize", fit);
      set(true);
      return () => {
        observer.disconnect();
        window.removeEventListener("resize", fit);
      };
    } catch {
      set(false);
    }
  }, [url]);
  return (
    <div class="qr-frame" hidden={!valid}>
      <canvas
        class="qr"
        role="img"
        aria-label={tr("配对授权二维码", "Pairing QR code")}
        ref={canvas}
      />
    </div>
  );
}
