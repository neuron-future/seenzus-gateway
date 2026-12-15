// Run only against the dedicated loopback gateway created for browser acceptance.
import assert from "node:assert/strict";
import { writeFile } from "node:fs/promises";
import { createServer } from "node:http";
import path from "node:path";
import { browser, widthOK, evidenceBase } from "./browser.mjs";
const base = new URL(process.argv[2]);
if (
  base.protocol !== "http:" ||
  !["127.0.0.1", "localhost", "[::1]"].includes(base.hostname) ||
  base.username ||
  base.password ||
  base.search ||
  base.hash ||
  base.pathname !== "/"
)
  throw Error("Use an isolated loopback HTTP gateway origin.");
// No operator credential is consumed. A real loopback browser must bootstrap.
let starts = 0,
  unexpectedCloudRoutes = 0;
const relay = createServer((req, res) => {
  res.setHeader("Content-Type", "application/json");
  req.resume();
  if (
    req.method === "POST" &&
    req.url === "/api/integrations/ha/web-pairing/session"
  ) {
    starts++;
    return res.end(
      JSON.stringify({
        ok: true, sessionId: "wps_visual", flow: "device", protocolVersion: 2, environment: "custom",
        deviceSecret: "A".repeat(43), interval: 1, status: "pending", expiresAt: new Date(Date.now()+60000).toISOString(),
        pairingPageUrl: relayOrigin + "/pair?session_id=wps_visual",
      }),
    );
  }
  if (
    req.method === "POST" &&
    req.url === "/api/integrations/ha/web-pairing/session/poll"
  )
    return res.end(
      JSON.stringify({ ok: true, status: "pending", sessionId: "wps_visual" }),
    );
  unexpectedCloudRoutes++;
  res.writeHead(404);
  res.end();
});
await new Promise((resolve) => relay.listen(0, "127.0.0.1", resolve));
const relayOrigin = "http://127.0.0.1:" + relay.address().port;
try {
  await browser(
    process.argv[3] || path.join(evidenceBase, "browser-live"),
    async (page, ctx, out) => {
      const apiErrors = [],
        external = [];
      page.on("pageerror", () => apiErrors.push("uncaught exception"));
      await ctx.route("**/*", (route) => {
        if (new URL(route.request().url()).origin !== base.origin) {
          external.push(route.request().resourceType());
          return route.abort();
        }
        // Route only the test browser’s production preset to the isolated fixture.
        const req = route.request();
        if (new URL(req.url()).pathname === "/api/web/command" && req.method() === "POST") {
          const command = req.postDataJSON();
          if (command.group === "connector" && command.action === "bind" && command.args.operation === "start") {
            assert.equal(command.args.environment, "cn");
            Object.assign(command.args, { environment: "custom", api_base: relayOrigin + "/api" });
            return route.continue({ postData: JSON.stringify(command) });
          }
        }
        return route.continue();
      });
      await page.goto(base.href);
      await page.getByRole("heading", { name: "设备总览" }).waitFor();
      await page.getByRole("switch", { name: /Mosquitto/ }).waitFor();
      const desktop = await widthOK(page);
      await page.screenshot({ path: path.join(out, "dashboard-desktop.png") });
      const devices = await page.locator(".device-row").count();
      if (devices) {
        await page.locator(".device-row").first().click();
        await page.getByRole("dialog").waitFor();
        await page.locator("article.entity-card").first().waitFor();
        await page.getByRole("button", { name: "关闭", exact: true }).click();
      }
      const shot = async (name, mask = []) => {
        await widthOK(page);
        await page.screenshot({
          path: path.join(out, name + ".png"),
          mask,
          maskColor: "#747579",
        });
      };
      const click = (name) =>
        page.getByRole("button", { name, exact: true }).click();
      await click("切换深色外观");
      await shot("dashboard-dark");
      await click("切换浅色外观");
      await page
        .getByRole("button", { name: "通过 Agent 添加", exact: true })
        .last()
        .click();
      await page.getByRole("dialog").waitFor();
      assert.equal(
        await page.getByRole("button", { name: "复制口令" }).count(),
        3,
      );
      await shot("agent-guide");
      await click("Agent / MCP 接入");
      await page.getByRole("heading", { name: "MCP 接入" }).waitFor();
      await click("绑定 seenzus");
      await page.getByRole("button", { name: "生成配对链接" }).waitFor();
      assert.equal(starts, 0);
      assert.equal(await page.locator(".pair-card .paste-form, .pair-card .mode-choice, .pair-card .advanced").count(), 0);
      await page.locator(".pair-card").screenshot({ path: path.join(out, "pair-default.png") });
      assert.equal(await page.locator(".pair-card .presets button").count(), 2);
      await click("生成配对链接");
      await page.getByRole("img", { name: "配对授权二维码" }).waitFor();
      assert.equal(starts, 1);
      await page
        .locator(".pair-card")
        .screenshot({ path: path.join(out, "pair-relay.png") });
      await click("取消配对");
      await page.getByLabel("配对授权二维码").waitFor({ state: "hidden" });
      await click("实时日志与备份");
      await page.getByRole("heading", { name: "网关快照" }).waitFor();
      await click("设备总览");
      await page.setViewportSize({ width: 390, height: 844 });
      const mobile = await widthOK(page);
      await shot("dashboard-mobile");
      await click("返回网关");
      const account = page.locator(".account-block .nav-btn").first();
      await account.click();
      await click("重新授权");
      await page.locator(".auth-card .auth-brand").waitFor();
      await shot("auth-mobile");
      await page.goto(base.href);
      await click("退出登录");
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      assert.equal(external.length, 0);
      assert.equal(apiErrors.length, 0);
      assert.equal(unexpectedCloudRoutes, 0);
      const result = {
        passed: true,
        source: "running loopback seenzus-gateway daemon",
        browser: ctx.browser().version(),
        desktop,
        mobile,
        devices,
        external_requests: 0,
        page_errors: 0,
        cloud_mock_requests: starts,
        checked: [
          "loopback bootstrap",
          "light/dark/mobile inventory",
          "live device drawer",
          "Agent guide and MCP navigation",
          "no invite created on opening the relay panel",
          "inline loopback relay pairing and cancellation",
          "focused account reauthorization",
          "logout",
        ],
      };
      await writeFile(
        path.join(out, "report.json"),
        JSON.stringify(result, null, 2),
      );
      console.log(JSON.stringify(result));
    },
  );
} finally {
  relay.closeAllConnections();
  await new Promise((resolve) => relay.close(resolve));
}
