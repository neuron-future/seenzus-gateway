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
      const code = qr(0, "L");
      code.addData(url);
      code.make();
      const n = code.getModuleCount(),
        scale = 4;
      el.width = el.height = (n + 8) * scale;
      const ctx = el.getContext("2d");
      if (!ctx) return;
      ctx.fillStyle = "white";
      ctx.fillRect(0, 0, el.width, el.height);
      ctx.fillStyle = "#111214";
      for (let y = 0; y < n; y++)
        for (let x = 0; x < n; x++)
          if (code.isDark(y, x))
            ctx.fillRect((x + 4) * scale, (y + 4) * scale, scale, scale);
      set(true);
    } catch {
      set(false);
    }
  }, [url]);
  return (
    <canvas
      hidden={!valid}
      class="qr"
      role="img"
      aria-label={tr("配对授权二维码", "Pairing QR code")}
      ref={canvas}
    />
  );
}
