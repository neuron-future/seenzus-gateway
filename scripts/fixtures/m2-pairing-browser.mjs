// Desktop and phone pair with a real isolated daemon, using a loopback provider.
import assert from "node:assert/strict";
import { randomBytes } from "node:crypto";
import { readFileSync } from "node:fs";
import { createServer } from "node:http";
import { browser } from "../../web/tests/browser.mjs";

const input = JSON.parse(readFileSync(0, "utf8"));
const gateway = new URL(input.auth_url);
assert.equal(gateway.protocol, "http:");
assert.equal(gateway.hostname, "127.0.0.1");
assert.match(gateway.pathname, /^\/auth\/[a-f0-9]{64}$/);
assert.ok(Number.isInteger(input.port) && input.port > 0 && input.port < 65536);
const code = randomBytes(24).toString("hex"),
  providerSession = "fixture-cross-device";
let state = "",
  exchangeCount = 0,
  providerError = false;
const provider = createServer(async (req, res) => {
  try {
    const path = req.url;
    const prefix = "/integrations/ha/web-pairing/";
    const json = (obj) => {
      res.writeHead(200, { "Content-Type": "application/json" });
      res.end(JSON.stringify(obj));
    };
    if (req.method === "GET" && path === "/approve") {
      assert.ok(state);
      const redirect = new URL(gateway);
      redirect.search = new URLSearchParams({ code, state }).toString();
      res.writeHead(302, {
        Location: redirect.href,
        "Referrer-Policy": "no-referrer",
        "Cache-Control": "no-store",
      });
      return res.end();
    }
    if (req.method === "GET" && path === prefix + "session/" + providerSession)
      return json({ bound: false });
    let raw = "";
    for await (const chunk of req) raw += chunk;
    const body = JSON.parse(raw);
    if (req.method === "POST" && path === prefix + "session") {
      assert.equal(state, "");
      assert.equal(body.redirectUri, gateway.href);
      assert.match(body.state, /^[a-f0-9]{64}$/);
      state = body.state;
      return json({
        sessionId: providerSession,
        pairingPageUrl: origin + "/approve",
      });
    }
    if (req.method === "POST" && path === prefix + "callback/exchange") {
      assert.equal(body.sessionId, providerSession);
      assert.equal(body.code, code);
      assert.equal(body.state, state);
      assert.equal(exchangeCount, 0);
      exchangeCount++;
      return json({
        sessionId: providerSession,
        mqtt: {
          host: "127.0.0.1",
          port: input.port,
          scheme: "mqtt",
          bridgeId: "m2-cross-device",
          topicRoot: "seenzus/v2",
          username: input.username,
          password: input.password,
        },
      });
    }
    throw Error("unexpected local provider route");
  } catch {
    providerError = true;
    res.writeHead(400);
    res.end();
  }
});
await new Promise((resolve) => provider.listen(0, "127.0.0.1", resolve));
const origin = "http://127.0.0.1:" + provider.address().port;
let step = "desktop_login";
try {
  await browser(process.argv[2], async (desktop, context) => {
    let external = 0;
    const restrict = (ctx) =>
      ctx.route("**/*", (route) => {
        if (
          [gateway.origin, origin].includes(
            new URL(route.request().url()).origin,
          )
        )
          return route.continue();
        external++;
        return route.abort();
      });
    await restrict(context);
    await desktop.goto(gateway.href);

    step = "desktop_pairing";
    await desktop.getByLabel("配对环境").selectOption("custom");
    await desktop.getByLabel("配对服务地址").fill(origin);
    await desktop.getByRole("button", { name: "获取配对链接" }).click();
    await desktop.getByRole("img", { name: "配对授权二维码" }).waitFor();
    const providerLink = await desktop
      .getByRole("link", { name: "打开授权页面" })
      .getAttribute("href");
    assert.equal(providerLink, origin + "/approve");
    const mobileCtx = await context
      .browser()
      .newContext({ viewport: { width: 390, height: 844 }, isMobile: true });
    try {
      await restrict(mobileCtx);
      const phone = await mobileCtx.newPage();
      step = "mobile_login";
      await phone.goto(providerLink);

      step = "mobile_complete";
      await phone
        .getByRole("heading", { name: "授权已完成", exact: true })
        .waitFor();
      assert.equal(new URL(phone.url()).search, "");
      assert.equal(exchangeCount, 1);
      step = "replay_denied";
      await phone.goto(providerLink);
      await phone.getByRole("alert").waitFor();
      assert.equal(exchangeCount, 1);
      step = "owner_isolation";
      await phone.goto(gateway.href);
      await phone.getByRole("alert").waitFor();
      step = "desktop_complete";
      await desktop.bringToFront();
      await desktop
        .getByRole("heading", { name: "授权已完成", exact: true })
        .waitFor();
      assert.equal(external, 0);
      assert.equal(providerError, false);
    } finally {
      await mobileCtx.close();
    }
  });
  console.log("complete");
} catch {
  console.log(step);
  process.exitCode = 1;
} finally {
  provider.closeAllConnections();
  await new Promise((resolve) => provider.close(resolve));
}
