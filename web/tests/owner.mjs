import assert from "node:assert/strict";
import { spawnSync } from "node:child_process";
import { createHash, randomBytes } from "node:crypto";
import { access } from "node:fs/promises";
import { createServer } from "node:http";
import { connect } from "node:net";
import path from "node:path";
import { chromium } from "playwright-core";
import { project } from "./browser.mjs";

if (process.argv[2] !== "--driver") {
  const result = spawnSync("go", ["test", "-count=1", "-run", "^TestOwnerChromium$", "-v", "./internal/daemon"], {
    cwd: project, stdio: "inherit", env: { ...process.env, SEENZUS_GATEWAY_CHROMIUM_FIXTURE: "1" },
  });
  process.exit(result.status ?? 1);
}

const { DatabaseSync } = await import("node:sqlite");
let input = "";
for await (const chunk of process.stdin) input += chunk;
const { ca, sites, localURL, temp } = JSON.parse(input);
const endpoints = new Map(sites.map(s => [new URL(s.origin).host, s.port]));
const proxy = createServer((_, res) => { res.writeHead(403); res.end(); });
proxy.on("connect", (req, client, head) => {
  const port = endpoints.get(req.url);
  client.on("error", () => {});
  if (!port) return client.destroy();
  const server = connect(port, "127.0.0.1", () => {
    client.write("HTTP/1.1 200 Connection Established\r\n\r\n");
    if (head.length) server.write(head);
    client.pipe(server).pipe(client);
  });
  server.on("error", () => client.destroy());
  server.on("close", () => client.destroy());
  client.on("close", () => server.destroy());
});
await new Promise(resolve => proxy.listen(0, "127.0.0.1", resolve));
let executablePath;
for (const candidate of [process.env.SEENZUS_GATEWAY_CHROMIUM, "C:/Program Files/Google/Chrome/Application/chrome.exe",
  "C:/Program Files (x86)/Microsoft/Edge/Application/msedge.exe", "/usr/bin/chromium", "/Applications/Google Chrome.app/Contents/MacOS/Google Chrome"]) {
  if (!candidate) continue;
  if (await access(candidate).then(() => true, () => false)) { executablePath = candidate; break; }
}
const profile = path.join(temp, "profile");
// Preserve a direct loopback socket for the local tab, with the proxy
// handling the synthetic private IPs only.
process.env.PLAYWRIGHT_DISABLE_FORCED_CHROMIUM_PROXIED_LOOPBACK = "1";
const launch = () => chromium.launchPersistentContext(profile, {
  executablePath, headless: true, locale: "zh-CN", ignoreHTTPSErrors: false,
  proxy: { server: "http://127.0.0.1:" + proxy.address().port, bypass: new URL(localURL).host },
  args: ["--disable-background-networking", "--disable-component-update", "--disable-quic",
    "--host-resolver-rules=MAP * ~NOTFOUND,EXCLUDE 127.0.0.1"],
});
let ctx;
const wait = { timeout: 12000 };
async function openTabs() {
  for (const s of sites) {
    const p = s.page = await ctx.newPage();
    p.setDefaultTimeout(12000);
    await p.goto(s.origin);
  }
}
async function check(s) {
  const p = s.page;
  await p.locator(".sidebar .gateway-id").getByText(s.name, {exact: true}).waitFor();
  assert.equal(await p.title(), s.name + " · " + new URL(s.origin).host);
  await p.locator(".device-row").filter({hasText: new RegExp(s.name, "i")}).first().waitFor();
  assert.equal(await p.locator(".device-row").count(), 1);
}
async function login(s, setup = false, remember = true) {
  const p = s.page;
  await p.bringToFront();
  const form = p.locator(".owner-form");
  await form.waitFor();
  await form.locator("[name=username]").fill("Test.Admin_7");
  if (setup) {
    const heading = s === sites[2] ? "设置本地管理员" : "升级本地登录";
    await p.getByRole("heading", {name: heading}).waitFor();
    await p.locator(".lang-toggle").click();
    await p.getByRole("heading", {name: s === sites[2] ? "Set up local owner" : "Upgrade local sign-in"}).waitFor();
    await form.locator("[name=code]").fill(s.code.toLowerCase());
    s.password = randomBytes(18).toString("hex");
    await form.locator("[name=confirm]").fill(s.password);
  }
  await form.locator("[name=password]").fill(s.password);
  await form.locator("[name=remember]").setChecked(remember);
  await form.locator("button").click();
  await check(s);
}
try {
  ctx = await launch();
  // Seed only the disposable profile's Chromium certificate database, using
  // CertificateMetadata.trust.trust_type = TRUSTED. Never bypass TLS validation.
  const initial = ctx.pages()[0];
  await initial.goto("chrome://certificate-manager/localcerts");
  await initial.waitForTimeout(900);
  await ctx.close();
  const db = new DatabaseSync(path.join(profile, "Default", "ServerCertificate"));
  const der = Buffer.from(ca, "base64");
  db.prepare("INSERT INTO certificates VALUES (?,?,?)").run(
    createHash("sha256").update(der).digest("hex"), der, Buffer.from("0a020803", "hex"));
  db.close();
  ctx = await launch();
  console.log("Chromium", ctx.browser().version());
  await openTabs();
  const [a,b,c] = sites;
  const stale = await ctx.newPage();
  await stale.goto(localURL);
  const staleForm = stale.locator(".owner-form");
  await staleForm.locator("[name=code]").waitFor(wait);
  const navigationCount = await stale.evaluate(() => performance.timeOrigin);
  for (const s of sites) await login(s,true);
  // This tab cannot receive a storage event from the other origin.
  await stale.bringToFront();
  const candidate = randomBytes(18).toString("hex");
  await staleForm.locator("[name=code]").fill("123456");
  await staleForm.locator("[name=password]").fill(candidate);
  await staleForm.locator("[name=confirm]").fill(candidate);
  await staleForm.locator("button").click();
  await staleForm.getByText(/勿填 6 位短码/).waitFor(wait);
  await staleForm.locator("[name=code]").fill("A".repeat(26));
  for (const bad of ["😁".repeat(6), "中".repeat(171)]) {
    await staleForm.locator("[name=password]").fill(bad);
    await staleForm.locator("button").click();
    await staleForm.getByText(/最多 512 字节/).waitFor(wait);
  }
  await staleForm.locator("[name=password]").fill(candidate);
  const rejected = stale.waitForResponse(r => r.url().endsWith("/owner-setup"));
  await staleForm.locator("button").click();
  assert.equal((await rejected).status(), 401);
  await stale.getByRole("heading", {name:"登录网关"}).waitFor(wait);
  assert.equal(await staleForm.locator("[name=code]").count(), 0);
  assert.equal(await staleForm.locator("[role=alert]").count(), 0);
  assert.equal(await staleForm.locator("[name=password]").inputValue(), "");
  assert.equal(await stale.evaluate(() => performance.timeOrigin), navigationCount);
  await stale.close();
  const cookies = await ctx.cookies();
  assert.equal(new Set(cookies.map(x => x.name)).size,3);
  assert.ok(cookies.every(x => x.httpOnly && x.secure && x.sameSite === "Strict"));
  await a.page.evaluate(() => fetch("/fixture/change", {method:"POST"}).then(r => r.status));
  for (const s of [b,c,a]) { await s.page.reload(); await check(s); }
  for (const [s, reading] of [[a,"15"],[b,"22"],[c,"33"]]) {
    await s.page.locator(".device-row").click();
    await s.page.locator(".entity-card .value").filter({hasText:reading}).waitFor(wait);
    await s.page.keyboard.press("Escape");
  }
  await a.page.reload();
  await check(a);
  await a.page.getByRole("button",{name:"Sign out",exact:true}).click();
  await a.page.locator(".owner-form").waitFor();
  for (const s of [b,c]) { await s.page.reload(); await check(s); }
  await login(a);
  await ctx.close();
  ctx = await launch();
  await openTabs();
  for (const s of sites) await check(s);
  await a.page.evaluate(() => fetch("/fixture/restart",{method:"POST"}).then(r => r.status));
  await a.page.reload();
  await login(a);
  for (const s of [b,c]) { await s.page.reload(); await check(s); }
  await c.page.bringToFront();
  await c.page.evaluate(() => fetch("/fixture/expire",{method:"POST"}).then(r => r.status));
  const freshState = c.page.waitForResponse(r => r.url().endsWith("/owner-state"), wait);
  await c.page.locator(".device-row").click();
  assert.equal((await freshState).status(), 200);
  await login(c, false, false);
  await c.page.reload();
  await check(c);
  await ctx.close();
  ctx = await launch();
  await openTabs();
  await c.page.locator(".owner-form").waitFor();
  for (const s of [a,b]) await check(s);
  console.log("PASS: three TLS origins, stale loopback form to login after 401, offline headless setup + migration, zh/en, local readings, logout, reopen, A restart, C expiry refresh and session-only login");
} catch (e) {
  // Form values and protocol traces never enter test output.
  console.error(e.name, e.message.split("\n")[0].slice(0,160),
    e.stack.split("\n").filter(v => v.includes("owner.mjs")).join(" "));
  process.exitCode = 1;
} finally {
  await ctx?.close();
  proxy.close();
}
