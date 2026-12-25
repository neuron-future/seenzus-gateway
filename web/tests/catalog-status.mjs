// Run with node web/tests/catalog-status.mjs after building web/dist.
import assert from "node:assert/strict";
import path from "node:path";
import { browser, evidenceBase, project } from "./browser.mjs";

await browser(path.join(evidenceBase, "catalog-status"), async (page) => {
  await page.route("**/*", (route) => {
    const { origin, pathname } = new URL(route.request().url());
    if (origin !== "https://fixture.invalid") return route.abort();
    const asset = pathname === "/" ? "index.html" : pathname.slice(1);
    if (asset !== "index.html" && !/^assets\/index-[\w-]+\.(css|js)$/.test(asset)) return route.abort();
    return route.fulfill({ path: path.join(project, "web/dist", asset) });
  });
  const failures = [];
  for (const [lang, scope] of [["en", "admin"], ["zh", "read_only"]]) {
    const en = lang === "en";
    const unknown = en ? "Status unavailable" : "状态无法确认";
    const published = en ? "Catalog published" : "目录已发布";
    const waiting = en ? "Waiting for device catalog" : "等待设备目录";
    const refresh = page.getByRole("button", { name: en ? "Refresh data" : "刷新数据" });
    await page.addInitScript(({ lang, scope }) => {
      if (location.search !== "?" + lang) return;
      localStorage.setItem("seenzus-gateway.lang", lang);
      window.replies = { status: null, reads: 0 };
      // Intentionally let a superseded response resolve despite its aborted signal.
      window.fetch = async (url, init) => {
        const { group, action } = JSON.parse(init.body);
        const data = (data) => Response.json({ ok: true, data });
        if (url === "/api/web/me") return data({ scope });
        if (url === "/api/web/tokens" || group === "device") return data([]);
        if (group !== "gateway" || action !== "status") throw Error("Unexpected fixture request");
        const r = window.replies;
        const connector = r.status;
        r.reads++;
        if (r.delay) {
          r.delay = false;
          await new Promise(resolve => { r.release = resolve; });
          r.returned = true;
        }
        return connector
          ? data({ connector, pool: { ready: true } })
          : Response.json({ ok: false }, { status: 503 });
      };
    }, { lang, scope });
    await page.goto("https://fixture.invalid/?" + lang);
    await page.getByRole("button", { name: en ? /seenzus & agents/ : /seenzus 与 Agent 接入/ }).click();
    const panel = page.locator("section.panel").filter({ hasText: en ? "seenzus connector" : "seenzus 连接器" });
    const settle = () => page.waitForFunction(() => !document.querySelector(".top-actions button")?.disabled);
    async function check(label, expected, absent = []) {
      await settle();
      const body = await panel.innerText();
      if (!body.includes(expected) || absent.some(s => body.includes(s))) failures.push(lang + " " + label);
    }
    const snapshot = (count, name = "alpha") => ({
      bound: true, connected: true, catalog_ready: count !== null,
      device_count: count ?? 0, world_name: name, bridge_id: "bridge", binding_id: name.repeat(16),
    });
    async function read(status, delay = false) {
      const before = await page.evaluate(({ status, delay }) => {
        Object.assign(window.replies, { status, delay, returned: false });
        return window.replies.reads;
      }, { status, delay });
      await refresh.click();
      await page.waitForFunction(n => window.replies.reads > n, before);
    }
    const unavailable = async (label) => {
      await check(label, unknown, [published, "alpha", "beta", en ? "Unpair" : "解除绑定", en ? "Not paired" : "未绑定"]);
      if (!(await page.locator(".top-conn").innerText()).includes(unknown)) failures.push(lang + " header " + label);
    };
    await unavailable("initial 503");
    for (const n of [0, 14]) {
      await read(snapshot(n));
      await check("published " + n, published + " · " + n);
      await read(null);
      await unavailable("503 after " + n);
      await read(snapshot(null));
      await check("waiting", waiting, [published]);
    }
    async function overlap(old, current) {
      await read(old, true);
      const before = await page.evaluate(status => {
        window.replies.status = status;
        Object.defineProperty(document, "hidden", { configurable: true, value: true });
        document.dispatchEvent(new Event("visibilitychange"));
        delete document.hidden;
        document.dispatchEvent(new Event("visibilitychange"));
        return window.replies.reads;
      }, current);
      await page.waitForFunction(n => window.replies.reads > n, before);
      await settle();
      await page.evaluate(() => window.replies.release());
      await page.waitForFunction(() => window.replies.returned);
      await page.evaluate(() => new Promise(resolve => requestAnimationFrame(() => requestAnimationFrame(resolve))));
    }
    await overlap(snapshot(0), snapshot(1, "beta"));
    await check("late success after rebind", published + " · 1", ["alpha"]);
    await overlap(null, snapshot(14, "beta"));
    await check("late failure after rebind", published + " · 14", ["alpha", unknown]);
    await overlap(snapshot(14), null);
    await unavailable("late success after 503");
    await read(null);
    await unavailable("continued 503");
    await read(snapshot(0, "beta"));
    await check("recovered empty", published + " · 0");
  }
  assert.deepEqual(failures, []);
  console.log("PASS en/admin and zh/read_only catalog refresh and rebind");
});
