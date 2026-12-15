import assert from "node:assert/strict";
import { readFileSync } from "node:fs";
import { request } from "node:http";
import {
  captureAuthMatrix,
  saveAuthEvidence,
} from "../../web/tests/auth-review.mjs";
import { browser } from "../../web/tests/browser.mjs";

const input = JSON.parse(readFileSync(0, "utf8"));
const url = new URL(input.auth_url);
assert.equal(url.protocol, "http:");
assert.equal(url.hostname, "127.0.0.1");
assert.match(url.pathname, /^\/auth\/[A-Za-z0-9_-]+$/);
let stage = "login";
try {
  await browser(process.argv[2], async (page, context, out) => {
    let externalRequests = 0;
    await context.route("**/*", (route) => {
      if (new URL(route.request().url()).origin === url.origin)
        return route.continue();
      externalRequests++;
      return route.abort();
    });
    // The upstream login host is outside this isolated test. Capture only the
    // attempted navigation in memory, then complete a synthetic callback locally.
    await page.addInitScript(() => {
      window.open = () => null;
    });
    await page.goto(url.href);
    stage = "start";
    await page.getByRole("heading", { name: "登录小米账号" }).waitFor();
    stage = "login_matrix";
    await captureAuthMatrix(page, out, "login");
    stage = "click_login";
    const login = page.getByRole("button", { name: /前往小米登录/ });
    await login.click();
    stage = "locate_callback_link";
    const link = page.getByRole("link", { name: "打开小米登录页" });
    await link.waitFor();
    const authorization = new URL(await link.getAttribute("href"));
    assert.ok(
      authorization.origin === "https://account.xiaomi.com" &&
        authorization.pathname === "/oauth2/authorize",
    );
    const callback = new URL(authorization.searchParams.get("redirect_uri"));
    assert.ok(
      callback.origin === "http://homeassistant.local:8123" &&
        callback.pathname === "/api/webhook/" + input.webhook,
    );
    assert.ok(authorization.searchParams.get("state") === input.state);
    callback.search = new URLSearchParams({
      code: input.code,
      state: input.state,
    }).toString();
    stage = "submit_callback";
    if (input.callback_mode === "paste") {
      await page.getByText("登录后新页面无法访问？", { exact: true }).click();
      await page
        .getByLabel("新页面的网址", { exact: true })
        .fill(callback.href);
      await page.getByRole("button", { name: "提交网址", exact: true }).click();
    } else {
      stage = "callback_socket";
      const response = await new Promise((resolve, reject) => {
        const req = request(
          {
            hostname: "127.0.0.1",
            port: 8123,
            method: "GET",
            path: callback.pathname + callback.search,
            headers: { Host: "homeassistant.local:8123" },
            timeout: 8000,
          },
          (res) => {
            const parts = [];
            res.on("data", (c) => parts.push(c));
            res.on("end", () =>
              resolve({
                status: res.statusCode,
                headers: res.headers,
                body: Buffer.concat(parts).toString("utf8"),
              }),
            );
          },
        );
        req.on("timeout", () => {
          stage = "callback_timeout";
          req.destroy();
        });
        req.on("error", (err) => {
          if (err.code === "ECONNREFUSED") stage = "callback_refused";
          reject(Error("synthetic callback unavailable"));
        });
        req.end();
      });
      stage = "callback_response";
      if (response.status !== 200) {
        if ([400, 403, 404, 409, 410, 503].includes(response.status))
          stage = "callback_http_" + response.status;
        throw Error("Callback did not succeed");
      }
      stage = "callback_html";
      assert.ok(response.headers["content-type"]?.startsWith("text/html"));
      assert.ok(
        ![input.state, input.code, input.webhook].some((v) =>
          response.body.includes(v),
        ),
      );
      assert.equal(response.headers["referrer-policy"], "no-referrer");
      assert.equal(response.headers["cache-control"], "no-store");
      const confirmation = await context.newPage();
      // Replay the exact bytes/headers at an inert URL so no callback parameter
      // reaches browser history, screenshots or Playwright error logs.
      await confirmation.route(url.origin + "/fixture-result", (route) =>
        route.fulfill({
          status: 200,
          headers: {
            "content-type": response.headers["content-type"],
            "content-security-policy":
              response.headers["content-security-policy"],
            "referrer-policy": "no-referrer",
            "cache-control": "no-store",
          },
          body: response.body,
        }),
      );
      await confirmation.goto(url.origin + "/fixture-result");
      await confirmation
        .getByRole("heading", { name: "已收到小米登录结果" })
        .waitFor();
      stage = "callback_matrix";
      await captureAuthMatrix(confirmation, out, "callback");
      await confirmation.close();
    }
    stage = "confirm_entry";
    await page.bringToFront();
    await page
      .getByRole("heading", { name: "账号登录成功" })
      .waitFor({ timeout: 40000 });
    assert.equal(await page.locator("form").count(), 0);
    stage = "handoff_matrix";
    await captureAuthMatrix(page, out, "handoff");
    stage = "complete";
    assert.equal(externalRequests, 0);
    const scenes =
      input.callback_mode === "paste"
        ? ["login", "handoff"]
        : ["login", "callback", "handoff"];
    await saveAuthEvidence(out, scenes, {
      source: "real isolated embedded gateway, Chromium",
      chromium: context.browser().version(),
      passed: true,
      external_requests: 0,
      loopback_callback: input.callback_mode !== "paste",
      original_html_rendered: input.callback_mode !== "paste",
      agent_handoff_without_form: true,
    });
  });
  console.log("complete");
} catch {
  // Browser call logs can contain field values. Expose only the failed checkpoint.
  console.log(stage);
  process.exitCode = 1;
}
