import assert from "node:assert/strict";
import qr from "qrcode-generator";
import { captureAuthMatrix, saveAuthEvidence } from "./auth-review.mjs";
import { createServer } from "node:http";
import { readFile, writeFile } from "node:fs/promises";
import path from "node:path";
import { randomBytes } from "node:crypto";
import { browser, widthOK, evidenceBase as base, project } from "./browser.mjs";
const evidenceBase = process.env.SEENZUS_GATEWAY_ENGINE_TEST ? path.join(project, "output", "m4", "engine-version") :
  process.env.SEENZUS_GATEWAY_PROGRESS_TEST === "4" ? path.join(project, "output", "m4", "m4-download-progress-p2-r4-browser")
  : process.env.SEENZUS_GATEWAY_PROGRESS_TEST === "3" ? path.join(project, "output", "m4", "m4-download-progress-p2-r3-browser")
  : process.env.SEENZUS_GATEWAY_PROGRESS_TEST === "2" ? path.join(project, "output", "m4", "m4-download-progress-p2-r2-browser")
  : process.env.SEENZUS_GATEWAY_PROGRESS_TEST ? path.join(project, "output", "m4", "m4-download-progress-p2-browser")
  : process.env.SEENZUS_GATEWAY_PAIRING_ENV_TEST ? path.join(project, "output", "m4", "m4-pairing-env-skill-browser")
  : process.env.SEENZUS_GATEWAY_UPDATE_TOAST_TEST === "2" ? path.join(project, "output", "m4", "m4-update-toast-r2-browser")
  : process.env.SEENZUS_GATEWAY_UPDATE_TOAST_TEST ? path.join(project, "output", "m4", "m4-update-toast-browser")
  : process.env.SEENZUS_GATEWAY_I18N_TEST ? path.join(project, "output", "m4", "m4-web-i18n-browser")
  : process.env.SEENZUS_GATEWAY_PAIR_UI_TEST ? path.join(project, "output", "m4", "m4-pair-update-ui-web")
  : process.env.SEENZUS_GATEWAY_PERF_TEST ? path.join(project, "output", "m4", "m4-perf-mqtt-web")
  : process.env.SEENZUS_GATEWAY_OTA_WIRE_TEST ? path.join(project, "output", "m4", "m4-gh-ota-r2-web")
  : process.env.SEENZUS_GATEWAY_M4A_TEST ? path.join(project, "output", "m4") : process.env.SEENZUS_GATEWAY_HOTFIX_TEST
  ? path.join(base, process.env.SEENZUS_GATEWAY_HOTFIX_TEST === "3" ? "m3-hotfix3" : process.env.SEENZUS_GATEWAY_HOTFIX_TEST === "2" ? "m3-hotfix2" : "m3-hotfix")
  : base;
const callbackFixture = "http://homeassistant.local:8123/api/webhook/fixture-synthetic?code=opaque-fixture-result&state=fixture-callback-state";
const dist = path.join(project, "web", "dist");
const now = new Date().toISOString();
const entity = (id, domain, name, state, unit) => ({
  id,
  domain,
  name,
  state,
  available: true,
  attributes: { unit_of_measurement: unit },
  last_updated: now,
  main_feature: true,
});
let removalResult;
const accounts = [
  { entry_id: "acc1", domain: "mqtt", title: "工作室", state: "loaded" },
  { entry_id: "acc2", domain: "zigbee", title: "楼上", state: "loaded" },
];
const devices = [
  ["书房温湿度计", "Aqara", "Temperature", "sensor", 22.8, "°C", "acc1"],
  ["工作台灯", "Desk", "Studio Light", "switch", "off", "", "acc1"],
  ["玄关门磁", "Aqara", "Door Sensor", "binary_sensor", "off", "", "acc2"],
  ["空气质量监测器", "Studio", "Air Monitor", "sensor", 487, "ppm", "acc1"],
  [
    "二层客厅阅读区与走廊温度计",
    "Aqara",
    "Environment Monitor T1",
    "sensor",
    21.3,
    "°C",
    "acc2",
  ],
].map(([name, manufacturer, model, domain, state, unit, account], i) => ({
  id: "dev" + i,
  name,
  manufacturer,
  model,
  online: i !== 4,
  sources: [
    { id: account, title: accounts.find((v) => v.entry_id === account).title },
  ],
  entities: [
    entity(domain + ".fixture" + i, domain, name, String(state), unit),
  ],
}));
const services = ["mosquitto", "zigbee2mqtt", "matter-server"].map(
  (name, i) => ({ name, enabled: i < 2, running: i < 2 }),
);
const tokens = [],
  backups = [{ id: "snapshot-fixture", bytes: 1048576, created: now }],
  sessions = new Map();
const admin = randomBytes(24).toString("hex"),
  ro = randomBytes(24).toString("hex");
const cookies = new Map();
const sessionOwners = new Map();
const pairingState = randomBytes(32).toString("hex");
let holdGateway, holdCheck;
const reauthLanguages = [];
let autoLogin = false,
  validTicket = null,
  bootstrapCount = 0,
  ticketCount = 0,
  independent = false,
  paired = false,
  removalReason = "pairing_missing_catalog_removal_proof",
  cleanupPending = false,
  bridgeID = "bridge-fixture",
  bindingID = "a".repeat(64),
  replaceBeforeUnbind = false,
  unbindCalls = 0,
  cloudMode = "",
  machineName = "Studio",
  current = null,
  generation = 0,
  cancelled = 0,
  successfulIcon = 0,
  brandAuth = 0,
  rejectedCancel = 0,
  completedReads = 0,
  confirmPending = false,
  inspections = 0,
  insertBeforeStart = null,
  startConflicts = 0,
  approvals = 0,
  rejections = 0;
const releaseNotes = "https://github.com/neuron-future/seenzus-gateway-releases/releases/tag/v0.4.0";
const prepared = {
  mode: "native",
  state: "ready",
  current_version: "0.3.0",
  latest_version: "0.4.0",
  notes_url: releaseNotes,
};
let update, checkResult, readProgress,
  statusCalls = 0,
  explicitDownload = false,
  checkCalls = 0,
  dismissCalls = 0,
  applyCalls = 0,
  healthReads = 0,
  health = { version: prepared.current_version };
let controls = 0,
  controlFailure = null,
  historyUnavailable = false,
  restores = 0,
  exchanges = 0;
const ok = (res, data) => res.end(JSON.stringify({ ok: true, data })),
  err = (res, status = 400) => {
    res.statusCode = status;
    res.end(
      JSON.stringify({
        ok: false,
        error: { code: "fixture_error", message: "操作未被接受。" },
      }),
    );
  };
const handleRequest = async (req, res) => {
  try {
    const { pathname } = new URL(req.url, "http://localhost");
    if (pathname === "/api/v1/health") {
      assert.equal(req.method, "GET");
      assert.equal(req.headers.cookie, undefined);
      assert.equal(req.headers["x-seenzus-gateway-session-proof"], undefined);
      healthReads++;
      res.setHeader("Content-Type", "application/json");
      return res.end(JSON.stringify(health));
    }
    if (pathname === "/fixture-callback") {
      res.setHeader("Content-Type", "text/html; charset=utf-8");
      res.setHeader("Cache-Control", "no-store");
      res.setHeader("Referrer-Policy", "no-referrer");
      res.setHeader(
        "Content-Security-Policy",
        "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'",
      );
      return res.end(
        await readFile(
          path.join(project, "internal", "adapter", "xiaomi", "success.html"),
        ),
      );
    }
    if (!pathname.startsWith("/api/web/")) {
      const asset = /^\/assets\/[\w.-]+\.(js|css)$/.exec(pathname),
        html = pathname === "/" || /^\/auth\/[\w-]+$/.test(pathname);
      if (!asset && !html) {
        res.writeHead(404);
        return res.end();
      }
      const file = html ? "index.html" : pathname.slice(1);
      res.setHeader(
        "Content-Security-Policy",
        "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src 'self' blob:; base-uri 'none'; frame-ancestors 'none'; form-action 'none'",
      );
      res.setHeader(
        "Content-Type",
        html
          ? "text/html; charset=utf-8"
          : asset[1] === "js"
            ? "text/javascript"
            : "text/css",
      );
      return res.end(await readFile(path.join(dist, file)));
    }
    if (pathname.startsWith("/api/web/icon/")) {
      const session = cookies.get((req.headers.cookie || "").split("=")[1]);
      assert.equal(req.method, "GET");
      assert.equal(req.headers["x-seenzus-gateway-web"], "1");
      if (!session || req.headers["x-seenzus-gateway-session-proof"] !== session.proof)
        return err(res, 401);
      if (pathname === "/api/web/icon/xiaomi_home") brandAuth++;
      else if (pathname === "/api/web/icon/mqtt") successfulIcon++;
      else return err(res, 404);
      res.setHeader("Content-Type", "image/png");
      return res.end(
        Buffer.from(
          "iVBORw0KGgoAAAANSUhEUgAAACgAAAAoCAYAAACM/rhtAAABDklEQVR4nO2Y7RHCIAyGQ87pdAxZog6gS4Qx2vX0/OEdRYG0BEhrnzt/aHvh6ctHBYCDMgz3xuv5/gRB3HRjtW1aiy0VxZ5ynDZMLzFumskENYBa0ou1jVrkYg4nEILGYfbdXh4idVEiPQrkYr9x8V2KJwklREoktzuLtYGgHATlIOxZkLxZ+l73Pp/YPWvYb4IUpOcjmWK1BK2QJEqnJ03VMWgFUsTW6dE4LBLFWoVzD8GtxRL8VUxi7BFDEtcWkfgr9d8L9RJsZDhwhgnWLO6Te9vEmG2UU/uSlouz8zbw7F1dbSlWF3NPnGriAoevMdhT0m3xbMakLrY6CnGJXksm2KK7XaYN9UfAB1DIC7uCdgkj330CAAAAAElFTkSuQmCC",
          "base64",
        ),
      );
    }
    assert.equal(req.method, "POST");
    assert.equal(req.headers["x-seenzus-gateway-web"], "1");
    assert.equal(req.headers.origin, "http://" + req.headers.host);
    res.setHeader("Content-Type", "application/json");
    let raw = "";
    for await (const b of req) raw += b;
    const body = JSON.parse(raw);
    const route = pathname.split("/").at(-1),
      cookie = (req.headers.cookie || "").split("=")[1],
      session = cookies.get(cookie),
      scope = session?.scope;
    // Exercise compatibility with the token-only legacy dashboard.
    if (route === "owner-state") return err(res, 404);
    if (["login", "local-bootstrap", "ticket-login"].includes(route)) {
      if (route === "local-bootstrap") {
        if (!autoLogin) return err(res, 403);
        bootstrapCount++;
      }
      if (route === "ticket-login") {
        ticketCount++;
        if (!validTicket || body.ticket !== validTicket) return err(res, 401);
        validTicket = null;
      }
      const selected =
        route !== "login" || body.token === admin
          ? "admin"
          : body.token === ro
            ? "read_only"
            : null;
      if (!selected) return err(res, 401);
      const sid = randomBytes(22).toString("hex");
      const proof = randomBytes(32).toString("hex");
      cookies.set(sid, { scope: selected, proof });
      res.setHeader(
        "Set-Cookie",
        "fixture_session=" +
          sid +
          "; HttpOnly; SameSite=Strict; Path=/api/web/",
      );
      return ok(res, {
        scope: selected,
        proof,
        proof_expires_at: new Date(Date.now() + 30 * 60000).toISOString(),
      });
    }
    if (!scope || req.headers["x-seenzus-gateway-session-proof"] !== session.proof)
      return err(res, 401);
    if (route === "me") return ok(res, { scope });
    if (route === "logout") {
      cookies.delete(cookie);
      res.setHeader(
        "Set-Cookie",
        "fixture_session=; Max-Age=0; Path=/api/web/",
      );
      return ok(res, true);
    }
    if (route === "command") {
      const { group, action, args } = body;
      const updateSnapshot = update;
      if (group === "gateway" && holdGateway) await holdGateway();
      if (group === "gateway")
        return ok(res, {
          update: updateSnapshot,
          engine: { managed: true },
          pool: { ready: true },
          connector: {
            bound: paired,
            can_dismiss: !paired,
            setup_choice: independent ? "independent" : "undecided",
            pending_cleanup: cleanupPending,
            unbind_supported: !!cloudMode,
            force_allowed: cloudMode === "unbind_offline" && cleanupPending,
            connected: paired && !cleanupPending,
            machine_name: machineName,
            environment: paired ? "自定义" : undefined,
            world_name: paired ? "演示世界" : undefined,
            source_name: paired ? "书房主机" : undefined,
            bridge_id: paired ? bridgeID : undefined,
            binding_id: paired ? (replaceBeforeUnbind ? "c".repeat(64) : bindingID) : undefined,
            catalog_ready: paired && !cleanupPending,
            catalog_removal_enabled: false,
            catalog_removal_reason: paired ? removalReason : undefined,
            device_count: 12,
            heartbeat_seconds: 8,
          },
          memory_bytes: 21495808,
          integrations: accounts,
          services,
          audit: [{ time: now, group: "device", action: "call", ok: true }],
        });
      if (group === "connector" && action === "dismiss") {
        assert.deepEqual(args, {});
        independent = true;
        return ok(res, { setup_choice: "independent" });
      }
      if (group === "connector" && action === "unbind") {
        assert.equal(scope, "admin");
        unbindCalls++;
        assert.deepEqual(args, { kind: "seenzus", yes: true, bridge_id: bridgeID, binding_id: bindingID, ...(args.force ? { force: true } : {}) });
        if (replaceBeforeUnbind) bindingID = "d".repeat(64);
        if (args.binding_id !== bindingID) {
          res.statusCode = 409;
          return res.end(JSON.stringify({ ok: false, error: { code: "binding_changed", message: "PRIVATE_FIXTURE_DETAIL" } }));
        }
        if (args.force) {
          assert.ok(cleanupPending);
          paired = cleanupPending = false;
          return ok(res, { bound: false, local_only: true });
        }
        if (cloudMode === "success") {
          paired = cleanupPending = false;
          return ok(res, { bound: false, cloud_synced: true });
        }
        if (cloudMode) {
          cleanupPending = cloudMode !== "insufficient_permission";
          res.statusCode = 503;
          return res.end(JSON.stringify({ ok: false, error: { code: cloudMode, message: "PRIVATE_FIXTURE_DETAIL" } }));
        }
        const code = ["unknown_fixture", "already_bound", "cleanup_pending"][unbindCalls - 1];
        cleanupPending = code === "cleanup_pending";
        res.statusCode = 503;
        return res.end(JSON.stringify({ ok: false, error: { code, message: "PRIVATE_FIXTURE_DETAIL" } }));
      }
      if (group === "update") {
        assert.equal(scope, "admin");
        if (action === "status") {
          assert.deepEqual(args, {});
          statusCalls++;
          return ok(res, readProgress ? await readProgress() : update);
        }
        if (action === "apply" && args.engine) {
          assert.deepEqual(args, { yes: true, version: update.latest_version, engine: true, engine_version: update.latest_engine_version });
          applyCalls++;
          if (applyCalls === 1) {
            update = { ...update, engine_apply_allowed: false, engine_result: "update_engine_rolled_back", engine_result_version: update.latest_engine_version };
            res.statusCode = 503;
            return res.end(JSON.stringify({ ok: false, error: { code: "update_engine_rolled_back" } }));
          }
          update = { ...update, engine_result: "success", current_engine_version: update.latest_engine_version, engine_apply_allowed: false };
          return ok(res, update);
        }
        if (action === "dismiss") {
          assert.deepEqual(args, { version: update.latest_version });
          dismissCalls++;
          update = { ...update, dismissed_version: args.version };
        } else if (action === "apply") {
          assert.equal(update.mode, "native");
          assert.equal(update.state, "ready");
          assert.deepEqual(args, { yes: true, version: update.latest_version });
          applyCalls++;
          update = { ...update, state: "applying" };
        } else if (action === "check") {
          assert.deepEqual(args, explicitDownload ? { download: true } : {});
          checkCalls++;
          // A delayed reply can carry an older snapshot than the live gateway.
          const delayed = await holdCheck;
          if (delayed) return ok(res, delayed);
          if (!checkResult) return err(res, 503);
          update = { ...checkResult };
        } else return err(res);
        return ok(res, update);
      }
      if (group === "connector" && action === "bind") {
        assert.equal(scope, "admin");
        const mode = args.mode;
        if (args.operation === "rename") {
          machineName = args.machine_name;
          return ok(res, { mode, machine_name: machineName });
        }
        if (args.operation === "cancel") {
          if (
            !current ||
            args.mode !== current.mode ||
            args.invitation_id !== current.invitation_id
          ) {
            rejectedCancel++;
            res.statusCode = 409;
            return res.end(
              JSON.stringify({
                ok: false,
                error: { code: "pairing_changed", message: "邀请已更新" },
              }),
            );
          }
          current = null;
          cancelled++;
          return ok(res, { mode, status: "idle" });
        }
        if (args.operation === "inspect") {
          inspections++;
          if (confirmPending && current?.pending_commit) {
            confirmPending = false;
            current = null;
            paired = true;
          }
        }
        const publicStatus = () => {
          if (!current)
            return { mode, status: paired ? "bound" : "idle", bound: paired };
          const { qr_text, connection_code, authorization_url, ...meta } =
            current;
          return meta;
        };
        if (
          args.operation === "poll" ||
          args.operation === "inspect" ||
          (args.operation === "open" && current)
        )
          return ok(res, publicStatus());
        assert.notEqual(args.operation, "paste");
        if (["approve", "reject"].includes(args.operation)) {
          assert.equal(mode, "lan");
          assert.equal(args.approval_id, current.approval_id);
          assert.equal(current.status, "approval_required");
          paired = args.operation === "approve";
          if (paired) approvals++;
          else rejections++;
          current = null;
          return ok(res, {
            mode,
            status: paired ? "bound" : "idle",
            bound: paired,
          });
        }
        if (args.operation === "discover") {
          assert.equal(mode, "lan");
          assert.equal(args.environment, "cn");
          assert.equal(args.expected_invitation_id, current?.invitation_id ?? "");
          if (!current && !args.lan_ip)
            return ok(res, { mode, status: "select_interface", lan_addresses: ["10.10.1.5", "192.168.33.8"] });
          if (!current) assert.equal(args.lan_ip, "192.168.33.8");
          const id = current ? "second" : "first";
          current = {
            mode, invitation_id: id, status: "waiting", environment: "cn",
            rid: "fixture-" + id, advertising: id === "first",
            expires_at: new Date(Date.now() + 300000).toISOString(),
            connection_code: id, qr_text: "seenzus://pair?mode=lan&code=" + id,
          };
          return ok(res, current);
        }
        assert.equal(args.operation, "start");
        assert.equal(args.kind, "seenzus");
        assert.equal(args.expected_invitation_id, current?.invitation_id ?? "");
        // Interleave a CLI write after the last inspect, before the locked comparison.
        if (insertBeforeStart) {
          current = insertBeforeStart === "removed" ? null : insertBeforeStart;
          insertBeforeStart = null;
        }
        if (args.expected_invitation_id !== (current?.invitation_id ?? "")) {
          startConflicts++;
          res.statusCode = 409;
          return res.end(JSON.stringify({
            ok: false, error: { code: "pairing_changed", message: "邀请已更新" },
          }));
        }
        assert.equal(mode, "relay");
        assert.ok(["cn", "global"].includes(args.environment));
        assert.equal(args.api_base, undefined);
        assert.equal(args.callback_scope, undefined);
        generation++;
        const url = "https://pair.example.invalid/配对/網關?label=灯💡&sample=" + generation +
          (generation === 1 ? "a".repeat(2400) : "");
        current = {
          invitation_id: "invitation-" + generation,
          mode,
          status: "waiting",
          environment: args.environment,
          machine_name: machineName,
          expires_at: new Date(Date.now() + 600000).toISOString(),
          qr_text: url,
          connection_code: url,
          authorization_url: url,
        };
        return ok(res, current);
      }
      if (group === "device" && action === "list") return ok(res, devices);
      if (group === "device" && action === "get")
        return ok(
          res,
          devices.find((d) => d.id === args.id),
        );
      if (group === "device" && action === "history" && historyUnavailable) {
        res.statusCode = 503;
        return res.end(JSON.stringify({ ok: false, error: { code: "unavailable" } }));
      }
      if (group === "device" && action === "history")
        return ok(
          res,
          devices
            .filter((d) => d.id === args.id)
            .map((d) => [
              ...d.entities.map((e) => ({ ...e, entity_id: e.id })),
              ...["constructor", "toString"].map((state) => ({ entity_id: d.entities[0].id, state, last_updated: now })),
            ]),
        );
      if (group === "device" && action === "call") {
        assert.equal(scope, "admin");
        if (!args.dry_run) {
          controls++;
          if (controlFailure === "lost") return ok(res, {});
          if (controlFailure === "truncated") {
            res.write('{"ok":');
            setTimeout(() => res.destroy(), 50);
            return;
          }
          if (controlFailure === "malformed") return res.end("{");
          if (controlFailure) {
            res.statusCode = controlFailure.code === "manual_action_required" ? 409 : 503;
            return res.end(JSON.stringify({ ok: false, error: controlFailure }));
          }
        }
        return ok(res, {});
      }
      if (group === "service" && action === "logs")
        return ok(res, [{ time: now, event: "listening" }]);
      if (group === "service" && ["enable", "disable"].includes(action)) {
        assert.equal(scope, "admin");
        const svc = services.find((s) => s.name === args.id);
        svc.enabled = svc.running = action === "enable";
        return ok(res, {});
      }
      if (group === "backup" && action === "list") return ok(res, backups);
      if (group === "backup" && action === "restore") {
        assert.equal(scope, "admin");
        assert.equal(args.yes, true);
        restores++;
        return ok(res, {});
      }
      if (group === "integration" && action === "remove") {
        assert.equal(scope, "admin");
        assert.equal(args.yes, true);
        assert.equal(args.id, "acc1");
        return ok(res, removalResult);
      }
      if (group === "integration" && action === "search")
        return ok(
          res,
          [
            { domain: "mqtt", name: "MQTT", source: "builtin" },
            {
              domain: "xiaomi_home",
              name: "Xiaomi Home",
              source: "community",
              repository: "https://github.com/example/community",
              version: "HEAD",
            },
          ].filter((v) =>
            (v.domain + v.name)
              .toLowerCase()
              .includes(args.query.toLowerCase()),
          ),
        );
    }
    if (route === "tokens") {
      assert.equal(scope, "admin");
      if (body.action === "list") return ok(res, tokens);
      if (body.action === "issue") {
        tokens.push({ id: "fixture-id", name: body.name, scope: body.scope });
        return ok(res, { token: randomBytes(20).toString("hex") });
      }
      if (body.action === "revoke") {
        tokens.splice(0);
        return ok(res, true);
      }
    }
    if (route === "session") {
      assert.equal(scope, "admin");
      if (body.action === "start") {
        if (body.kind === "reauth") {
          reauthLanguages.push(body.language);
          assert.deepEqual(body, {
            action: "start",
            language: reauthLanguages.length === 1 ? "en" : "zh-Hans",
            kind: "reauth",
            domain: "mqtt",
            entry_id: "acc1",
          });
        } else
          assert.deepEqual(body, {
            action: "start",
            language: "zh-Hans",
            kind: "integration",
            domain: "xiaomi_home",
          });
        sessions.set("next", {
          state: "pending",
          stage: "start",
          kind: body.kind,
          domain: body.domain,
          revision: 1,
        });
        return ok(res, { auth_url: "/auth/next" });
      }
      const view = sessions.get(body.session_id);
      if (!view) return err(res, 404);
      if (body.action === "pairing_callback") {
        if (
          body.session_id !== "pair" ||
          view.stage !== "pairing" ||
          body.state !== pairingState ||
          body.code !== "fixture-code"
        )
          return err(res, 403);
        exchanges++;
        view.state = view.stage = "completed";
        view.revision++;
        delete view.authorization_url;
        return ok(res, view);
      }
      if (body.session_id === "pair") {
        if (sessionOwners.has("pair") && sessionOwners.get("pair") !== cookie)
          return err(res, 403);
        sessionOwners.set("pair", cookie);
      }
      if (body.action === "view") {
        if (body.session_id === "next" && view.stage === "completed")
          completedReads++;
        return ok(res, view);
      }
      if (body.action === "submit") {
        if (body.input.revision !== view.revision) {
          res.statusCode = 403;
          return res.end(
            JSON.stringify({
              ok: false,
              error: { code: "stale_revision", message: "重新读取当前步骤。" },
            }),
          );
        }
        view.revision++;
        if (["pick-cn", "pick-global"].includes(body.session_id)) {
          const host = body.session_id === "pick-cn" ? "app.seenzus.cn" : "seenzus.ai";
          assert.equal(body.input.action, "pair");
          assert.deepEqual(body.input.data, { api_base: "https://" + host + "/api/seenzus" });
          view.stage = "pairing";
          view.authorization_url = "https://example.org/authorize";
          return ok(res, view);
        }
        if (["xiaomi-r2", "xiaomi-manual", "xiaomi-input"].includes(body.session_id)) {
          if (body.input.action === "login") {
            assert.deepEqual(body.input.data, { cloud_server: "de" });
            await new Promise((resolve) => setTimeout(resolve, 500));
            view.stage = "xiaomi";
            view.callback_mode = body.session_id === "xiaomi-r2" ? "auto" : "probing";
            view.authorization_url =
              "https://account.xiaomi.com/oauth2/authorize";
            delete view.license;
          } else if (body.input.action === "paste") {
            assert.ok(
              body.input.data.url.startsWith(
                "http://homeassistant.local:8123/",
              ),
            );
            assert.equal(body.input.data.url, callbackFixture);
            await new Promise((resolve) => setTimeout(resolve, 200));
            view.state = "waiting_user";
            view.callback_received = true;
          } else {
            assert.equal(body.input.action, "refresh");
            if (view.callback_mode === "probing") {
              view.callback_mode = "manual";
              view.callback_reason = "lan_conflict";
            }
            if (view.callback_received) {
              view.stage = "agent_handoff";
              delete view.authorization_url;
            }
          }
        } else if (
          body.input.action === "start" &&
          view.kind === "integration"
        ) {
          view.stage = "license";
          view.license = {
            repository: "example/community",
            commit: "0123456789abcdef".repeat(2) + "01234567",
            license: "Fixture upstream",
            license_text: "Local test license text.",
            license_url: "https://example.org/license",
            noncommercial_notice:
              "Review the terms in the original upstream license before installation.",
          };
        } else if (
          body.input.action === "confirm" ||
          (body.input.action === "start" && view.kind === "reauth")
        ) {
          view.stage = "form";
          view.fields = [
            { name: "host", label: "主机", type: "text", required: true },
            {
              name: "homes",
              label: "选择家庭",
              type: "select",
              required: true,
              multiple: true,
              options: [
                { value: "red", label: "城中公寓" },
                { value: "green", label: "郊外小屋" },
                { value: "blue", label: "工作室" },
              ],
            },
            { name: "interval", type: "number", default: 10 },
            { name: "auto", type: "boolean", default: true },
          ];
        } else if (body.input.action === "refresh") {
        } else {
          if (body.input.action === "submit") {
            assert.deepEqual(body.input.data, {
              host: "studio.local",
              homes: ["red", "blue"],
              interval: 10,
              auto: true,
            });
          }
          view.state = view.stage = "completed";
          view.summary =
            view.kind === "connector"
              ? {}
              : { entry_id: "acc-created", device_count: 0 };
        }
        return ok(res, view);
      }
    }
    return err(res);
  } catch {
    if (!res.headersSent) res.writeHead(500);
    res.end();
  }
};
const server = createServer(handleRequest);
// A second local-only listener simulates a host outside the bootstrap allowlist.
const remote = createServer(handleRequest);
await new Promise((resolve) => remote.listen(0, "127.0.0.2", resolve));
const remoteOrigin = "http://127.0.0.2:" + remote.address().port;
await new Promise((resolve) => server.listen(0, "127.0.0.1", resolve));
const origin = "http://127.0.0.1:" + server.address().port;
const checks = [];
try {
  await browser(
    path.join(evidenceBase, "browser-fixture"),
    async (page, ctx, out) => {
      const faults = [], violations = [];
      const monitor = async (context) => {
        const watch = (p) => p.on("pageerror", (e) => faults.push(e.name));
        context.pages().forEach(watch);
        context.on("page", watch);
        await context.exposeBinding("recordPolicyViolation", (_, directive) => violations.push(directive));
        await context.addInitScript(() => {
          window.addEventListener("securitypolicyviolation", (e) => {
            void window.recordPolicyViolation(e.effectiveDirective);
          });
        });
        context.on("console", (msg) => {
          if (/Content.Security.Policy|violates.*directive/i.test(msg.text())) violations.push(msg.type());
        });
      };
      await monitor(ctx);
      const foreign = [];
      await ctx.route("**/*", async (r) => {
        if (![origin, remoteOrigin].includes(new URL(r.request().url()).origin)) {
          foreign.push(r.request().resourceType());
          return r.abort();
        }
        if (controlFailure === "lost" && r.request().url() === origin + "/api/web/command") {
          const { group, action } = r.request().postDataJSON();
          if (group === "device" && action === "call") {
            // Process the write once, then discard the reply before fetch resolves.
            await r.fetch({ maxRetries: 0 });
            return r.abort("failed");
          }
        }
        return r.continue();
      });
      async function click(name) {
        await page.getByRole("button", { name, exact: true }).click();
      }
      async function login(secret) {
        await page.locator(".token-login summary").click();
        await page.getByLabel("网关访问令牌", { exact: true }).fill(secret);
        await click("登录网关");
      }
      const shot = (name) =>
        page.screenshot({ path: path.join(out, name + ".png") });
      await page.goto(origin);
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      async function language(expected, target = page) {
        const en = expected === "en";
        await target.locator(en ? 'html[lang="en"]' : 'html[lang="zh-CN"]').waitFor();
        assert.equal(await target.title(), en ? "seenzus-gateway · Local Gateway" : "seenzus-gateway · 本地网关");
        const button = target.getByRole("button", { name: en ? "Switch to Chinese" : "切换到英文", exact: true });
        await button.waitFor();
        assert.equal(await button.getAttribute("title"), await button.getAttribute("aria-label"));
      }
      const toEnglish = async () => { await click("切换到英文"); await language("en"); };
      const toChinese = async () => { await click("Switch to Chinese"); await language("zh"); };
      await language("zh");
      if (process.env.SEENZUS_GATEWAY_ENGINE_TEST) {
        update = { ...prepared, current_engine_version: "2026.12.1", latest_engine_version: "2026.12.2", engine_apply_allowed: true };
        await login(admin);
        const card = page.locator(".update-card");
        await card.getByText(/2026\.12\.1/).waitFor();
        await card.getByText(/2026\.12\.2/).waitFor();
        page.on("dialog", dialog => dialog.accept());
        await click("仅升级引擎");
        await card.getByText(/已自动回滚/).waitFor();
        await page.reload();
        await card.getByText(/已自动回滚/).waitFor();
        await toEnglish();
        await card.getByText(/restored automatically/).waitFor();
        assert.equal(await card.getByText("Upgrade engine only").count(), 0);
        update = { ...update, engine_result: "update_engine_rollback_failed" };
        await page.reload();
        await card.locator('[role="alert"]').waitFor();
        update = { ...update, engine_result: "update_engine", engine_apply_allowed: true };
        await page.reload();
        await card.getByText(/then retry/).waitFor();
        await click("Upgrade engine only");
        await card.getByText(/Device sync resumed/).waitFor();
        await card.getByText(/up to date/).waitFor();
        assert.equal(applyCalls, 2);
        assert.equal(await card.getByText("Upgrade engine only").count(), 0);
        update = { ...prepared, engine_locked: true, signing_key_configured: false };
        await page.reload();
        await card.getByText(/No trusted signing key/).waitFor();
        await card.getByText(/Engine pinned/).waitFor();
        assert.equal(await card.getByText("Upgrade engine only").count(), 0);
        assert.deepEqual([...faults,...violations,...foreign], []);
        console.log("PASS engine versions, confirmation, rollback, success, lock, trust and zh/en");
        return;
      }
      await shot("login");
      await page.locator(".token-login summary").click();
      await page.getByLabel("网关访问令牌", { exact: true }).fill("fixture-input");
      await toEnglish();
      await page.getByRole("heading", { name: "Sign in to gateway" }).waitFor();
      assert.equal(await page.getByPlaceholder("Enter access token").inputValue(), "fixture-input");
      assert.doesNotMatch(await page.locator(".gate-main").innerText(), /登录网关|访问令牌/);
      await page.getByPlaceholder("Enter access token").clear();
      await shot("login-en");
      await page.reload();
      await language("en");
      await page.getByRole("heading", { name: "Sign in to gateway" }).waitFor();
      const sync = await ctx.newPage();
      try {
        await sync.goto(origin);
        await language("en", sync);
        await toChinese();
        await language("zh", sync);
        await sync.getByRole("heading", { name: "登录网关" }).waitFor();
        assert.equal(await sync.evaluate(() => localStorage.getItem("seenzus-gateway.lang")), "zh");
      } finally { await sync.close(); }
      await page.reload();
      await language("zh");
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      checks.push("login input survives switching, localized title and lang, reload persistence and cross-tab sync");
      // Isolate navigator and blocked-storage simulations from the main origin.
      for (const blocked of [false, true]) {
        const probe = await ctx.newPage();
        try {
          await probe.addInitScript((blocked) => {
            Object.defineProperty(navigator, "language", { value: blocked ? "ZH-Hant" : "fr-FR" });
            if (blocked) Object.defineProperty(window, "localStorage", { get() { throw new Error("blocked"); } });
            else localStorage.setItem("seenzus-gateway.lang", "invalid");
          }, blocked);
          await probe.goto(remoteOrigin);
          await language(blocked ? "zh" : "en", probe);
          await probe.locator(".lang-toggle").click();
          await language(blocked ? "en" : "zh", probe);
        } finally { await probe.close(); }
      }
      checks.push("invalid preference falls back to non-Chinese browser language, blocked storage supports in-memory switching");
      assert.equal(await page.locator(".sidebar").count(), 0);
      validTicket = randomBytes(32).toString("hex");
      await page.goto(origin + "/#ticket=" + validTicket);
      await page.getByRole("heading", { name: "设备总览" }).waitFor();
      assert.equal(new URL(page.url()).hash, "");
      assert.equal(ticketCount, 1);
      await page.goto(origin + "/#ticket=" + "0".repeat(64));
      await page.getByText("登录链接已失效", { exact: false }).waitFor();
      assert.equal(new URL(page.url()).hash, "");
      assert.equal(ticketCount, 2);
      const logout = page.getByRole("button", { name: "退出登录", exact: true });
      await login(ro);
      await logout.click();
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      autoLogin = true;
      await page.goto(remoteOrigin);
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      assert.equal(bootstrapCount, 0);
      await login(admin);
      await logout.click();
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      await page.goto(origin);
      await page.getByRole("heading", { name: "设备总览" }).waitFor();
      await page.reload();
      await page.locator(".device-row").first().waitFor();
      assert.equal(await page.locator(".device-row").count(), 5);
      assert.equal(await widthOK(page), 1376);
      await page.locator(".brand-icon img").first().waitFor();
      assert.equal(
        await page.locator(".brand-icon").filter({ hasText: "Z" }).count(),
        1,
      );
      assert.ok(successfulIcon > 0);
      assert.equal(bootstrapCount, 1);
      await toEnglish();
      await page.getByRole("heading", { name: "Device overview" }).waitFor();
      await page.locator(".sidebar").getByText("Integrations & accounts").waitFor();
      await page.getByRole("button", { name: "seenzus & agents" }).waitFor();
      assert.doesNotMatch(await page.locator(".shell").innerText(), /集成与账号|设备总览|未绑定|通过 Agent 添加|本地伴随服务/);
      await page.reload();
      await language("en");
      await page.locator(".device-row").first().waitFor();
      await shot("dashboard-en");
      for (const w of [320, 390, 768, 1024, 1376]) {
        await page.setViewportSize({ width: w, height: 900 });
        assert.equal(await widthOK(page), w);
        const last = await page.locator(".top-actions").boundingBox();
        assert.ok(last.x + last.width <= w);
        if (w === 390) await shot("dashboard-en-mobile");
      }
      await toChinese();
      await page.getByRole("heading", { name: "设备总览" }).waitFor();
      checks.push("English dashboard, sidebar, mobile header and device list persist, then restore Chinese");
      assert.equal(await page.locator('[aria-label="退出登录"]').count(), 0);
      checks.push("loopback admin has no logout; local read-only and non-bootstrap admin can sign out");
      for (const w of [320, 390, 768, 1024, 1440, 1376]) {
        await page.setViewportSize({ width: w, height: 900 });
        assert.equal(await widthOK(page), w);
      }
      await shot("dashboard-desktop");
      checks.push(
        "ticket precedence, redemption, invalid-ticket notice and fragment erasure; loopback bootstrap; real icon and offline fallback; 6 viewport widths",
      );
      // A held gateway response must not hold back the independent inventory.
      let releaseStatus, gatewayHeld = false;
      const barrier = new Promise((resolve) => { releaseStatus = resolve; });
      holdGateway = () => {
        gatewayHeld = true;
        return barrier;
      };
      accounts.push(
        { entry_id: "local-mqtt", domain: "mqtt", title: "本地代理", state: "setup_error", managed_by_service: "mosquitto" },
        { entry_id: "local-matter", domain: "matter", title: "本地 Matter", state: "loaded" },
        { entry_id: "xiaomi", domain: "xiaomi_home", title: "米家", state: "loaded" },
      );
      services[2].entry_id = "local-matter";
      try {
        await page.reload();
        await page.locator(".device-row").first().waitFor();
        assert.ok(gatewayHeld);
        assert.equal(await page.locator(".device-row").count(), 5);
        assert.equal(await page.locator(".account-block").count(), 0);
        assert.ok(await page.getByRole("button", { name: "刷新数据" }).isDisabled());
      } finally {
        releaseStatus();
        holdGateway = undefined;
      }
      const detail = page.locator(".page-head");
      const managed = (root) => root.getByRole("button", { name: "管理本地服务", exact: true });
      const actions = async (root, expected) => {
        for (const label of [/重新授权/, /移除/])
          assert.equal(await root.getByRole("button", { name: label }).count(), expected);
      };
      const local = page.locator(".account-block").filter({ hasText: "本地代理" });
      await local.locator(".nav-btn").click();
      await actions(detail, 0);
      await actions(local, 0);
      await actions(page.locator(".alert-banner"), 0);
      for (const root of [detail, local, page.locator(".alert-banner")]) {
        await local.locator(".nav-btn").click();
        await managed(root).click();
        await page.getByRole("heading", { name: "Mosquitto", exact: true }).waitFor();
      }
      await page.getByRole("button", { name: /本地 Matter/ }).click();
      await actions(detail, 0);
      await managed(detail).click();
      await page.getByRole("heading", { name: "Matter Server", exact: true }).waitFor();
      for (const name of [/米家.*xiaomi_home/, /工作室.*mqtt/]) {
        await page.getByRole("button", { name }).click();
        await actions(detail, 1);
        assert.equal(await managed(detail).count(), 0);
      }
      accounts.splice(2);
      delete services[2].entry_id;
      await page.reload();
      await page.locator(".device-row").first().waitFor();
      checks.push("progressive inventory before gateway response, managed MQTT detail/sidebar/banner, Matter entry fallback, unmanaged Xiaomi and MQTT actions");
      for (const [result, expected] of [
        [{ removal_sync: "queued" }, "已排队同步至云端"],
        [{ removal_sync: "local_only", removal_reason: "cloud_disabled" }, "仅本地移除。云端未开启同步删除"],
        [{ removal_sync: "unknown", removal_reason: "confirmation_failed" }, "本地已移除，云端排队状态未知"],
        [{ removal_sync: "local_only", removal_reason: "catalog_http_413" }, "仅本地移除。云端拒绝了设备目录请求（413）"],
      ]) {
        removalResult = result;
        if (result.removal_reason === "catalog_http_413") {
          paired = true;
          removalReason = result.removal_reason;
          await page.reload();
        }
        await page.getByRole("button", { name: /工作室.*mqtt/ }).click();
        await detail.getByRole("button", { name: /移除/ }).click();
        if (result.removal_reason === "catalog_http_413")
          await page.getByRole("dialog").getByText(/云端拒绝了设备目录请求（413）/).waitFor();
        await page.getByRole("button", { name: "确认移除", exact: true }).click();
        await page.getByText(expected, { exact: false }).waitFor();
        await page.getByRole("button", { name: "知道了", exact: true }).click();
      }
      paired = false;
      removalReason = "pairing_missing_catalog_removal_proof";
      await page.reload();
      checks.push("integration removal distinguishes queued, unknown and local only with 413 before and after removal");
      await page.getByRole("button", { name: /工作室.*mqtt/ }).click();
      assert.equal(await page.locator(".device-row").count(), 3);
      await page.getByRole("searchbox", { name: "搜索设备" }).fill("台灯");
      assert.equal(await page.locator(".device-row").count(), 1);
      await page.locator(".device-row").click();
      await page.getByRole("heading", { name: /最近 24 小时/ }).waitFor();
      for (const state of ["constructor", "toString"])
        await page.locator(".events").getByText(state, { exact: true }).waitFor();
      checks.push("literal prototype names preserved in device history");
      await click("验证指令");
      await page.getByRole("status").waitFor();
      assert.equal(controls, 0);
      await click("测试开启");
      await click("取消");
      assert.equal(controls, 0);
      await click("测试开启");
      await click("确认执行");
      await page.getByText("指令已发送", { exact: false }).waitFor();
      assert.equal(controls, 1);
      await page.keyboard.press("Escape");
      checks.push(
        "account device filter, live entity, history, dry-run, cancel and confirm",
      );
      // A legacy gateway may return a generic retry instruction for a write.
      // The current server's safe suggestion should be localized instead.
      const retryAdvice = "Check the target and retry when the gateway is ready.";
      const safeAdvice = "The action may already have taken effect. Read the current device state and timestamp first. Never automatically retry or resend the command.";
      const drawer = page.locator("dialog.sheet");
      for (const en of [false, true]) {
        if (en) await toEnglish();
        await page.locator(".device-row").click();
        const testButton = en ? "Test on command" : "测试开启";
        const runButton = en ? "Run command" : "确认执行";
        const warning = drawer.getByRole("alert");
        for (const failure of [
          "lost", "truncated", "malformed",
          ...["engine_unavailable", "timeout", "unavailable", "readback_timeout", "control_outcome_unknown"]
            .map(code => ({ code, suggestion: retryAdvice })),
          { code: "engine_unavailable", suggestion: safeAdvice },
          { code: "manual_action_required", suggestion: retryAdvice },
        ]) {
          controlFailure = failure;
          const before = controls;
          await click(testButton);
          await click(runButton);
          await drawer.locator(".confirmation").waitFor({ state: "detached" });
          await warning.waitFor();
          const text = await warning.innerText();
          assert.doesNotMatch(text, /重试|再试|retry|try again/i);
          if (failure.code === "manual_action_required") {
            assert.match(text, en ? /blocked.*high-risk.*yourself.*device.*manufacturer's app/ : /拒绝.*高风险.*本人.*设备.*原厂 App.*手动/);
          } else {
            assert.match(text, en ? /current device state.*last update time.*Do not resend/ : /设备当前状态.*更新时间.*勿盲目重复发送/);
            assert.equal(text.includes(en ? "may already have taken effect" : "可能已生效"), failure.suggestion === safeAdvice);
          }
          assert.equal(controls, before + 1);
        }
        controlFailure = null;
        await page.keyboard.press("Escape");
        historyUnavailable = true;
        await page.locator(".device-row").click();
        await warning.waitFor();
        assert.match(await warning.innerText(), en ? /Try again later/ : /稍后重试/);
        historyUnavailable = false;
        await page.keyboard.press("Escape");
      }
      await toChinese();
      checks.push("zh/en lost control replies, unavailable engine, timeouts, safe suggestion, manual refusal, unchanged read-only guidance");
      await click("Mosquitto 详情");
      await page.getByText("开始监听").waitFor();
      await page.getByRole("switch", { name: "启用服务", exact: true }).click();
      await click("确认停用");
      await page.waitForFunction(
        () =>
          document
            .querySelector('button[aria-label="启用服务"]')
            ?.getAttribute("aria-checked") === "false",
      );
      checks.push("service logs and confirmed disable");
      await click("seenzus 与 Agent 接入");
      const mcpPanel = page.locator("#mcp-access");
      const localCommand = "seenzus-gateway mcp config --client codex --target local";
      for (const en of [false, true]) {
        if (en) await toEnglish();
        await mcpPanel.getByText(localCommand, { exact: true }).waitFor();
        await mcpPanel.getByRole("button", { name: en ? "Copy setup command" : "复制配置命令" }).waitFor();
        const standalone = page.getByRole("button", { name: en ? "Use Gateway standalone" : "独立使用 Gateway", exact: true });
        const connect = page.getByRole("button", { name: en ? "Connect seenzus" : "连接 seenzus", exact: true });
        await standalone.waitFor();
        for (const width of [320, 390, 768, 1376]) {
          await page.setViewportSize({ width, height: 900 });
          await widthOK(page);
          const row = await page.locator(".connector-row").boundingBox();
          const a = await standalone.boundingBox(), b = await connect.boundingBox();
          for (const button of [a, b]) {
            assert.ok(button.x >= row.x && button.x + button.width <= row.x + row.width);
          }
          assert.equal(a.height, b.height);
          assert.ok(a.x + a.width <= b.x || a.y + a.height <= b.y);
          if (width === 1376) {
            assert.equal(a.y, b.y);
            assert.ok(a.x > row.x + row.width / 2);
          }
        }
      }
      await toChinese();
      checks.push("zh/en connector actions aligned on desktop and contained on narrow screens");
      await click("独立使用 Gateway");
      await page.getByText("已选择独立使用 Gateway", { exact: false }).waitFor();
      assert.equal(generation, 0);
      checks.push("independent choice persists without pairing and leaves explicit connect available");
      await click("连接 seenzus");
      const panel = page.locator(".pair-card");
      const pasteFallback = panel.locator("details.paste-fallback");
      const returnField = panel.getByLabel("粘贴配对链接");
      const generate = panel.getByRole("button", { name: "确认连接", exact: true });
      await generate.waitFor();
      assert.equal(generation, 0);
      // Declining closes the panel without creating an invitation.
      await panel.getByText("查看同步范围", { exact: true }).click();
      for (const item of ["安装标识", "当前状态", "各接入账号的名称", "操作结果", "局域网地址", "历史记录"]) {
        await panel.getByText(item).first().waitFor();
      }
      await panel.getByRole("button", { name: "暂不连接", exact: true }).click();
      await panel.waitFor({ state: "hidden" });
      assert.equal(generation, 0);
      await page.getByText("可选，用于远程控制、自动化和成员共享", { exact: true }).waitFor();
      await click("连接 seenzus");
      await generate.waitFor();
      assert.equal(await page.getByLabel("机器名称").inputValue(), "Studio");
      assert.doesNotMatch(await panel.textContent(), /局域网直连|手动填写 MQTT 参数|绑定 MQTT/);
      assert.equal(await panel.locator('[role="radio"], .advanced, input[name="broker"], input[name="password"]').count(), 0);
      async function productionOnly(root) {
        assert.doesNotMatch(await root.textContent(), /自定义链接|配对服务地址|Custom URL|Pairing service URL/i);
        assert.equal(await root.locator('input[type="url"], input[name="api_base"]').count(), 0);
      }
      async function presetButtons(en) {
        await productionOnly(panel);
        const buttons = panel.locator(".presets button");
        assert.deepEqual(await buttons.evaluateAll((nodes) =>
          nodes.map((el) => [el.firstChild.textContent, el.title, el.querySelector("small").textContent])), [
          [en ? "China" : "国内正式", "app.seenzus.cn", "app.seenzus.cn"],
          [en ? "Global" : "境外正式", "seenzus.ai", "seenzus.ai"],
        ]);
      }
      await presetButtons(false);
      assert.equal(await panel.locator(".presets [aria-pressed=true]").getAttribute("title"), "app.seenzus.cn");
      assert.equal(await returnField.count(), 0);
      assert.equal(await pasteFallback.count(), 0);
      await panel.screenshot({ path: path.join(out, "pair-default.png") });
      assert.equal(current, null);
      await click("开启局域网发现");
      await panel.getByRole("button", { name: "10.10.1.5" }).waitFor({ timeout: 6000 });
      assert.equal(current, null);
      await click("192.168.33.8");
      checks.push("host explicitly selects the phone LAN before issuing an invitation");
      await panel.getByText("fixture-first", { exact: true }).waitFor();
      const appLink = panel.getByRole("link", { name: "在 seenzus App 中打开" });
      assert.equal(await appLink.getAttribute("href"), "seenzus://pair?mode=lan&code=first");
      current.advertising = false;
      await panel.getByText(/自动发现不可用/).waitFor({ timeout: 9000 });
      assert.equal(await appLink.getAttribute("href"), "seenzus://pair?mode=lan&code=first");
      assert.equal(await panel.getByLabel("配对码", { exact: true }).textContent(), "first");
      assert.equal(await panel.locator(".qr-well").count(), 1);
      checks.push("advertiser exit preserves the same private LAN invitation");
      await click("重新生成");
      await panel.getByText("fixture-second", { exact: true }).waitFor();
      await panel.getByText(/自动发现不可用/).waitFor();
      assert.equal(await appLink.getAttribute("href"), "seenzus://pair?mode=lan&code=second");
      current.authorizing = true;
      await panel.getByText(/已停止发现/).waitFor();
      assert.equal(await appLink.count(), 0);
      await click("取消配对");
      await generate.waitFor();
      assert.equal(current, null);
      checks.push("explicit LAN discovery, single-phone link, rotation, multicast fallback and cancel");
      await page.getByLabel("机器名称").fill("Draft name");
      const pairRoute = page.url();
      await toEnglish();
      assert.equal(page.url(), pairRoute);
      await presetButtons(true);
      assert.equal(await panel.getByLabel("Machine name").inputValue(), "Draft name");
      await panel.getByRole("button", { name: "Confirm connection" }).waitFor();
      assert.doesNotMatch(await panel.innerText(), /机器名称|配对环境|确认连接|国内正式/);
      await panel.screenshot({ path: path.join(out, "pair-en.png") });
      await toChinese();
      await page.getByLabel("机器名称").fill("Studio");
      await generate.click();
      await page.getByLabel("配对授权二维码").waitFor();
      assert.equal(current.mode, "relay");
      assert.equal(current.environment, "cn");
      const legacy = qr(0, "L");
      legacy.addData(Buffer.from(current.qr_text, "utf8").toString("latin1"), "Byte");
      legacy.make();
      assert.ok(Buffer.byteLength(current.qr_text) > 2331);
      const legacyCanvas = panel.locator(".qr-well canvas");
      assert.equal(await legacyCanvas.evaluate(el => el.width), (legacy.getModuleCount() + 12) * 8);
      assert.equal(await panel.getByRole("link", {name:"打开 seenzus 授权页"}).getAttribute("href"),new URL(current.qr_text).href);
      await page.setViewportSize({ width: 320, height: 700 });
      await page.evaluate(() => {
        window.originalDPR = Object.getOwnPropertyDescriptor(window, "devicePixelRatio");
        Object.defineProperty(window, "devicePixelRatio", { configurable: true, value: 0.75 });
        window.dispatchEvent(new Event("resize"));
      });
      assert.equal(await widthOK(page), 320);
      const shown = await legacyCanvas.evaluate(el => el.getBoundingClientRect().width * devicePixelRatio);
      assert.ok(Math.abs(shown - (legacy.getModuleCount() + 12)) < 0.02);
      await page.evaluate(() => {
        if (window.originalDPR) Object.defineProperty(window, "devicePixelRatio", window.originalDPR);
        else delete window.devicePixelRatio;
        delete window.originalDPR;
        window.dispatchEvent(new Event("resize"));
      });
      await page.setViewportSize({width:1376,height:900});
      checks.push("legacy long relay falls back to L without clipping modules or changing the direct link");
      assert.equal(await pasteFallback.count(), 0);
      assert.equal(await returnField.count(), 0);
      const first = await page
        .getByLabel("配对码", { exact: true })
        .textContent();
      await click("重新生成");
      await page.waitForFunction(
        (prev) =>
          document.querySelector('code[aria-label="配对码"]')?.textContent !==
          prev,
        first,
      );
      assert.equal(await pasteFallback.count(), 0);
      await page.getByLabel("机器名称").fill("Studio North");
      await click("保存");
      await page.getByText("新名称将在下次生成配对链接时使用。").waitFor();
      assert.equal(machineName, "Studio North");
      for (const env of ["境外正式", "国内正式", "境外正式"]) {
        await page.getByRole("button", { name: new RegExp(env) }).click();
      }
      assert.equal(await panel.locator(".presets button").count(), 2);
      assert.doesNotMatch(await panel.innerText(), /自定义链接|配对服务地址|回调网址/);
      assert.equal(await returnField.count(), 0);
      await generate.click();
      await page.getByRole("link", { name: "打开 seenzus 授权页" }).waitFor();
      assert.equal(current.environment, "global");
      await page
        .locator(".pair-card")
        .screenshot({ path: path.join(out, "pair-relay.png") });
      // Independently build byte-mode modules from Node's UTF-8 bytes, then compare
      // every module to the actual browser canvas and check the clickable URL agrees.
      const expectedQR = qr(0, "M");
      expectedQR.addData(
        Buffer.from(current.qr_text, "utf8").toString("latin1"),
        "Byte",
      );
      expectedQR.make();
      const moduleCount = expectedQR.getModuleCount();
      const actual = await page.locator(".qr-well canvas").evaluate((el, n) => {
        const ctx = el.getContext("2d"),
          px = el.width / (n + 12),
          image = ctx.getImageData(0, 0, el.width, el.height).data;
        const width = el.getBoundingClientRect().width;
        if (px < 6 || width < 220 || !Number.isInteger(width * devicePixelRatio / (n + 12)))
          throw new Error("QR modules too small or uneven");
        for (let y = 0; y < el.height; y++)
          for (let x = 0; x < el.width; x++) {
            const at = (y * el.width + x) * 4;
            const value = image[at];
            if ((value !== 0 && value !== 255) || image[at + 1] !== value || image[at + 2] !== value || image[at + 3] !== 255)
              throw new Error("QR contrast");
            if (Math.min(x, y, el.width - x - 1, el.height - y - 1) < 6 * px && value !== 255)
              throw new Error("QR quiet zone");
          }
        return Array.from({ length: n * n }, (_, i) => {
          const x = Math.floor(((i % n) + 6.5) * px),
            y = Math.floor((Math.floor(i / n) + 6.5) * px);
          return image[(y * el.width + x) * 4] < 128;
        });
      }, moduleCount);
      assert.deepEqual(
        actual,
        Array.from({ length: moduleCount ** 2 }, (_, i) =>
          expectedQR.isDark(Math.floor(i / moduleCount), i % moduleCount),
        ),
      );
      assert.equal(
        await page
          .getByRole("link", { name: "打开 seenzus 授权页" })
          .getAttribute("href"),
        new URL(current.qr_text).href,
      );
      await page
        .locator(".qr-well canvas")
        .screenshot({ path: path.join(out, "unicode-qr-sample.png") });
      checks.push(
        "rendered relay QR matches UTF-8 byte-mode modules for Chinese and supplementary characters; the clickable link is their canonical HTTPS URL",
      );
      await page.getByText(/手机可使用移动网络/).waitFor();
      assert.equal(await pasteFallback.count(), 0);
      assert.equal(await returnField.count(), 0);
      await page.setViewportSize({ width: 390, height: 844 });
      assert.equal(await widthOK(page), 390);
      assert.ok(await panel.locator(".codebox button").evaluate((button) => {
        const bounds = button.closest(".pair-fields").getBoundingClientRect();
        const rect = button.getBoundingClientRect();
        return rect.width > 0 && rect.left >= bounds.left && rect.right <= bounds.right;
      }), "long pairing URL must leave the copy button inside the mobile card");
      await panel.screenshot({ path: path.join(out, "pair-device-mobile.png") });
      await page.setViewportSize({ width: 1376, height: 900 });
      current = { mode: "relay", status: "waiting", pending_commit: true, bound: false, expires_at: current.expires_at };
      await panel.getByText("正在等待 seenzus 确认，请勿重复授权。", { exact: true }).waitFor();
      assert.equal(paired, false);
      assert.equal(await pasteFallback.count(), 0);
      assert.equal(await panel.locator("button, input, canvas").count(), 0);
      confirmPending = true;
      await page.getByRole("button", { name: "解除绑定" }).waitFor();
      assert.equal(confirmPending, false);
      checks.push("background Device Flow enters pending_commit without resubmission controls, inspect observes binding and refreshes");
      await page.getByText("自定义 · 演示世界", { exact: true }).waitFor();
      await page.getByText("桥接 ID · bridge-fixture", { exact: true }).waitFor();
      await page.getByText(/书房主机 · 目录已发布 · 12 台设备 · 心跳 8 秒前/).waitFor();
      assert.ok(cancelled >= 1);
      assert.ok(paired);
      await page.getByText(/当前配对缺少同步删除授权/).waitFor();
      checks.push(
        "no manual MQTT form, explicit generation, rename, two production presets, no callback inputs on creation or regeneration",
      );
      const expires_at = new Date(Date.now() + 600000).toISOString();
      async function reopen() {
        await page.goto(origin + "/#pair");
        await page.reload();
      }
      await click("解除绑定");
      const localOnly = page.getByRole("button", { name: "强制仅解绑本地" });
      for (const expected of ["操作未完成，请重试。", "请先解除当前绑定，再重新配对。"]) {
        await click("确认解绑");
        await page.getByText(expected, { exact: true }).waitFor();
        assert.equal(await localOnly.count(), 0);
        assert.doesNotMatch(await page.locator("body").innerText(), /PRIVATE_FIXTURE_DETAIL/);
      }
      await click("确认解绑");
      await localOnly.waitFor();
      await page.getByText(/远端暂未确认清理/).waitFor();
      assert.equal(unbindCalls, 3);
      // Switch via a second tab while the confirmation dialog is still open.
      const languageTab = await ctx.newPage();
      try {
        await languageTab.goto(origin);
        await languageTab.getByRole("button", { name: "切换到英文" }).click();
        await page.getByText(/Remote cleanup is unconfirmed/).waitFor();
        await page.getByText(/This pairing lacks permission to delete cloud devices/).waitFor();
        await page.getByRole("button", { name: "Force local unbind" }).waitFor();
        await languageTab.getByRole("button", { name: "Switch to Chinese" }).click();
        await localOnly.waitFor();
      } finally { await languageTab.close(); }
      await click("取消");
      await reopen();
      await click("解除绑定");
      await localOnly.waitFor();
      assert.equal(unbindCalls, 3);
      // A status refresh invalidates the open dialog, including its force action.
      bindingID = "b".repeat(64);
      removalReason = "catalog_frame_too_large";
      await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
      await page.getByText(/设备目录请求超过 4 MiB/).waitFor();
      await localOnly.waitFor({ state: "detached" });
      const pausedZh = await page.locator("body").innerText();
      assert.doesNotMatch(pausedZh, /不会自动删除/);
      assert.match(pausedZh, /目录缩小后.*可能恢复/);
      await toEnglish();
      const pausedEn = await page.locator("body").innerText();
      assert.doesNotMatch(pausedEn, /will not be deleted automatically/);
      assert.match(pausedEn, /4 MiB.*may resume.*catalog shrinks/);
      await toChinese();
      assert.equal(unbindCalls, 3);
      await click("解除绑定");
      await localOnly.waitFor();
      bridgeID = "bridge-replacement";
      removalReason = "catalog_http_413";
      await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
      await page.getByText(/云端拒绝了设备目录请求（413）/).waitFor();
      await localOnly.waitFor({ state: "detached" });
      await page.getByText(/移除集成时，云端设备不会自动删除/).waitFor();
      await toEnglish();
      await page.getByText(/Cloud devices will not be deleted automatically on removal/).waitFor();
      await toChinese();
      checks.push("4 MiB pauses can recover while HTTP 413 stops automatic deletion in both languages");
      removalReason = "pairing_missing_catalog_removal_proof";
      await page.getByText("桥接 ID · bridge-replacement", { exact: true }).waitFor();
      assert.equal(unbindCalls, 3);
      await click("解除绑定");
      await localOnly.waitFor();
      paired = cleanupPending = false;
      await page.evaluate(() => document.dispatchEvent(new Event("visibilitychange")));
      await page.getByText("未绑定", { exact: true }).waitFor();
      await localOnly.waitFor({ state: "detached" });
      // A change that races submission can reach the server before the next poll.
      paired = cleanupPending = replaceBeforeUnbind = true;
      bindingID = "c".repeat(64);
      await reopen();
      await click("解除绑定");
      await localOnly.click();
      await click("确认仅解绑本机");
      await page.getByText(/seenzus 绑定已变更/).waitFor();
      assert.equal(await localOnly.count(), 0);
      assert.ok(await page.getByRole("button", { name: "确认解绑" }).isDisabled());
      for (const lang of ["en", "zh"]) {
        await page.evaluate((value) => {
          const key = "seenzus-gateway.lang";
          localStorage.setItem(key, value);
          window.dispatchEvent(new StorageEvent("storage", { key, storageArea: localStorage }));
        }, lang);
        await page.getByText(lang === "en" ? /The seenzus binding has changed/ : /seenzus 绑定已变更/).waitFor();
      }
      assert.doesNotMatch(await page.locator("body").innerText(), /PRIVATE_FIXTURE_DETAIL/);
      assert.ok(paired && cleanupPending);
      await click("取消");
      replaceBeforeUnbind = false;
      checks.push("unbind closes on reused bridge ID, changed bridge or removal and locks on stale submission");
      await reopen();
      await click("解除绑定");
      await localOnly.click();
      await click("确认仅解绑本机");
      await page.getByRole("button", { name: "连接 seenzus", exact: true }).waitFor();
      await page.getByText(/云端数据源尚未同步删除/).waitFor();
      assert.equal(unbindCalls, 5);
      assert.ok(!paired && !cleanupPending);
      checks.push("localized safe faults and explicit local-only unbind after cleanup_pending or pending_cleanup");
      paired = true;
      cloudMode = "insufficient_permission";
      await reopen();
      await click("解除绑定");
      await page.getByText(/解绑将直接删除/).waitFor();
      await click("确认解绑");
      await page.getByText(/权限不足或配对委托已撤销/).waitFor();
      assert.equal(await localOnly.count(), 0);
      assert.doesNotMatch(await page.locator("body").innerText(), /PRIVATE_FIXTURE_DETAIL/);
      cloudMode = "unbind_revoking";
      await click("确认解绑");
      await page.getByText(/云端正在撤销旧连接/).waitFor();
      assert.equal(await localOnly.count(), 0);
      cloudMode = "success";
      await click("确认解绑");
      await page.getByRole("button", { name: "连接 seenzus", exact: true }).waitFor();
      paired = true;
      cloudMode = "unbind_offline";
      await reopen();
      await click("解除绑定");
      await click("确认解绑");
      await localOnly.click();
      assert.ok(paired);
      await page.getByText(/云端数据源尚未同步删除/).waitFor();
      await page.evaluate(() => {
        const key = "seenzus-gateway.lang";
        localStorage.setItem(key, "en");
        window.dispatchEvent(new StorageEvent("storage", { key, storageArea: localStorage }));
      });
      await page.getByText(/Cloud deletion was not synced/).waitFor();
      await click("Confirm local removal");
      await page.getByText(/Cloud deletion was not synced/).waitFor();
      await page.getByRole("button", { name: "Connect seenzus", exact: true }).waitFor();
      await click("Switch to Chinese");
      assert.ok(!paired);
      cloudMode = "";
      checks.push("v1 direct removal, revoked delegation, pending revocation and bilingual offline-only confirmation");
      paired = false;
      current = {
        mode: "relay",
        status: "waiting",
        environment: "cn",
        expires_at,
        invitation_id: "previous-cli",
        connection_code: "CLI-SAMPLE-NOT-FOR-THIS-BROWSER",
      };
      const beforeGeneration = generation,
        beforeCancel = cancelled;
      for (const environment of ["cn", "custom"]) {
        current = { ...current, environment, invitation_id: "previous-cli-" + environment };
        await reopen();
        const existing = panel.locator(".existing-pair");
        await existing.getByText("已有配对邀请", { exact: true }).waitFor();
        assert.ok((await existing.innerText()).includes("环境 " + environment + " · 有效至"));
        assert.equal(await panel.locator(".presets button").count(), 2);
        await productionOnly(panel.locator(".relay-setup"));
        assert.equal(await panel.getByText(current.connection_code).count(), 0);
        assert.equal(generation, beforeGeneration);
        assert.equal(cancelled, beforeCancel);
      }
      await toEnglish();
      await panel.getByText(/Environment custom · Valid until/).waitFor();
      await toChinese();
      assert.equal(await pasteFallback.count(), 0);
      await page.getByLabel("机器名称").fill("Still same invitation");
      await click("保存");
      await page.getByRole("button", { name: /境外正式/ }).click();
      assert.equal(generation, beforeGeneration);
      assert.equal(cancelled, beforeCancel);
      assert.equal(await page.getByText(current.connection_code).count(), 0);
      await click("重新生成");
      await page.getByRole("img", { name: "配对授权二维码" }).waitFor();
      assert.equal(generation, beforeGeneration + 1);
      assert.equal(current.environment, "global");
      checks.push("CLI cn and custom invitations remain private and intact until explicit production regeneration");
      // Simulate a CLI issuing a replacement between this page's paint and click.
      const rowBefore = generation,
        cancelsBefore = cancelled;
      current = {
        ...current,
        mode: "relay",
        environment: "cn",
        status: "waiting",
        invitation_id: "from-cli",
        connection_code: "private-on-other-screen",
      };
      await page.getByRole("button", { name: /国内正式/ }).click();
      await page.getByText("已有配对邀请", { exact: true }).waitFor();
      assert.equal(rejectedCancel, 1);
      assert.equal(cancelled, cancelsBefore);
      assert.equal(generation, rowBefore);
      assert.equal(current.invitation_id, "from-cli");
      assert.equal(
        await page.getByRole("img", { name: "配对授权二维码" }).count(),
        0,
      );
      checks.push(
        "stale Web environment switch includes invitation ID, leaves newer CLI relay intact and clears old QR after read-only reload",
      );
      await page.getByRole("button", { name: /境外正式/ }).click();
      await click("重新生成");
      await page.getByRole("img", { name: "配对授权二维码" }).waitFor();
      const generationBeforeSameMode = generation;
      current = {
        ...current,
        invitation_id: "cli-again-same-mode",
        connection_code: "another-private-code",
      };
      await click("取消配对");
      await page.getByText("已有配对邀请", { exact: true }).waitFor();
      assert.equal(rejectedCancel, 2);
      assert.equal(cancelled, cancelsBefore);
      assert.equal(generation, generationBeforeSameMode);
      assert.equal(current.invitation_id, "cli-again-same-mode");
      assert.equal(
        await page.getByRole("img", { name: "配对授权二维码" }).count(),
        0,
      );
      checks.push(
        "stale explicit cancel also preserves the new CLI invitation when its mode is identical",
      );
      const lan = {
        mode: "lan", status: "waiting", invitation_id: "cli-lan", expires_at,
        connection_code: "CLI-LAN-PRIVATE",
      };
      current = lan;
      await reopen();
      await panel.getByText(/局域网配对码仍可在原来的终端使用/).waitFor();
      current = null;
      await reopen();
      await generate.waitFor();
      const beforePreflight = inspections;
      current = lan;
      await generate.click();
      const lanHint = panel.getByText(/局域网配对码仍可在原来的终端使用/);
      await lanHint.waitFor();
      assert.equal(inspections, beforePreflight + 1);
      assert.equal(current, lan);
      assert.equal(generation, generationBeforeSameMode);
      current = null;
      await reopen();
      await generate.waitFor();
      current = { ...lan, invitation_id: "cli-lan-after-idle" };
      await lanHint.waitFor();
      assert.equal(current.invitation_id, "cli-lan-after-idle");
      checks.push("after idle, generation preflight preserves a late CLI LAN invitation and idle polls surface another without a click");
      assert.equal(await pasteFallback.count(), 0);
      assert.equal(await panel.getByText(current.connection_code).count(), 0);
      assert.equal(generation, generationBeforeSameMode);
      assert.equal(cancelled, cancelsBefore);
      current = null;
      await reopen();
      await generate.waitFor();
      insertBeforeStart = { ...lan, invitation_id: "late-cli-A" };
      await generate.click();
      await lanHint.waitFor();
      assert.equal(current.invitation_id, "late-cli-A");
      assert.equal(startConflicts, 1);
      insertBeforeStart = {
        mode: "relay", status: "waiting", invitation_id: "late-cli-B",
        expires_at: new Date(Date.now() + 1500).toISOString(),
      };
      await click("重新生成");
      await panel.getByText(/云端配对链接仍可在原来的终端使用/).waitFor();
      assert.equal(current.invitation_id, "late-cli-B");
      assert.equal(startConflicts, 2);
      assert.equal(generation, generationBeforeSameMode);
      assert.equal(cancelled, cancelsBefore);
      checks.push("start CAS rejects CLI insertion after idle inspect and rotation after inspecting A, reloading both winners");
      const expired = panel.getByText("配对码已到期，请重新生成。", { exact: true });
      await expired.waitFor();
      current = { ...lan, invitation_id: "after-expiry" };
      await lanHint.waitFor();
      assert.equal(await expired.count(), 0);
      checks.push("automatically discovering a new invitation clears the old expiry notice");
      insertBeforeStart = "removed";
      await click("重新生成");
      await panel.getByText("当前没有有效邀请，可重新生成", { exact: true }).waitFor();
      assert.equal(await panel.getByText(/已保留新邀请/).count(), 0);
      assert.equal(startConflicts, 3);
      assert.equal(current, null);
      assert.equal(generation, generationBeforeSameMode);
      await toEnglish();
      await panel.getByText("No active invitation. You can generate a new one.", { exact: true }).waitFor();
      assert.equal(await panel.getByText(/still active/).count(), 0);
      await toChinese();
      checks.push("A to idle CAS reports no active invitation in either language without sending a second start");
      for (const environment of ["custom"]) {
        current = {
          mode: "relay", status: "waiting", environment, expires_at,
          invitation_id: "agent-" + environment, operator_review: true,
          authorization_url: "https://example.invalid/agent-private",
        };
        await reopen();
        const review = panel.locator(".pair-review");
        await review.getByText("Agent 已生成配对邀请", { exact: true }).waitFor();
        assert.ok((await review.innerText()).includes("环境 " + environment + " · 有效至"));
        assert.equal(await panel.locator(".presets, canvas, a, input, button").count(), 0);
        assert.equal(generation, generationBeforeSameMode);
        assert.equal(cancelled, cancelsBefore);
      }
      checks.push("agent relay reviews show environment and expiry without the invitation or rotation controls");
      let request = {
        mode: "lan",
        status: "waiting",
        invitation_id: "from-agent",
        operator_review: true,
        expires_at,
      };
      current = request;
      await reopen();
      await page.getByText("Agent 已生成配对邀请", { exact: true }).waitFor();
      assert.equal(await generate.count(), 0);
      assert.equal(await pasteFallback.count(), 0);
      assert.equal(
        await page.getByRole("button", { name: "重新生成" }).count(),
        0,
      );
      current = {
        ...request,
        status: "approval_required",
        approval_id: "fixture-approval-id",
        broker: "mqtts://broker.example.invalid:8883",
        bridge_id: "Studio-Sample",
        topic_root: "devices/demo",
        environment: "custom",
        source_name: "Browser fixture",
      };
      await page
        .getByRole("heading", { name: "批准 Agent 请求的连接？" })
        .waitFor();
      await page
        .getByText("mqtts://broker.example.invalid:8883", { exact: true })
        .waitFor();
      await page
        .locator(".pair-review")
        .screenshot({ path: path.join(out, "operator-approval.png") });
      await panel.locator(".pair-review").getByText("custom", { exact: true }).waitFor();
      await toEnglish();
      await panel.getByText(/Valid until/).waitFor();
      await panel.getByRole("button", { name: "Confirm connection" }).waitFor();
      await toChinese();
      const pendingApproval = { ...current };
      await click("暂不连接");
      await page.locator(".pair-review").waitFor({ state: "hidden" });
      assert.equal(rejections, 1);
      assert.equal(paired, false);
      await reopen();
      await generate.waitFor();
      current = {
        ...pendingApproval,
        invitation_id: "after-idle-agent",
        approval_id: "second-fixture-id",
        broker: "wss://broker.example.invalid:8443/tenant-b/mqtt",
      };
      await page
        .getByText("wss://broker.example.invalid:8443/tenant-b/mqtt", {
          exact: true,
        })
        .waitFor();
      assert.equal(await panel.locator(".presets").count(), 0);
      assert.equal(generation, generationBeforeSameMode);
      checks.push("Agent approval arriving on the open idle panel appears automatically without reload");
      await click("确认连接");
      await page.getByRole("button", { name: "解除绑定" }).waitFor();
      assert.equal(approvals, 1);
      assert.equal(paired, true);
      checks.push(
        "inspect preserves earlier CLI relay and LAN invitations and hides their codes; environment selection alone preserves them; explicit replacement rotates; same-invitation waiting metadata retains our QR; operator reviews, rejects and approves separate scoped Agent claims",
      );
      await mcpPanel.getByText("HTTP 客户端配置", { exact: true }).click();
      await mcpPanel.getByRole("button", { name: "复制配置", exact: true }).waitFor();
      assert.equal(JSON.parse(await mcpPanel.locator("pre").innerText()).mcpServers["seenzus-gateway"].url, origin + "/mcp");
      await click("签发令牌");
      await page.getByLabel("名称", { exact: true }).fill("Studio");
      await page
        .getByRole("dialog")
        .getByRole("button", { name: "签发令牌" })
        .click();
      assert.equal(
        await page.getByLabel("新令牌", { exact: true }).getAttribute("type"),
        "password",
      );
      await click("完成");
      assert.equal(await page.getByLabel("新令牌", { exact: true }).count(), 0);
      await click("吊销");
      await click("确认吊销");
      await page.getByText("尚未签发 Agent 令牌").waitFor();
      checks.push(
        "MCP config, masked one-time issuance and confirmed revocation",
      );
      await click("实时日志与备份");
      await click("恢复");
      await click("取消");
      assert.equal(restores, 0);
      await click("恢复");
      await click("确认恢复");
      await page.getByRole("dialog").waitFor({ state: "hidden" });
      assert.equal(restores, 1);
      checks.push("audit, restore cancel / confirm");
      await click("设备总览");
      await page
        .getByRole("group", { name: "连接状态" })
        .getByRole("button", { name: /离线/ })
        .click();
      assert.equal(await page.locator(".device-row").count(), 1);
      await page
        .getByRole("group", { name: "连接状态" })
        .getByRole("button", { name: /全部设备/ })
        .click();
      await click("切换深色外观");
      await shot("dashboard-dark");
      await click("切换浅色外观");
      checks.push("online filter and theme");
      // Use the production dashboard with only a loopback fixture. Only an
      // application in progress should request the public health endpoint.
      const toast = page.getByRole("region", { name: "软件更新" });
      const offer = (version) => toast.getByText("seenzus-gateway v" + version + " 已准备就绪", { exact: true });
      const footer = page.locator(".side-foot");
      const entry = footer.locator("button.update-entry");
      const topbar = page.locator(".topbar");
      async function checkEntry(version, tone) {
        await entry.waitFor();
        assert.equal(await entry.innerText(), version || "软件更新");
        assert.equal(await entry.getAttribute("title"), "检查软件更新");
        const label = await entry.getAttribute("aria-label");
        assert.ok(label.includes("检查软件更新") && label.includes(version));
        assert.equal(await entry.locator(".dot").count(), tone ? 1 : 0);
        if (tone) assert.ok(await entry.locator(".dot." + tone).isVisible());
        assert.doesNotMatch(await topbar.textContent(), /v?\d+\.\d+\.\d+/);
      }
      update = { mode: "native", state: "idle" };
      await click("刷新数据");
      await checkEntry("");
      update = { ...prepared };
      await click("刷新数据");
      await offer("0.4.0").waitFor();
      await toast.getByRole("heading", { name: "可用更新" }).waitFor();
      await toast.getByText("更新期间你的设备配置与数据不会丢失", { exact: true }).waitFor();
      const notes = toast.getByRole("link", { name: "发行说明" });
      assert.equal(await notes.getAttribute("href"), releaseNotes);
      assert.equal(await notes.getAttribute("target"), "_blank");
      assert.equal(await notes.getAttribute("rel"), "noopener noreferrer");
      const cardRect = await toast.boundingBox();
      assert.ok(cardRect.x > 950 && cardRect.y > 500);
      const bg = () => toast.evaluate(el => getComputedStyle(el).backgroundColor);
      const light = await bg();
      await checkEntry("v0.3.0", "good");
      await shot("update-light");
      await click("切换深色外观");
      assert.notEqual(await bg(), light);
      await checkEntry("v0.3.0", "good");
      await shot("update-dark");
      for (const w of [320, 390]) {
        await page.setViewportSize({width: w, height: 844});
        assert.equal(await widthOK(page), w);
        const rect = await toast.boundingBox();
        assert.ok(rect.y + rect.height <= (await page.locator(".main").boundingBox()).y);
      }
      await shot("update-dark-mobile");
      await click("返回网关");
      await checkEntry("v0.3.0", "good");
      await entry.scrollIntoViewIfNeeded();
      await shot("version-mobile-dark");
      await entry.click();
      await footer.waitFor({ state: "hidden" });
      await offer("0.4.0").waitFor();
      await click("切换浅色外观");
      await shot("update-light-mobile");
      await page.setViewportSize({width: 1376, height: 900});
      await click("忽略此版本");
      await toast.waitFor({state: "hidden"});
      assert.equal(dismissCalls, 1);
      assert.equal(update.dismissed_version, "0.4.0");
      await page.reload();
      await page.locator(".device-row").first().waitFor();
      assert.equal(await toast.count(), 0);
      update = {
        ...update, latest_version: "0.4.1",
        notes_url: "javascript:alert(1)",
        notes_summary: "<img src=x onerror=alert(1)>",
      };
      await click("刷新数据");
      await offer("0.4.1").waitFor();
      assert.equal(await toast.getByRole("link").count(), 0);
      await toast.locator("summary").click();
      await toast.getByText(update.notes_summary).waitFor();
      assert.equal(await toast.locator("img").count(), 0);
      for (const [index, url] of [
        "https://github.com/neuron-future/seenzus-gateway/releases/tag/v0.4.0",
        releaseNotes.replace("v0.", "v00."),
        releaseNotes + "9".repeat(64),
        "http://github.com/neuron-future/seenzus-gateway-releases/releases",
        "https://github.com@untrusted.invalid/neuron-future/seenzus-gateway-releases/releases",
        "https://github.com/neuron-future/seenzus-gateway-releases/releases?redirect=https://untrusted.invalid",
        releaseNotes + "\n",
      ].entries()) {
        update = { ...update, notes_url: url, latest_version: "0.4." + (index + 2) };
        await click("刷新数据");
        await offer(update.latest_version).waitFor();
        assert.equal(await toast.getByRole("link").count(), 0);
      }
      checks.push("update toast light / dark, mobile layout, version-specific dismissal, safe release URL and inert summary");

      update = { ...prepared, mode: "native", state: "available", manual_install_required: true };
      await click("刷新数据");
      await toast.getByText(/引擎摘要已变化/).waitFor();
      assert.equal(await toast.getByRole("button", {name: /^(更新|下载更新)$/}).count(), 0);
      assert.equal(await toast.getByRole("link", {name: "发行说明"}).getAttribute("href"), releaseNotes);
      await checkEntry("v0.3.0", "good");
      checks.push("changed engine offers only the verified release and manual ZIP replacement");
      const upgradeCommand = "export SEENZUS_GATEWAY_IMAGE=ghcr.io/neuron-future/seenzus-gateway:0.4.0 && docker compose -f deploy/compose.full.yml pull && docker compose -f deploy/compose.full.yml up -d";
      update = { ...prepared, mode: "notify_only", state: "available", upgrade_hint: upgradeCommand };
      await click("刷新数据");
      await toast.getByText("seenzus-gateway v0.4.0 可用", { exact: true }).waitFor();
      assert.equal(await toast.getByRole("button", {name: "更新", exact: true}).count(), 0);
      await checkEntry("v0.3.0", "good");
      assert.equal(await toast.locator("code").innerText(), upgradeCommand);
      await page.evaluate(() => {
        Object.defineProperty(navigator, "clipboard", {
          configurable: true,
          value: { writeText: async (value) => { window.__upgradeCommand = value; } },
        });
      });
      await click("复制升级命令");
      await toast.getByText("已复制", {exact: true}).waitFor();
      assert.equal(await page.evaluate(() => window.__upgradeCommand), upgradeCommand);
      await shot("update-container");
      const serviceHint = String.raw`& { $ErrorActionPreference='Stop'; .\scripts\install.ps1 -Mode service -DryRun; .\seenzus-gateway.exe uninstall --mode service --yes; if ($LASTEXITCODE -eq 0) { .\scripts\install.ps1 -Mode service } }`;
      update = {...update,upgrade_hint:serviceHint};
      await page.reload();
      await toast.getByText(serviceHint, {exact:true}).waitFor();
      assert.equal(await toast.getByRole("button", {name:"更新",exact:true}).count(),0);
      await page.evaluate(() => Object.defineProperty(navigator,"clipboard", {
        configurable:true, value:{writeText:async value=>{window.__upgradeCommand=value;}},
      }));
      await click("复制升级命令");
      await toast.getByText("已复制",{exact:true}).waitFor();
      assert.equal(await page.evaluate(()=>window.__upgradeCommand),serviceHint);
      await shot("update-service");
      checks.push("copy exact backend hints for NAS and Windows Service");
      assert.equal(healthReads + applyCalls, 0);
      assert.equal(checkCalls, 0, "opening a ready update must not start a check");
      const idleUpdate = { mode: "native", current_version: "0.3.0", state: "idle" };
      const currentUpdate = { ...idleUpdate, latest_version: "0.3.0", checked_at: now };
      const latest = toast.getByText("已是最新版本", { exact: true });
      const retry = toast.locator("button.btn").filter({ hasText: /^重试$/ });
      const checkedTime = (locale) => page.evaluate(({ value, locale }) =>
        new Intl.DateTimeFormat(locale, {
          month: "short", day: "numeric", hour: "2-digit", minute: "2-digit", hour12: false,
        }).format(new Date(value)), { value: now, locale });
      const progressAt = (percent) => ({
        ...prepared, state: "downloading", checked_at: now,
        download_total: 1000, download_bytes: percent * 10, download_percent: percent,
      });
      async function expectProgress(percent, en = false) {
        const region = en ? englishUpdate : toast;
        const title = en ? "Downloading update" : "下载更新";
        await region.getByRole("heading", { name: title, exact: true }).waitFor();
        const bar = region.getByRole("progressbar", { name: title });
        await region.getByText((en ? "Downloading... " : "下载中... ") + percent + "%", { exact: true }).waitFor();
        assert.deepEqual(await bar.evaluate((el) =>
          ["aria-valuemin", "aria-valuemax", "aria-valuenow"].map((name) => el.getAttribute(name))),
          ["0", "100", String(percent)]);
        assert.equal(await bar.locator("span").evaluate((el) => el.style.width), percent + "%");
        // Measure the rendered fill after the transition, not just its CSS target.
        await page.waitForFunction((pct) => {
          const rail = document.querySelector(".download-track");
          return rail && Math.abs(rail.firstElementChild.getBoundingClientRect().width -
            rail.getBoundingClientRect().width * pct / 100) < 0.1;
        }, percent);
        await region.getByText(en ? "Downloading seenzus-gateway v0.4.0" : "seenzus-gateway v0.4.0 正在下载", { exact: true }).waitFor();
        const link = region.getByRole("link", { name: en ? "Release notes" : "发行说明" });
        assert.equal(await link.getAttribute("href"), releaseNotes);
        assert.equal(await region.locator(":scope > button").count(), 0);
        await region.getByRole("button", { name: en ? "Minimize update window" : "最小化更新窗口" }).waitFor();
      }
      async function heldRequest(button, label) {
        let finish;
        holdCheck = new Promise((resolve) => { finish = resolve; });
        try {
          await button.click();
          await toast.getByRole("status").filter({ hasText: label }).waitFor();
          await toast.locator(".update-mark .spin").waitFor();
          assert.equal(await toast.locator(":scope > button").count(), 0);
          assert.equal(await latest.count(), 0);
          if (button === entry) {
            await entry.dblclick();
            await toEnglish();
            await page.getByText("Checking for updates…", { exact: true }).waitFor();
            await toChinese();
            await shot("update-checking");
          }
        } finally {
          finish();
          holdCheck = undefined;
        }
      }
      update = idleUpdate;
      checkResult = currentUpdate;
      await page.reload();
      await checkEntry("v0.3.0");
      assert.equal(await toast.count(), 0);
      await heldRequest(entry, "正在检查更新…");
      await toast.getByRole("heading", { name: "软件更新" }).waitFor();
      await latest.waitFor();
      assert.equal(checkCalls, 1);
      await toast.locator(".update-mark.success .lucide-circle-check").waitFor();
      assert.equal(await toast.locator(".update-body p").filter({ hasText: /^seenzus-gateway v/ }).innerText(), "seenzus-gateway v0.3.0 · 检查于 " + await checkedTime("zh-CN"));
      assert.equal(await toast.getByRole("button", { name: "检查更新" }).count(), 0);
      await shot("update-current");
      await toEnglish();
      const englishUpdate = page.getByRole("region", { name: "Software updates" });
      await englishUpdate.getByText("You're up to date", { exact: true }).waitFor();
      await englishUpdate.locator(".update-mark.success .lucide-circle-check").waitFor();
      assert.equal(await englishUpdate.locator(".update-body p").filter({ hasText: /^seenzus-gateway v/ }).innerText(), "seenzus-gateway v0.3.0 · Checked at " + await checkedTime("en-US"));
      assert.equal(await englishUpdate.getByRole("button", { name: "Check for updates" }).count(), 0);
      assert.doesNotMatch(await englishUpdate.innerText(), /当前版本|检查更新|软件更新|已是最新版本/);
      await shot("update-en");
      await toChinese();
      await latest.hover();
      await page.waitForTimeout(5200);
      assert.ok(await latest.isVisible());
      const closeNotice = toast.getByRole("button", { name: "关闭更新提示" });
      await closeNotice.focus();
      await page.mouse.move(2, 2);
      await page.waitForTimeout(5200);
      assert.ok(await latest.isVisible());
      await entry.focus();
      await toast.waitFor({ state: "hidden", timeout: 6000 });
      assert.equal(checkCalls, 1);
      checks.push("single-flight badge check, bilingual dated success with no action, hover and focus pause then auto-close");
      await page.setViewportSize({ width: 390, height: 844 });
      await click("返回网关");
      await checkEntry("v0.3.0");
      await entry.scrollIntoViewIfNeeded();
      await shot("version-mobile-light");
      await entry.click();
      await footer.waitFor({ state: "hidden" });
      await latest.waitFor();
      assert.equal(checkCalls, 2);
      await shot("update-current-mobile");
      await toEnglish();
      await englishUpdate.getByText("You're up to date", { exact: true }).waitFor();
      assert.equal(await widthOK(page), 390);
      await shot("update-en-mobile");
      await toChinese();
      await closeNotice.click();
      await toast.waitFor({ state: "hidden" });
      await page.setViewportSize({ width: 1376, height: 900 });
      checks.push("sidebar version, fallback, only ready or notify-only availability dots, desktop and mobile checks and manual close");

      update = checkResult = { ...idleUpdate, channel: "beta", checked_at: now, latest_version: "" };
      await page.reload();
      await checkEntry("v0.3.0");
      await entry.click();
      await toast.getByText(/^上次检查于 .+，请重新检查当前通道更新$/).waitFor();
      assert.equal(checkCalls, 3);
      assert.equal(await latest.count(), 0);
      checkResult = { ...currentUpdate, last_error: "unsafe_home" };
      await click("检查更新");
      await retry.waitFor();
      await toast.getByRole("alert").filter({ hasText: "更新检查失败，请稍后重试。" }).waitFor();
      assert.equal(await toast.getByText(/已是最新版本|上次检查于/).count(), 0);
      assert.equal(checkCalls, 4);
      checks.push("old channel timestamp and idle with last_error never claim the latest version");
      checkResult = { ...idleUpdate, state: "error" };
      await retry.click();
      await toast.locator(".update-mark.failure .lucide-circle-alert").waitFor();
      await retry.waitFor();
      assert.equal(checkCalls, 5);
      checkResult = currentUpdate;
      await retry.click();
      await latest.waitFor();
      assert.equal(checkCalls, 6);
      await page.waitForTimeout(600);
      checkResult = undefined;
      await entry.click();
      await retry.waitFor();
      assert.equal(checkCalls, 7);
      await toast.locator('strong[role="alert"]').waitFor();
      await shot("update-error");
      await toEnglish();
      await englishUpdate.getByRole("button", { name: "Retry" }).waitFor();
      await page.waitForTimeout(5300);
      assert.ok(await englishUpdate.getByRole("alert").isVisible());
      await toChinese();
      checkResult = { ...prepared, state: "available", checked_at: now };
      await retry.click();
      const download = toast.getByRole("button", { name: "下载更新" });
      await download.waitFor();
      await checkEntry("v0.3.0");
      await entry.click();
      assert.equal(checkCalls, 8);
      assert.equal(await latest.count(), 0);
      checkResult = { ...prepared, checked_at: now };
      explicitDownload = true;
      let finishDownload;
      holdCheck = new Promise((resolve) => { finishDownload = resolve; });
      let sample = -3;
      readProgress = () => progressAt(sample);
      try {
        await download.click();
        await expectProgress(0);
        sample = 42.7;
        await expectProgress(42);
        await shot("download-42");
        await toast.getByRole("button", { name: "最小化更新窗口" }).click();
        await toast.waitFor({ state: "hidden" });
        await entry.click();
        await expectProgress(42);
        await toEnglish();
        await expectProgress(42, true);
        await shot("download-en");
        await page.emulateMedia({ reducedMotion: "reduce" });
        assert.equal(await page.locator(".download-track span").evaluate((el) =>
          getComputedStyle(el).transitionDuration), "0s");
        await page.setViewportSize({ width: 390, height: 844 });
        assert.equal(await widthOK(page), 390);
        await shot("download-mobile");
        await page.setViewportSize({ width: 1376, height: 900 });
        await page.emulateMedia({ reducedMotion: "no-preference" });
        sample = 105;
        await expectProgress(100, true);
        await toChinese();
        await expectProgress(100);
        await toast.getByRole("button", { name: "最小化更新窗口" }).click();
        await toast.waitFor({ state: "hidden" });
      } finally {
        finishDownload();
        readProgress = holdCheck = undefined;
      }
      checks.push("manual download 0/42/100, clamp, bilingual ARIA, minimize and reopen without a second check");
      await offer("0.4.0").waitFor();
      explicitDownload = false;
      await entry.click();
      await page.waitForTimeout(5300);
      assert.equal(checkCalls, 9);
      assert.ok(await toast.locator("button.primary").filter({ hasText: /^更新$/ }).isVisible());
      assert.equal(await latest.count(), 0);
      checks.push("secondary retry handles status and transport failures, download spinner, no stale timer or redundant check for available and ready");
      await click("更新");
      const progress = toast.getByRole("button", {name:"正在更新并重启…"});
      await progress.waitFor();
      assert.ok(await progress.isDisabled());
      await entry.click();
      assert.equal(checkCalls, 9);
      await shot("update-applying");
      await page.waitForResponse(response => response.url() === origin + "/api/v1/health");
      assert.equal(applyCalls, 1);
      assert.ok(healthReads > 0);
      assert.ok(await progress.isDisabled());
      update = {mode:"native", current_version:"0.4.0", state:"idle"};
      health = {version:"0.4.0",ready:false};
      await page.waitForResponse(response => response.url() === origin + "/api/v1/health");
      assert.ok(await progress.isDisabled());
      health = {version:"0.4.0",ready:true};
      await page.waitForEvent("load");
      await page.locator(".device-row").first().waitFor();
      assert.equal(await toast.count(), 0);
      assert.equal(applyCalls, 1);
      await checkEntry("v0.4.0");
      // Another administrator started an update. A rollback restores the old
      // version, so the health signal must refresh even without a version bump.
      update = { mode: "native", current_version: "0.4.0", latest_version: "0.5.0", state: "applying" };
      await click("刷新数据");
      await progress.waitFor();
      update = { mode: "native", current_version: "0.4.0", failed_version: "0.5.0", state: "rolled_back", last_error: "rollback" };
      health = { version: "0.4.0", ready:true, rolled_back: true };
      await page.waitForEvent("load");
      await toast.getByRole("heading", {name:"更新已回滚"}).waitFor();
      await toast.getByText("已恢复至 seenzus-gateway v0.4.0").waitFor();
      await checkEntry("v0.4.0", "warn");
      assert.equal(await toast.getByText(/更新检查失败/).count(), 0);
      await entry.click();
      await toast.locator("button.btn").filter({ hasText: /^重新检查$/ }).waitFor();
      await toEnglish();
      await englishUpdate.getByRole("button", { name: "Check again" }).waitFor();
      await toChinese();
      assert.equal(checkCalls, 9);
      await shot("update-rollback");
      update = { ...update, last_error: "version_blocked" };
      await page.reload();
      await toast.getByRole("heading", { name: "更新已回滚" }).waitFor();
      await toast.getByText("已恢复至 seenzus-gateway v0.4.0").waitFor();
      assert.equal(await toast.getByText(/更新检查失败/).count(), 0);
      checkResult = update;
      await click("重新检查");
      await toast.getByRole("heading", { name: "更新已回滚" }).waitFor();
      assert.equal(checkCalls, 10);
      assert.equal(await toast.getByRole("alert").count(), 0);
      checks.push("rollback and version_blocked retain the rollback message without a generic update check error");
      await click("关闭更新提示");
      await toast.waitFor({state:"hidden"});
      update = { ...idleUpdate, state: "error" };
      checkResult = currentUpdate;
      await page.reload();
      await checkEntry("v0.3.0");
      await entry.dblclick();
      await latest.waitFor();
      await page.waitForTimeout(650);
      assert.equal(checkCalls, 11);
      await click("关闭更新提示");
      await toast.waitFor({ state: "hidden" });
      checks.push("fast double click from a previous error triggers exactly one new check");
      // Both gaps are below 500 ms, but the burst outlasts the old fixed window.
      const burst = await entry.evaluate(async (button) => {
        const clickTimes = [];
        for (let i = 0; i < 3; i++) {
          if (i) await new Promise((done) => setTimeout(done, 280));
          if (i === 2 && document.querySelector(".update-body strong")?.textContent !== "已是最新版本")
            throw Error("first check did not finish before the third click");
          clickTimes.push(performance.now());
          button.click();
        }
        return clickTimes;
      });
      assert.ok(burst[2] - burst[0] >= 500 && burst[1] - burst[0] < 500 && burst[2] - burst[1] < 500);
      await latest.waitFor();
      await page.waitForTimeout(650);
      assert.equal(checkCalls, 12);
      checkResult = undefined;
      await entry.click();
      await retry.waitFor();
      assert.equal(checkCalls, 13);
      checks.push("three clicks 280 ms apart with fast completion coalesce; a later click checks again");

      // Refreshing stale data must keep the failure. A subsequent successful
      // background check clears it, without starting the manual close timer.
      await click("刷新数据");
      await page.waitForTimeout(600);
      assert.ok(await retry.isVisible());
      update = { ...currentUpdate, checked_at: new Date(Date.parse(now) + 60000).toISOString() };
      await click("刷新数据");
      await latest.waitFor();
      assert.equal(await toast.getByRole("alert").count(), 0);
      assert.equal(await retry.count(), 0);
      await page.mouse.move(2, 2);
      await page.waitForTimeout(5300);
      assert.ok(await latest.isVisible());
      assert.equal(checkCalls, 13);
      checks.push("only newer background success clears a local failure and it never auto-closes the card");

      // Keep the dashboard snapshot idle. Only update status can reveal the
      // automatic download inside this ordinary check (no download argument).
      const beforeProgress = statusCalls;
      let finishAuto, releaseProgress;
      holdCheck = new Promise((resolve) => { finishAuto = resolve; });
      const lateProgress = new Promise((resolve) => { releaseProgress = resolve; });
      readProgress = async () => {
        if (statusCalls > beforeProgress + 1) await lateProgress;
        return progressAt(42);
      };
      checkResult = { ...prepared, checked_at: now };
      try {
        await entry.click();
        await expectProgress(42);
        await toast.locator(".update-mark .spin").waitFor();
        await toEnglish();
        await expectProgress(42, true);
        await toChinese();
        await shot("update-auto-download");
        for (let i = 0; i < 50 && statusCalls < beforeProgress + 2; i++)
          await page.waitForTimeout(100);
        assert.equal(statusCalls, beforeProgress + 2);
        finishAuto();
        await offer("0.4.0").waitFor();
      } finally {
        finishAuto();
        releaseProgress();
        holdCheck = readProgress = undefined;
      }
      await page.waitForTimeout(1100);
      assert.equal(checkCalls, 14);
      assert.equal(statusCalls, beforeProgress + 2);
      assert.ok(await offer("0.4.0").isVisible());
      assert.ok(await toast.getByRole("button", { name: "更新", exact: true }).isVisible());
      checks.push("normal check polls download progress, aborts late status and retains ready without more polling");

      update = progressAt(0);
      await page.reload();
      await expectProgress(0);
      update = progressAt(42);
      await expectProgress(42);
      await toEnglish();
      await expectProgress(42, true);
      await englishUpdate.getByRole("button", { name: "Minimize update window" }).click();
      await englishUpdate.waitFor({ state: "hidden" });
      update = { ...prepared, checked_at: now };
      await englishUpdate.getByRole("heading", { name: "Update available" }).waitFor();
      await toChinese();
      await offer("0.4.0").waitFor();
      assert.equal(checkCalls, 14);
      const settledPolls = statusCalls;
      await page.waitForTimeout(950);
      assert.equal(statusCalls, settledPolls);
      checks.push("background polling continues while minimized and stops at automatically restored ready card");

      update = currentUpdate;
      checkResult = undefined;
      await page.reload();
      await entry.click();
      await retry.waitFor();
      update = { ...prepared, state: "available", checked_at: new Date(Date.parse(now) + 1000).toISOString() };
      await click("刷新数据");
      await download.waitFor();
      assert.equal(await toast.getByRole("alert").count(), 0);
      checks.push("new background available without auto-download restores the primary download action");

      for (const result of [currentUpdate, { ...prepared, state: "available", checked_at: now }]) {
        update = idleUpdate;
        await page.reload();
        const failedResponse = page.waitForResponse((r) => r.status() === 503 && r.request().postData()?.includes('"check"'));
        let failChecking;
        holdCheck = new Promise((resolve) => { failChecking = resolve; });
        try {
          await entry.click();
          await toast.getByText("正在检查更新…", { exact: true }).waitFor();
          update = { ...idleUpdate, state: "checking", checked_at: now };
          const checkingRead = page.waitForResponse((r) =>
            r.request().method() === "POST" && r.request().postData()?.includes('"gateway"') && r.ok());
          await click("刷新数据");
          await (await checkingRead).finished();
          await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
        } finally {
          failChecking();
          holdCheck = undefined;
        }
        await (await failedResponse).finished();
        await page.waitForFunction(() => !document.querySelector(".topbar .spin"));
        update = result;
        await click("刷新数据");
        await (result.state === "idle" ? latest : download).waitFor();
        assert.equal(await retry.count(), 0);
        assert.equal(await toast.getByRole("alert").count(), 0);
        checks.push("same timestamp checking to " + result.state + " recovers after a failed check response");
      }

      // Leave the original HTTP check unresolved while either the short poll
      // or the dashboard wins. In the latter case a poll is still in flight.
      for (const dashboardFirst of [false, true]) {
        explicitDownload = dashboardFirst;
        const start = dashboardFirst ? { ...prepared, state: "available", checked_at: now } : currentUpdate;
        update = start;
        await page.reload();
        await checkEntry("v0.3.0");
        const before = checkCalls, applies = applyCalls;
        let finish, release, blocked = false, showProgress = false;
        holdCheck = new Promise((resolve) => { finish = resolve; });
        const late = new Promise((resolve) => { release = resolve; });
        let sampled = false;
        readProgress = async () => {
          if (!showProgress) return start;
          if (dashboardFirst && sampled) {
            blocked = true;
            await late;
            return progressAt(15);
          }
          sampled = true;
          return update;
        };
        try {
          const initial = statusCalls;
          await entry.click();
          if (dashboardFirst) await download.click();
          for (let i = 0; i < 60 && statusCalls === initial; i++) await page.waitForTimeout(100);
          assert.ok(statusCalls > initial, "no initial status poll");
          // Repeated pre-check idle/available data must not resolve this check.
          update = progressAt(42);
          showProgress = true;
          await expectProgress(42);
          await toast.getByRole("button", { name: "最小化更新窗口" }).click();
          await toast.waitFor({ state: "hidden" });
          if (dashboardFirst) {
            for (let i = 0; i < 60 && !blocked; i++) await page.waitForTimeout(100);
            assert.ok(blocked, "late sample is not in flight");
            // A stale dashboard snapshot can share this check's second.
            // The initial available offer is not the end of the download.
            update = start;
            const oldOffer = page.waitForResponse((r) => r.request().postData()?.includes('"gateway"'));
            await click("刷新数据");
            await (await oldOffer).finished();
            await page.evaluate(() => new Promise((resolve) => requestAnimationFrame(() => requestAnimationFrame(resolve))));
            await entry.click();
            await expectProgress(42);
            await toast.getByRole("button", { name: "最小化更新窗口" }).click();
            await toast.waitFor({ state: "hidden" });
          }
          update = { ...prepared, checked_at: now };
          if (dashboardFirst) await click("刷新数据");
          await offer("0.4.0").waitFor();
          await toast.getByRole("heading", { name: "可用更新" }).waitFor();
          const apply = toast.getByRole("button", { name: "更新", exact: true });
          assert.ok(await apply.isVisible());
          assert.ok(await apply.isDisabled(), "check must still own the write guard");
          const polls = statusCalls;
          release();
          await entry.click();
          await page.waitForTimeout(950);
          assert.equal(statusCalls, polls);
          assert.equal(checkCalls, before + 1);
          assert.equal(applyCalls, applies);
          assert.equal(await toast.getByRole("progressbar").count(), 0);
          const response = page.waitForResponse((r) => r.request().postData()?.includes('"check"'));
          finish(dashboardFirst ? progressAt(8) : start);
          await (await response).finished();
          await toast.locator("button.primary:enabled").waitFor();
          await page.waitForTimeout(550);
          assert.ok(await apply.isVisible());
          assert.ok(await offer("0.4.0").isVisible());
          assert.equal(statusCalls, polls);
          checks.push((dashboardFirst ? "dashboard" : "short poll") +
            " restores minimized ready before check returns and ignores delayed progress and check replies");
        } finally {
          release();
          finish();
          explicitDownload = false;
          holdCheck = readProgress = undefined;
        }
      }
      const initialOffer = { ...prepared, state: "available", checked_at: now };
      const checkingNow = { ...idleUpdate, state: "checking", checked_at: now };
      const downloadError = { ...prepared, state: "error", last_error: "download", checked_at: now };
      const afterReply = async (action) => {
        const response = await page.waitForResponse((r) => {
          const data = r.request().postData();
          return data?.includes('"update"') && data.includes('"' + action + '"');
        });
        await response.finished();
        await page.evaluate(() => new Promise((resolve) =>
          requestAnimationFrame(() => requestAnimationFrame(resolve))));
        return response.status();
      };
      // Keep the write outstanding so only the read paths can settle it.
      async function pendingCheck(explicit, verify) {
        update = explicit ? initialOffer : idleUpdate;
        await page.reload();
        await checkEntry("v0.3.0");
        explicitDownload = explicit;
        checkResult = undefined;
        const before = checkCalls;
        let finish;
        holdCheck = new Promise((resolve) => { finish = resolve; });
        readProgress = () => checkingNow;
        try {
          const checkingRead = afterReply("status");
          await entry.click();
          if (explicit) await download.click();
          assert.equal(await checkingRead, 200);
          await verify(async (reply) => {
            const received = afterReply("check");
            finish(reply);
            assert.equal(await received, reply ? 200 : 503);
          });
          assert.equal(checkCalls, before + 1);
        } finally {
          finish();
          explicitDownload = false;
          holdCheck = readProgress = undefined;
        }
      }

      await pendingCheck(true, async (finish) => {
        // checking(T) was just sampled. Deliver the initial dashboard offer
        // at exactly T before any downloading sample has been published.
        const old = page.waitForResponse((r) => r.request().postData()?.includes('"gateway"'));
        await click("刷新数据");
        await (await old).finished();
        const polls = statusCalls;
        readProgress = () => progressAt(42);
        await expectProgress(42);
        assert.ok(statusCalls > polls);
        update = { ...prepared, checked_at: now };
        await finish(update);
        await offer("0.4.0").waitFor();
        assert.ok(await toast.getByRole("button", { name: "更新", exact: true }).isEnabled());
      });
      checks.push("explicit download ignores a same-second dashboard offer between checking and downloading, then accepts ready");

      await pendingCheck(true, async (finish) => {
        const changed = { ...initialOffer, mode: "notify_only", upgrade_hint: upgradeCommand,
          checked_at: new Date(Date.parse(now) + 1000).toISOString() };
        readProgress = () => changed;
        assert.equal(await afterReply("status"), 200);
        await toast.getByRole("progressbar").waitFor();
        update = changed;
        await finish(changed);
        await toast.getByText(upgradeCommand, { exact: true }).waitFor();
      });
      await pendingCheck(false, async (finish) => {
        update = initialOffer;
        readProgress = () => update;
        await download.waitFor();
        assert.ok(await download.isDisabled());
        await finish(update);
        assert.ok(await download.isEnabled());
      });
      checks.push("explicit download accepts notify-only offer from the check reply only, ordinary checks can settle on available");

      update = downloadError;
      await page.reload();
      await checkEntry("v0.3.0");
      assert.equal(await toast.count(), 0, "an old background error must not open the card");
      for (const fromDashboard of [false, true]) {
        await pendingCheck(true, async (finish) => {
          readProgress = () => progressAt(42);
          await expectProgress(42);
          await toast.getByRole("button", { name: "最小化更新窗口" }).click();
          await toast.waitFor({ state: "hidden" });
          update = downloadError;
          if (fromDashboard) await click("刷新数据");
          else readProgress = () => update;
          await retry.waitFor();
          const alert = toast.getByRole("alert");
          const failure = await alert.innerText();
          assert.ok(failure.includes("更新检查失败"));
          assert.ok(await retry.isDisabled());
          const polls = statusCalls;
          await retry.evaluate((button) => button.click());
          await page.waitForTimeout(550);
          assert.equal(statusCalls, polls);
          await finish();
          assert.ok(await retry.isEnabled());
          assert.equal(await alert.innerText(), failure);
          assert.equal(await alert.count(), 1);
        });
        checks.push((fromDashboard ? "dashboard" : "poll") +
          " reveals minimized failure and protects retry until the original 503 without replacing the alert");
      }
      const t1 = new Date(Date.parse(now) + 1000).toISOString();
      const t2 = new Date(Date.parse(now) + 2000).toISOString();
      // The gateway captured a previous failure before this download began.
      // Hold both its successor and the first poll to isolate the check reply.
      {
        update = initialOffer;
        await page.reload();
        await checkEntry("v0.3.0");
        await entry.click();
        await download.waitFor();
        let captured, releaseOld, finish, releasePoll, releaseRefresh;
        const snapshot = new Promise((resolve) => { captured = resolve; });
        const old = new Promise((resolve) => { releaseOld = resolve; });
        const late = new Promise((resolve) => { releasePoll = resolve; });
        const refresh = new Promise((resolve) => { releaseRefresh = resolve; });
        holdCheck = new Promise((resolve) => { finish = resolve; });
        holdGateway = () => { captured(); return old; };
        explicitDownload = true;
        const polls = statusCalls, before = checkCalls;
        readProgress = async () => { await late; return progressAt(8); };
        try {
          update = { ...downloadError, checked_at: t1 };
          await click("刷新数据");
          await snapshot;
          holdGateway = () => refresh;
          update = progressAt(8);
          await download.click();
          await toast.getByRole("button", { name: "最小化更新窗口" }).click();
          await toast.waitFor({ state: "hidden" });
          for (let i = 0; i < 60 && statusCalls === polls; i++) await page.waitForTimeout(100);
          assert.equal(statusCalls, polls + 1);
          assert.equal(checkCalls, before + 1);
          releaseOld();
          await retry.waitFor();
          assert.ok(await retry.isDisabled());
          const alert = toast.getByRole("alert");
          assert.match(await alert.innerText(), /更新检查失败/);
          update = { ...prepared, checked_at: t2 };
          const response = afterReply("check");
          finish(update);
          assert.equal(await response, 200);
          const apply = toast.getByRole("button", { name: "更新", exact: true });
          assert.equal(await alert.count(), 0, "ready check reply must clear the stale dashboard failure");
          assert.ok(await offer("0.4.0").isVisible());
          assert.ok(await apply.isEnabled());
          releasePoll();
          await page.waitForTimeout(550);
          assert.equal(await alert.count(), 0);
          assert.equal(await toast.getByRole("progressbar").count(), 0);
          assert.ok(await apply.isEnabled());
          assert.equal(statusCalls, polls + 1);
          assert.equal(checkCalls, before + 1);
        } finally {
          releaseOld();
          releasePoll();
          releaseRefresh();
          finish();
          holdGateway = holdCheck = readProgress = undefined;
          explicitDownload = false;
        }
      }
      checks.push("stale gateway error before first poll reveals guarded retry, check ready clears it and late progress cannot regress");

      for (const newer of [false, true]) {
        await pendingCheck(false, async (finish) => {
          update = { ...prepared, checked_at: newer ? t2 : t1 };
          readProgress = () => update;
          await offer("0.4.0").waitFor();
          const reply = { ...currentUpdate, checked_at: t1 };
          let release;
          const held = new Promise((resolve) => { release = resolve; });
          holdGateway = () => held;
          try {
            if (!newer) update = reply;
            await finish(reply);
            if (newer) assert.ok(await offer("0.4.0").isVisible());
            else assert.ok(await latest.isVisible());
          } finally {
            release();
            holdGateway = undefined;
          }
        });
      }
      checks.push("check confirms latest on a timestamp tie but preserves a strictly newer ready result");

      update = currentUpdate;
      await page.reload();
      await checkEntry("v0.3.0");
      update = undefined;
      checks.push("container command only, manual check, download, single apply with disabled progress, health version gate, reload and rollback notice");

      await page.setViewportSize({ width: 390, height: 844 });
      assert.equal(await widthOK(page), 390);
      await shot("dashboard-mobile");
      await click("返回网关");
      await shot("navigation-mobile");
      const addButtons = page.getByRole("button", { name: "通过 Agent 添加", exact: true });
      assert.equal(await addButtons.count(), 2);
      const guide = page.getByRole("dialog", { name: "通过 Agent 添加" });
      await addButtons.first().click();
      await guide.waitFor();
      const guideText = await guide.innerText();
      await guide.getByRole("button", { name: "关闭", exact: true }).click();
      await addButtons.last().click();
      await guide.waitFor();
      assert.equal(await guide.innerText(), guideText);
      assert.equal(
        await page.getByRole("searchbox", { name: "搜索集成" }).count(),
        0,
      );
      assert.equal(
        await page.getByRole("button", { name: "复制口令" }).count(),
        3,
      );
      await ctx.grantPermissions(["clipboard-read", "clipboard-write"], {
        origin,
      });
      await page.getByRole("button", { name: "复制口令" }).first().click();
      assert.equal(
        await page.evaluate(() => navigator.clipboard.readText()),
        "帮我接入家里的智能设备",
      );
      async function checkLocalSetup(container) {
        assert.equal(await container.locator('input[type="radio"]').count(), 0);
        await container.getByText(/请在此网关所在的电脑上运行.*配置本机网关、接入和控制设备/).waitFor();
        await container.getByText(new URL(origin).host, { exact: true }).waitFor();
        await container.getByText(localCommand, { exact: true }).waitFor();
        const copy = container.getByRole("button", { name: "复制配置命令", exact: true });
        await copy.click();
        await container.locator(".local-mcp").getByText("已复制", { exact: true }).waitFor();
        assert.equal(await page.evaluate(() => navigator.clipboard.readText()), localCommand);
      }
      await shot("agent-guide");
      await checkLocalSetup(guide);
      await click("Agent / MCP 接入");
      await page.getByRole("heading", { name: "MCP 接入" }).waitFor();
      await checkLocalSetup(mcpPanel);
      checks.push("both sidebar buttons open the same guide; guide and MCP panel immediately copy the configurable local command");
      const authShots = path.join(evidenceBase, "r2-browser");
      const preview = {
        state: "pending",
        stage: "xiaomi_login",
        domain: "xiaomi_home",
        kind: "integration",
        revision: 1,
        language: "zh-Hans",
        cloud_server: "cn",
        regions: [
          { value: "cn", label: "中国大陆" },
          { value: "de", label: "欧洲" },
          { value: "us", label: "北美" },
        ],
      };
      const license = {
        repository: "XiaoMi/ha_xiaomi_home",
        commit: "19cb".repeat(10),
        license: "Upstream Xiaomi license",
        license_sha256: "1234".repeat(16),
        license_url: "https://example.invalid/LICENSE",
        license_text: "演示许可全文。<em>条款将以纯文本显示。</em>",
        noncommercial_notice:
          "This integration has non-commercial or personal-use restrictions. Review the original license.",
      };
      sessions.set("xiaomi-r2", { ...preview, license });
      const previousBootstrap = bootstrapCount;
      const previousBrand = brandAuth;
      await ctx.clearCookies();
      await page.evaluate(() =>
        localStorage.removeItem("seenzus-gateway.web.session-proof.v1"),
      );
      // The session request is authenticated. Delay proof visibility for the
      // icon until its first effect has run, then notify without remounting.
      await page.route(origin + "/api/web/session", async (route) => {
        await page.evaluate(() => {
          const get = Storage.prototype.getItem;
          Storage.prototype.getItem = function (key) {
            if (key === "seenzus-gateway.web.session-proof.v1") {
              window.iconWaited = true;
              return "null";
            }
            return get.call(this, key);
          };
          window.releaseProof = () => {
            Storage.prototype.getItem = get;
            window.addEventListener(
              "seenzus-gateway:session-changed",
              (event) => event.stopImmediatePropagation(),
              { once: true, capture: true },
            );
            window.dispatchEvent(new StorageEvent("storage", {
              storageArea: localStorage, key: "seenzus-gateway.web.session-proof.v1",
            }));
          };
        });
        await route.continue();
      }, { times: 1 });
      await page.goto(origin + "/auth/xiaomi-r2");
      await page.getByRole("heading", { name: "登录小米账号" }).waitFor();
      await page.waitForFunction(() => window.iconWaited);
      assert.equal(bootstrapCount, previousBootstrap + 1);
      assert.equal(brandAuth, previousBrand);
      await page.evaluate(() => window.releaseProof());
      await page.waitForFunction(() => {
        const img = document.querySelector(".auth-brand img");
        return img?.src.startsWith("blob:") && img.naturalWidth > 0;
      });
      assert.ok(brandAuth > previousBrand);
      await page.getByText(
        "此集成包含非商业或个人用途限制，安装前请审阅原始上游许可。",
        { exact: true },
      ).waitFor();
      assert.equal(await page.getByLabel("小米云地区").inputValue(), "cn");
      await page.getByText("小米官方上游许可协议", { exact: true }).click();
      await page.getByText(license.license_sha256, { exact: true }).waitFor();
      assert.equal(await page.locator(".license pre").textContent(), license.license_text);
      assert.equal(await page.locator(".license em").count(), 0);
      await page.getByText("小米官方上游许可协议", { exact: true }).click();
      await captureAuthMatrix(page, authShots, "login");
      assert.equal(
        await page
          .getByText(
            /integration_language|network_detect_config|oauth_redirect_url|cloud_server|eula/,
          )
          .count(),
        0,
      );
      await page.getByLabel("小米云地区").selectOption("de");
      // Observe the launch intent without making a provider network request.
      await page.evaluate(() => {
        window.open = (url) => {
          window.__attemptedProvider = new URL(url).origin;
          return null;
        };
      });
      await click("同意许可并前往小米登录");
      await page.getByText("首次接入，正在准备连接组件（约需 15–25 秒），请稍候…").waitFor();
      await page.getByRole("link", { name: "打开小米登录页" }).waitFor();
      await page.waitForFunction(() => !!window.__attemptedProvider);
      assert.equal(
        await page.evaluate(() => window.__attemptedProvider),
        "https://account.xiaomi.com",
      );
      const fallback = page.locator(".fallback-login");
      assert.equal(await fallback.evaluate(el => el.open), false);
      await page.getByText("完成小米账号登录后，这里会自动更新。").waitFor();
      await page.getByText("登录后新页面无法访问？", { exact: true }).click();
      await page
        .getByLabel("新页面的网址", { exact: true })
        .fill(callbackFixture);
      // Hold a stale automatic response across the user's submission.
      let release, started;
      const held = new Promise(resolve => { release = resolve; });
      const flying = new Promise(resolve => { started = resolve; });
      await page.route(origin + "/api/web/session", async route => {
        assert.equal(route.request().postDataJSON().input.action, "refresh");
        const stale = { ...sessions.get("xiaomi-r2"), stage: "failed", state: "failed" };
        started();
        await held;
        await route.fulfill({ json: { ok: true, data: stale } });
      }, { times: 1 });
      await flying;
      assert.ok(await page.getByRole("button", {name: "提交网址"}).isEnabled());
      const paste = page.waitForResponse(r => r.url().endsWith("/session") &&
        r.request().postDataJSON().input?.action === "paste");
      await click("提交网址");
      assert.equal((await (await paste).json()).data.callback_received, true);
      release();
      const spinner = page.getByText("正在验证小米授权并同步家庭列表，请稍候…");
      await page.waitForTimeout(350);
      assert.ok(await spinner.isVisible());
      assert.ok(await page.getByRole("button", { name: "正在验证授权…" }).isDisabled());
      await page.getByRole("heading", { name: "账号登录成功" }).waitFor({timeout: 2300});
      assert.ok(!(await spinner.isVisible()));
      assert.equal(await page.locator("form").count(), 0);
      await captureAuthMatrix(page, authShots, "handoff");
      assert.ok(brandAuth > 0);

      // Simulate clipboard events without putting callback data on the OS clipboard.
      let pasted = 0, leaked = false;
      const record = (request) => {
        if (request.url().endsWith("/session") && request.postDataJSON()?.input?.action === "paste")
          pasted++;
      };
      page.on("request", record);
      const watchConsole = msg => { if (msg.text().includes("opaque-fixture")) leaked = true; };
      page.on("console", watchConsole);
      const input = page.getByLabel("新页面的网址", { exact: true });
      const pasteEvent = value => input.evaluate((el, text) => {
        const clipboardData = new DataTransfer();
        clipboardData.setData("text/plain", text);
        const event = new ClipboardEvent("paste", { bubbles: true, cancelable: true, clipboardData });
        el.dispatchEvent(event);
        return event.defaultPrevented;
      }, value);
      const checkPrivate = async () => {
        assert.equal(await input.inputValue(), "");
        assert.ok(!(await page.content()).includes("opaque-fixture"));
        assert.ok(!page.url().includes("opaque-fixture"));
        assert.equal(leaked, false);
      };
      for (const id of ["xiaomi-manual", "xiaomi-input"]) {
        sessions.set(id, { ...preview });
        await page.goto(origin + "/auth/" + id);
        await page.getByLabel("小米云地区").selectOption("de");
        await page.evaluate(() => {
          window.__reads = 0;
          window.__launch = 0;
          window.open = () => { window.__launch++; return null; };
          Object.defineProperty(navigator, "clipboard", {
            value: { readText: async () => {
              window.__reads++;
              if (!window.__clipboard) throw new Error("opaque-fixture-denied");
              return window.__clipboard;
            } },
          });
        });
        await click("前往小米登录");
        await page.getByText("正在检查能否自动接收小米登录结果…").waitFor();
        const link = page.getByRole("link", { name: "打开小米登录页" });
        assert.equal(await link.count(), 0);
        const conflict = page.getByRole("alert").filter({ hasText: "授权回跳可能发送到其他设备" });
        await conflict.waitFor({ timeout: 2000 });
        assert.ok((await conflict.boundingBox()).y < (await link.boundingBox()).y);
        assert.equal(await fallback.evaluate(el => el.open), true);
        assert.equal(await input.getAttribute("type"), "password");
        await page.getByText(/Ctrl\+L.*⌘C/).waitFor();
        await page.getByText(/请勿将网址发给 Agent 或他人/).waitFor();
        assert.deepEqual(await page.evaluate(() => [window.__reads, window.__launch]), [0, 0]);
        if (id === "xiaomi-manual") {
          await click("粘贴并继续");
          await page.getByText(/浏览器未开放剪贴板权限/).waitFor();
          assert.ok(await input.evaluate(el => el === document.activeElement));
          await page.evaluate(() => { window.__clipboard = "opaque-fixture-invalid"; });
          await click("粘贴并继续");
          await page.getByText(/请复制小米登录后新页面的完整网址/).waitFor();
          await checkPrivate();
          for (const bad of [
            callbackFixture.replace(".local:", ".local.example:"),
            callbackFixture + "&code=extra", callbackFixture + "&state=extra",
            callbackFixture + "#fragment", callbackFixture + "x".repeat(4096),
            callbackFixture.replace("webhook/", "webhook/../"),
            callbackFixture.replace("&state=", "&unexpected="),
          ]) {
            assert.ok(await pasteEvent(bad));
            await checkPrivate();
          }
          assert.equal(pasted, 0);
          await page.evaluate(text => { window.__clipboard = text; }, callbackFixture);
          await click("粘贴并继续");
          assert.equal(await page.evaluate(() => window.__reads), 3);
        } else {
          assert.ok(await pasteEvent(callbackFixture));
          assert.equal(await page.evaluate(() => window.__reads), 0);
        }
        await spinner.waitFor();
        await checkPrivate();
        assert.ok(await pasteEvent(callbackFixture));
        await page.waitForTimeout(350);
        assert.ok(await spinner.isVisible());
        assert.ok(await input.isDisabled());
        assert.ok(await page.getByRole("button", { name: "粘贴并继续" }).isDisabled());
        await page.getByRole("heading", { name: "账号登录成功" }).waitFor({timeout: 2300});
        assert.equal(pasted, id === "xiaomi-manual" ? 1 : 2);
      }
      // A delayed permission prompt must not submit once the LAN relay has won.
      sessions.set("xiaomi-input", {
        ...preview, stage: "xiaomi", state: "waiting_user", callback_mode: "auto",
        authorization_url: "https://account.xiaomi.com/oauth2/authorize",
      });
      await page.goto(origin + "/auth/xiaomi-input");
      await page.getByText("登录后新页面无法访问？", { exact: true }).click();
      await page.evaluate(() => {
        Object.defineProperty(navigator, "clipboard", {
          value: { readText: () => new Promise(resolve => { window.__releasePaste = resolve; }) },
        });
      });
      await click("粘贴并继续");
      await page.route(origin + "/api/web/session", route => route.fulfill({
        json: { ok: true, data: { ...sessions.get("xiaomi-input"), callback_received: true } },
      }), { times: 1 });
      await click("检查授权状态");
      await spinner.waitFor();
      await page.evaluate(text => window.__releasePaste(text), callbackFixture);
      await checkPrivate();
      assert.ok(await input.isDisabled());
      assert.equal(pasted, 2);
      page.off("request", record);
      page.off("console", watchConsole);
      checks.push("Xiaomi auto collapsed; probing to manual conflict before launch; clipboard explicit only, denied focus and invalid private; click and paste each submit once with persistent verification");
      for (const [reason, message] of [
        ["already_in_progress", "该账号已有未完成的接入流程，请重新发起授权。"],
        ["already_configured", "该账号已接入当前网关，无需重复添加。"],
        ["unsafe-example", "请回到发起应用，重新开始授权。"],
      ]) {
        sessions.set("failure", { ...preview, stage:"failed", state:"failed",
          reason, title:"unsafe-example", description:"unsafe-example", error:"unsafe-example" });
        await page.goto(origin + "/auth/failure");
        await page.getByText(message).waitFor();
        assert.ok(!(await page.locator("body").innerText()).includes("unsafe-example"));
      }
      sessions.set("installed", {
        ...preview,
        language: "en",
        cloud_server: "us",
      });
      await page.goto(origin + "/auth/installed");
      await page
        .getByRole("button", { name: "前往小米登录", exact: true })
        .waitFor();
      assert.equal(await page.getByLabel("小米云地区").inputValue(), "us");
      await toEnglish();
      assert.equal(await page.getByLabel("Xiaomi cloud region").inputValue(), "us");
      await toChinese();
      sessions.set("choices", {
        state: "waiting_user",
        kind: "integration",
        stage: "form",
        domain: "demo_local",
        revision: 1,
        title: "选择要连接的房间",
        description: "选择本次授权可访问的空间。",
        fields: [
          {
            name: "rooms",
            label: "房间",
            multiple: true,
            required: true,
            type: "select",
            default: ["living"],
            options: [
              { value: "living", label: "起居室" },
              { value: "study", label: "书房" },
              { value: "kitchen", label: "厨房" },
            ],
          },
        ],
      });
      await page.goto(origin + "/auth/choices");
      await page.getByRole("checkbox", { name: "起居室" }).waitFor();
      assert.equal(
        await page.getByRole("checkbox", { name: "起居室" }).isChecked(),
        true,
      );
      await captureAuthMatrix(page, authShots, "multiselect");
      const study = page.getByRole("checkbox", { name: "书房" });
      await study.check();
      await toEnglish();
      await page.getByRole("heading", { name: "选择要连接的房间" }).waitFor();
      await page.getByRole("button", { name: "Submit and continue" }).waitFor();
      assert.ok(await study.isChecked());
      await toChinese();
      assert.ok(await study.isChecked());
      await study.uncheck();
      const living = page.getByRole("checkbox", { name: "起居室" });
      await living.uncheck();
      await page.locator(".auth-card form .primary").click();
      const validity = () => living.evaluate((el) => el.validationMessage);
      assert.equal(await validity(), "请至少选择一项。");
      await toEnglish();
      assert.equal(await validity(), "Select at least one option.");
      await toChinese();
      assert.equal(await validity(), "请至少选择一项。");
      await living.check();
      assert.equal(await validity(), "");
      checks.push("required multiselect refreshes live validity in both languages");
      sessions.get("choices").title = "设置 <script>示例</script>";
      sessions.get("choices").error = "检查 <b>填写内容</b>。";
      await page.reload();
      await page
        .getByRole("heading", { name: "设置 <script>示例</script>" })
        .waitFor();
      assert.equal(await page.locator(".auth-card h1 script").count(), 0);
      await page
        .getByRole("alert")
        .getByText("检查 <b>填写内容</b>。", { exact: true })
        .waitFor();
      assert.equal(await page.getByRole("alert").locator("b").count(), 0);
      const cb = await page.goto(origin + "/fixture-callback");
      assert.equal(cb.headers()["referrer-policy"], "no-referrer");
      await page.getByRole("heading", { name: "已收到小米登录结果" }).waitFor();
      assert.equal(await page.title(), "已收到小米登录结果 · seenzus-gateway");
      await page.getByText("网关正在核验登录并读取家庭列表，请回到原授权页或 Agent 查看最终结果。").waitFor();
      assert.equal(await page.locator("script,a,form,input,img").count(), 0);
      await captureAuthMatrix(page, authShots, "callback");
      checks.push(
        "single Xiaomi login and pinned license, region/language selection, authenticated brand icon; provider launch, password fallback, immediate Agent handoff, escaped translations and actual callback receipt HTML in four visual combinations",
      );
      sessions.set("next", {
        state: "pending",
        stage: "start",
        kind: "integration",
        domain: "xiaomi_home",
        revision: 1,
      });
      await page.goto(origin + "/auth/next");
      await page.getByRole("heading", { name: "开始授权" }).waitFor();
      await page.locator(".gate-card .primary").click();
      await page.getByRole("heading", { name: "安装协议" }).waitFor();
      await page.getByText("安装前请审阅原始上游许可条款。").waitFor();
      await page.getByText("Fixture upstream", { exact: true }).click();
      await page
        .getByText("Local test license text.", { exact: true })
        .waitFor();
      assert.equal(
        await page
          .getByRole("link", { name: "查看上游许可" })
          .getAttribute("rel"),
        "noreferrer noopener",
      );
      await click("接受许可并继续");
      await page.getByLabel("主机", { exact: true }).fill("studio.local");
      await page.getByRole("checkbox", { name: "城中公寓" }).check();
      await page.getByRole("checkbox", { name: "工作室", exact: true }).check();
      assert.equal(await page.locator("select[multiple]").count(), 0);
      await click("提交并继续");
      await page.getByRole("heading", { name: "授权已完成" }).waitFor();
      assert.equal(
        await page.locator(".result-line strong").textContent(),
        "0",
      );
      sessions.get("next").summary.device_count = 2;
      assert.equal(await page.locator("a.primary[href='/']").count(), 0);
      await page.locator(".result-line strong", { hasText: "2" }).waitFor();
      await captureAuthMatrix(page, authShots, "completed");
      await page.evaluate(() => {
        window.close = () => {};
      });
      await click("关闭此页面");
      await page.getByText("请直接关闭此标签页。", { exact: true }).waitFor();
      await page.waitForTimeout(8300);
      const settled = completedReads;
      assert.ok(settled >= 1 && settled <= 8);
      await page.waitForTimeout(1200);
      assert.equal(completedReads, settled);
      checks.push(
        "completed authorization refreshes the device count without replaying the form",
      );
      checks.push(
        "mobile navigation, Agent copy guide and guided authorization, pinned license consent, focused multi-select authorization form",
      );
      await page.goto(origin);
      await click("返回网关");
      await page.getByRole("button", { name: /工作室.*mqtt/ }).click();
      await toEnglish();
      await click("Reauthorize");
      await page.getByRole("heading", { name: "Start authorization" }).waitFor();
      assert.deepEqual(reauthLanguages, ["en"]);
      await page.locator(".gate-card .primary").click();
      const hostField = page.getByLabel("主机", { exact: true });
      await hostField.waitFor();
      await hostField.fill("fixture-host");
      await page.getByRole("button", { name: "Submit and continue" }).waitFor();
      await shot("auth-form-en");
      await toChinese();
      assert.equal(await hostField.inputValue(), "fixture-host");
      await page.getByRole("button", { name: "提交并继续" }).waitFor();
      await page.goto(origin);
      await click("返回网关");
      await page.getByRole("button", { name: /工作室.*mqtt/ }).click();
      await click("重新授权");
      await page.getByRole("heading", { name: "开始授权" }).waitFor();
      assert.deepEqual(reauthLanguages, ["en", "zh-Hans"]);
      checks.push("Reauthorization sends en and zh-Hans; provider labels and user input survive shell language changes");
      checks.push("reauth sends selected account ID and domain");
      for (const id of ["pick-cn", "pick-global"]) {
        sessions.set(id, { state: "pending", stage: "connector", kind: "connector", revision: 1 });
        await page.goto(origin + "/auth/" + id);
        const card = page.locator(".gate-card");
        const select = card.getByRole("combobox");
        await select.waitFor();
        await productionOnly(card);
        assert.deepEqual(await select.locator("option").allTextContents(), [
          "国内正式 · app.seenzus.cn", "境外正式 · seenzus.ai",
        ]);
        assert.equal(await select.inputValue(), "app.seenzus.cn");
        assert.equal(await card.locator('input[type="password"]').count(), 0);
        await card.getByText("查看同步范围", { exact: true }).waitFor();
        assert.equal(await card.getByRole("link", { name: "暂不连接" }).getAttribute("href"), "/");
        if (id === "pick-global") await select.selectOption("seenzus.ai");
        await toEnglish();
        await productionOnly(card);
        assert.deepEqual(await select.locator("option").allTextContents(), [
          "China · app.seenzus.cn", "Global · seenzus.ai",
        ]);
        assert.equal(await select.inputValue(), id === "pick-cn" ? "app.seenzus.cn" : "seenzus.ai");
        await click("Confirm connection");
        await page.getByRole("heading", { name: "Complete pairing" }).waitFor();
        await toChinese();
      }
      checks.push("connector authorization offers exactly two production hosts in zh/en, submits each preset without manual credentials");
      sessions.set("pair", {
        state: "pending",
        stage: "pairing",
        kind: "connector",
        revision: 1,
        authorization_url: "https://example.org/authorize",
      });
      await page.goto(origin + "/auth/pair");
      await page.getByRole("img", { name: "配对授权二维码" }).waitFor();
      assert.equal(await widthOK(page), 390);
      await shot("auth-mobile");
      const other = await ctx.newPage();
      await other.goto(origin + "/auth/pair");
      await other.getByRole("heading", { name: "完成配对" }).waitFor();
      const phone = await ctx
        .browser()
        .newContext({ locale: "en-US", viewport: { width: 390, height: 844 } });
      try {
        await monitor(phone);
        const mobile = await phone.newPage();
        await phone.route("**/*", (r) => {
          if (new URL(r.request().url()).origin === origin) return r.continue();
          foreign.push(r.request().resourceType());
          return r.abort();
        });
        const callback = origin + "/auth/pair?code=fixture-code&state=";
        await mobile.goto(callback + "wrong");
        await mobile.getByRole("alert").waitFor();
        assert.equal(exchanges, 0);
        assert.equal(new URL(mobile.url()).search, "");
        await mobile.goto(origin + "/auth/pair");
        await mobile.getByRole("alert").waitFor();
        await mobile.goto(callback + pairingState);
        await mobile.getByRole("heading", { name: "Authorization complete" }).waitFor();
        assert.equal(exchanges, 1);
        assert.equal(new URL(mobile.url()).search, "");
        await mobile.goto(callback + pairingState);
        await mobile.getByRole("alert").waitFor();
        assert.equal(exchanges, 1);
      } finally {
        await phone.close();
      }
      await page.bringToFront();
      await page.getByRole("heading", { name: "授权已完成" }).waitFor();
      assert.equal(exchanges, 1);
      assert.equal(new URL(page.url()).search, "");
      checks.push(
        "two independent admin browser contexts: desktop QR, mobile callback, wrong state and replay denied, no transferred view, desktop observes completion",
      );
      // Switch the shared session to read-only, then sign out across both tabs.
      await page.goto(origin + "/#ticket=" + "0".repeat(64));
      await page.getByText("登录链接已失效", { exact: false }).waitFor();
      await login(ro);
      await other.getByRole("heading", { name: "需要管理员授权" }).waitFor();
      await other.getByRole("button", { name: "切换到英文" }).click();
      await other.getByRole("heading", { name: "Administrator access required" }).waitFor();
      await language("en");
      await toChinese();
      await language("zh", other);
      await logout.click();
      await other.getByRole("heading", { name: "登录网关" }).waitFor();
      await other.close();
      assert.equal(
        await page.evaluate(
          () =>
            Object.keys(localStorage).filter((k) => k !== "seenzus-gateway.theme" && k !== "seenzus-gateway.lang").length,
        ),
        0,
      );
      checks.push(
        "origin-scoped proof survives reload and a new authorization tab; logout clears both tabs",
      );
      update = { ...prepared };
      await login(ro);
      await offer("0.4.0").waitFor();
      assert.equal(await toast.getByRole("button", {name: "更新", exact: true}).count(), 0);
      assert.equal(await page.getByRole("button", {name: /软件更新/}).count(), 0);
      assert.equal(await footer.locator("button, a, [role=button]").count(), 0);
      assert.doesNotMatch(await topbar.textContent(), /v?\d+\.\d+\.\d+/);
      assert.ok(await logout.isVisible());
      await shot("update-readonly");
      await click("关闭更新提示");
      await toast.waitFor({state:"hidden"});
      assert.equal(dismissCalls, 1);
      assert.equal(applyCalls, 1);
      await click("返回网关");
      const staticVersion = footer.locator("span.update-version");
      await staticVersion.waitFor();
      assert.equal(await staticVersion.innerText(), "v0.3.0");
      assert.equal(await staticVersion.evaluate(el => el.tabIndex), -1);
      await staticVersion.scrollIntoViewIfNeeded();
      await shot("version-readonly-mobile");
      await page.setViewportSize({ width: 1376, height: 900 });
      assert.ok(await staticVersion.isVisible());
      assert.equal(await entry.count(), 0);
      await shot("version-readonly-desktop");
      await page.setViewportSize({ width: 390, height: 844 });
      update = undefined;
      checks.push("read-only static sidebar version and update notice without admin controls or server dismissal");
      const switches = page.getByRole("switch");
      await switches.first().waitFor();
      assert.equal(await switches.first().isDisabled(), true);
      assert.equal(
        await page
          .getByRole("button", { name: "通过 Agent 添加", exact: true })
          .count(),
        0,
      );
      await page.goto(origin + "/auth/pair");
      await page.getByRole("heading", { name: "需要管理员授权" }).waitFor();
      checks.push("read-only dashboard and auth guard");
      const beforeLogout = await page.evaluate(() => [
        Object.keys(localStorage).filter((k) => k !== "seenzus-gateway.theme" && k !== "seenzus-gateway.lang").length,
        sessionStorage.length,
      ]);
      assert.deepEqual(beforeLogout, [1, 0]);
      await click("切换账号");
      await page.getByRole("heading", { name: "登录网关" }).waitFor();
      assert.equal(faults.length, 0);
      assert.equal(violations.length, 0);
      assert.equal(foreign.length, 0);
      const storage = await page.evaluate(() => [
        Object.keys(localStorage).filter((k) => k !== "seenzus-gateway.theme" && k !== "seenzus-gateway.lang").length,
        sessionStorage.length,
      ]);
      assert.deepEqual(storage, [0, 0]);
      const result = {
        passed: true,
        source:
          "local deterministic web API fixture and actual production bundle",
        chromium: ctx.browser()?.version(),
        desktop: 1376,
        mobile: 390,
        page_errors: 0,
        csp_violations: 0,
        foreign_requests: 0,
        active_origin_proof_records: 1,
        credential_storage_keys_after_logout: 0,
        session_storage_keys: 0,
        checks,
      };
      await writeFile(
        path.join(out, "report.json"),
        JSON.stringify(result, null, 2),
      );
      await saveAuthEvidence(
        authShots,
        ["login", "callback", "completed", "multiselect", "handoff"],
        result,
      );
      console.log(JSON.stringify(result));
    },
  );
} finally {
  await Promise.all([server, remote].map((s) => new Promise((resolve) => s.close(resolve))));
}
