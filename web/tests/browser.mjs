import { chromium } from "playwright-core";
import { access, mkdir, mkdtemp, rm } from "node:fs/promises";
import path from "node:path";
import { fileURLToPath } from "node:url";
export const project = fileURLToPath(new URL("../../", import.meta.url));
export const evidenceBase = process.env.SEENZUS_GATEWAY_OWNER_TEST === "1"
  ? path.join(project, "output", "lan-multi-gateway-59", "tmp", "web")
  : process.env.SEENZUS_GATEWAY_OTA_TEST === "1"
  ? path.join(project, "output", "m4", "m4b-version-ui-web")
  : path.join(project, "output", "m2-5");
export async function browser(output, fn) {
  const target = path.resolve(output);
  if (
    ![evidenceBase, path.join(project, "output", "m2"), path.join(project, "output", "m4")].some((dir) =>
      target.startsWith(dir + path.sep),
    )
  )
    throw Error("Choose an output directory under the fixture evidence root.");
  await mkdir(target, { recursive: true });
  const scratch = await mkdtemp(path.join(target, "chromium-"));
  const candidates = [
    process.env.SEENZUS_GATEWAY_CHROMIUM,
    "C:/Program Files/Google/Chrome/Application/chrome.exe",
    "C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe",
    "/usr/bin/chromium",
  ].filter(Boolean);
  let exe;
  for (const v of candidates) {
    try {
      await access(v);
      exe = v;
      break;
    } catch {}
  }
  if (!exe) throw Error("Set SEENZUS_GATEWAY_CHROMIUM to a local Chromium executable.");
  const ctx = await chromium.launchPersistentContext(
    path.join(scratch, "profile"),
    {
      executablePath: exe,
      headless: true,
      viewport: { width: 1376, height: 900 },
      colorScheme: "light",
      locale: "zh-CN",
      args: [
        "--disable-background-networking",
        "--disable-breakpad",
        "--disable-crash-reporter",
        "--no-first-run",
      ],
      downloadsPath: scratch,
      artifactsDir: scratch,
      env: { ...process.env, TMP: scratch, TEMP: scratch, TMPDIR: scratch },
    },
  );
  try {
    const page = ctx.pages()[0] || (await ctx.newPage());
    page.setDefaultTimeout(15000);
    page.setDefaultNavigationTimeout(45000);
    return await fn(page, ctx, target);
  } finally {
    await ctx.close();
    await rm(scratch, {
      recursive: true,
      force: true,
      maxRetries: 4,
      retryDelay: 180,
    });
  }
}
export async function widthOK(page) {
  const [client, scroll] = await page.evaluate(() => [
    document.documentElement.clientWidth,
    document.documentElement.scrollWidth,
  ]);
  if (scroll > client + 1)
    throw Error("Viewport overflow: " + scroll + " > " + client);
  return client;
}
