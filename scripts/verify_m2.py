"""Verify the embedded gateway, both MCP transports and human-only authorization.
Run from the repository with the M1 Docker images and Python paho-mqtt 2.x.
All identities, discovery records, paths and published messages belong to this run.
"""
import argparse
import contextlib
import http.cookiejar
import json
import os
import queue
import threading
from pathlib import Path
import re
import secrets
import shutil
import subprocess
from urllib.error import HTTPError
from urllib.request import HTTPCookieProcessor, ProxyHandler, Request, build_opener

import verify_m1 as fixture

check = fixture.check
OUTPUT = fixture.ROOT / "output" / "m2"
TOOLS = {"seenzus_gateway_" + s for s in ("get_status", "search_integrations", "list_devices", "get_device",
         "get_device_history", "control_device", "connect_integration", "set_service", "configure_connector")}
VERSION = "2025-11-25"


def frame(method, params=None, number=1):
    return {"jsonrpc": "2.0", "id": number, "method": method, "params": params or {}}


class Run(fixture.Run):
    def __init__(self, args):
        super().__init__(args)
        self.origin = f"http://127.0.0.1:{self.control}"
        self.browser = build_opener(ProxyHandler({}), HTTPCookieProcessor(http.cookiejar.CookieJar()))
        self.web_proof = None
        self.public = build_opener(ProxyHandler({}))

    def request(self, path, data=None, token=None, browser=False, status=200, origin=None, extra=None):
        headers = {"Accept": "application/json, text/event-stream"}
        if extra:
            headers.update(extra)
        payload = None if data is None else json.dumps(data).encode()
        if payload is not None:
            headers["Content-Type"] = "application/json"
        if browser:
            headers.update({"Origin": origin or self.origin, "X-seenzus-gateway-Web": "1"})
        if token:
            headers["Authorization"] = "Bearer " + token
        req = Request(self.origin + path, data=payload, headers=headers)
        opener = self.browser if browser else self.public
        # An early denial can race urllib's body write on a closing Windows
        # socket. Retry only negative probes; require the actual HTTP status.
        attempts = 3 if status in (401, 403) else 1
        for attempt in range(attempts):
            try:
                response = opener.open(req, timeout=180)
                break
            except HTTPError as exc:
                response = exc
                break
            except (ConnectionAbortedError, ConnectionResetError):
                if attempt + 1 == attempts:
                    raise
        with response:
            self.receipt = response.headers.get("Mcp-Session-Id")
            raw = response.read(4 << 20)
            if response.status != status:
                # Report a fixed route and machine error code, never credentials or callback data.
                route = "/auth/session" if path.startswith("/auth/") else path.split("?", 1)[0]
                code = None
                try:
                    detail = json.loads(raw)
                    if isinstance(detail, dict) and isinstance(detail.get("error"), dict):
                        code = detail["error"].get("code")
                except (ValueError, UnicodeError):
                    pass
                label = code if isinstance(code, str) and re.fullmatch("[a-z_]{1,48}", code) else "unknown"
                raise fixture.Failure(f"{route} returned HTTP {response.status} ({label}), expected {status}")
            if path == "/mcp":
                check(not any(s in raw for s in self.secret), "MCP reply exposed a credential")
            return raw

    def web(self, route, body, status=200, origin=None):
        headers = {"X-seenzus-gateway-Session-Proof": self.web_proof} if self.web_proof else {}
        data = json.loads(self.request("/api/web/" + route, body, browser=True, status=status,
                                       origin=origin, extra=headers)).get("data")
        if route in ("login", "local-bootstrap", "ticket-login") and status == 200:
            self.web_proof = data.pop("proof")
            self.secret.add(self.web_proof.encode())
            check(len(self.web_proof) == 64 and "proof_expires_at" in data, "browser proof missing")
            # The jar contains the new operator cookie but this request omits the independent proof.
            self.request("/api/web/me", {}, browser=True, status=401)
        if route == "logout" and status == 200:
            self.web_proof = None
        return data

    def rpc(self, token, request):
        if "id" not in request:
            self.request("/mcp", request, token=token, status=202)
            return None
        return json.loads(self.request("/mcp", request, token=token, extra={"MCP-Protocol-Version": VERSION}))

    @contextlib.contextmanager
    def stdio(self, *opts):
        with subprocess.Popen([self.bin, "mcp", "serve", *opts], cwd=fixture.ROOT, env=self.env,
                              stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.PIPE) as proc:
            frames = queue.Queue()
            def collect():
                for line in proc.stdout:
                    frames.put(line)
                frames.put(b"")
            reader = threading.Thread(target=collect, daemon=True)
            reader.start()
            def call(message):
                proc.stdin.write(json.dumps(message).encode() + b"\n")
                proc.stdin.flush()
                if "id" not in message:
                    return None
                try:
                    line = frames.get(timeout=120)
                except queue.Empty:
                    raise fixture.Failure("stdio response timed out") from None
                check(line and not any(s in line for s in self.secret), "invalid or sensitive stdio frame")
                reply = json.loads(line)
                check(reply["jsonrpc"] == "2.0" and reply["id"] == message["id"], "stdio response mismatch")
                return reply
            try:
                yield call
            finally:
                proc.stdin.close()
                try:
                    proc.wait(timeout=15)
                except subprocess.TimeoutExpired:
                    proc.kill()
                    proc.wait()
                    raise fixture.Failure("stdio server failed to exit on EOF")
                reader.join(3)
                tail = b"".join(frames.queue)
                err = proc.stderr.read()
                check(proc.returncode == 0 and not tail and not any(s in err for s in self.secret),
                      "stdio exit or stream separation failed")

    def initialize(self, rpc):
        msg = rpc(frame("initialize", {"protocolVersion": VERSION, "capabilities": {},
                                      "clientInfo": {"name": "seenzus-gateway-e2e", "version": "1"}}))
        check(msg["result"]["protocolVersion"] == VERSION, "MCP negotiation failed")
        rpc({"jsonrpc":"2.0", "method":"notifications/initialized"})
        rows = rpc(frame("tools/list"))["result"]["tools"]
        check({v["name"] for v in rows} == TOOLS and len(rows) == 9, "unexpected MCP tools")
        check(sum(v["annotations"]["readOnlyHint"] for v in rows) == 5 and
              all({"readOnlyHint", "destructiveHint", "idempotentHint"} <= v["annotations"].keys() for v in rows),
              "incorrect tool annotations")

    def tool(self, rpc, name, args=None, error=False):
        out = rpc(frame("tools/call", {"name": "seenzus_gateway_" + name, "arguments": args or {}}))["result"]
        problem=out.get("structuredContent",{}).get("error",{}).get("code","unknown")
        safe_code=problem if isinstance(problem,str) and re.fullmatch("[a-z_]{1,48}",problem) else "unknown"
        check(out.get("isError", False) == error, "unexpected tool result for " + name + ": " + safe_code)
        return out["structuredContent"]

    def offer_deferred(self):
        # The adapter stays in the product behind a local operator setting.
        path = self.home / "config.json"
        settings = json.loads(path.read_text("utf-8"))
        settings["offer_deferred_integrations"] = True
        path.write_text(json.dumps(settings), encoding="utf-8")

    def prepare_oauth_fixture(self):
        # Initialize the empty seenzus-gateway home before populating its private engine mount.
        self.env["LC_ALL"] = "zh_CN.UTF-8"
        self.env["SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND"] = "loopback"
        self.cli("target", "list")
        self.offer_deferred()
        source = fixture.ROOT / "scripts" / "fixtures" / "m2-oauth"
        engine = self.home / "engine"
        shutil.copytree(source, engine / "custom_components" / "xiaomi_home")
        self.oauth_fixture = {key: secrets.token_hex(20) for key in ("webhook", "code", "state")}
        (engine / ".seenzus-gateway-test-oauth.json").write_text(
            json.dumps(dict(self.oauth_fixture, r2=True, next_step="homes_select")), encoding="utf-8")
        self.secret.update(value.encode() for value in self.oauth_fixture.values())
        # Exercise the supported unavailable-Avahi fallback on hosts with an
        # active system publisher as well. Only this test daemon inherits PATH.
        shims = self.work / "no-mdns"
        shims.mkdir()
        for name in ("avahi-publish-address", "avahi-resolve-host-name"):
            path = shims / (name + (".cmd" if os.name == "nt" else ""))
            path.write_text("@exit /b 1\n" if os.name == "nt" else "#!/bin/sh\nexit 1\n", encoding="ascii")
            path.chmod(0o700)
        self.env["PATH"] = str(shims) + os.pathsep + self.env["PATH"]

    def xiaomi_authorization(self):
        self.begin("xiaomi_mcp_browser_engine_callback")
        with self.stdio() as agent:
            self.initialize(agent)
            ticket = self.tool(agent, "connect_integration", {"domain": "xiaomi_home"})
            sid = ticket["session_id"]
            check(ticket["status"] == "action_required"
                  and ticket["auth_url"] == self.origin + "/auth/" + sid, "invalid Xiaomi handoff")
            browser_input = dict(self.oauth_fixture, auth_url=ticket["auth_url"], callback_mode="paste")
            result = self.proc(["node", "scripts/fixtures/m2-oauth-browser.mjs",
                                str(self.work / "browser-xiaomi")], json.dumps(browser_input).encode(), timeout=120)
            phase = result.stdout.decode("ascii", errors="ignore").strip()
            stages = {"login", "start", "locate_callback_link", "submit_callback", "confirm_entry", "complete"}
            check(result.returncode == 0 and phase == "complete",
                  "Xiaomi authorization page failed at " + (phase if phase in stages else "browser_start"))
            status = self.tool(agent, "connect_integration", {"operation":"status", "session_id":sid})
            check(status.get("status") == "input_required" and status.get("step_id") == "homes_select",
                  "Xiaomi did not hand its household choices back to the Agent")
            field = status["fields"][0]
            status = self.tool(agent, "connect_integration", {"operation":"submit","session_id":sid,
                "step_id":status["step_id"],"revision":status["revision"],
                "data":{"home_infos":[field["options"][0]["value"]]}})
            entry = status.get("summary", {}).get("entry_id")
            check(status["state"] == "completed" and status["session_id"] == sid and entry,
                  "the same MCP session did not observe the completed callback")
            check(any(r["entry_id"] == entry and r["domain"] == "xiaomi_home" and r["state"] == "loaded"
                      for r in self.engine_api("config/config_entries/entry")),
                  "callback did not create a loaded entry in the real engine")
        self.record(transport="stdio", same_agent_process=True, engine="real container",
                    provider="independently authored local fixture", browser="Chromium",
                    oauth_progress_recognized=True, browser_paste=True, real_webhook_received=True,
                    loaded_entry_confirmed=True, public_state="completed", upstream_cloud=False)

    def xiaomi_without_browser(self, rpc):
        self.begin("xiaomi_public_poll_without_browser")
        values = {key: secrets.token_hex(20) for key in ("webhook", "code", "state")}
        self.secret.update(value.encode() for value in values.values())
        (self.home / "engine" / ".seenzus-gateway-test-oauth.json").write_text(
            json.dumps(dict(values, next_step="finish")), encoding="utf-8")
        ticket = self.tool(rpc, "connect_integration", {"domain": "xiaomi_home"})
        sid = ticket["session_id"]
        view = self.web("session", {"action": "view", "session_id": sid})
        started = self.web("session", {"action": "submit", "session_id": sid,
                           "input": {"action": "login", "revision": view["revision"],"data":{"cloud_server":"cn"}}})
        check(started["stage"] == "xiaomi", "fixture did not reach Xiaomi OAuth")
        # Deliver the synthetic provider's result directly to the isolated engine.
        # No browser/API session action follows. A separate socket test covers
        # the LAN listener delivering this same webhook and waking the manager.
        endpoint = (f"http://127.0.0.1:{self.engine}/api/webhook/{values['webhook']}"
                    f"?code={values['code']}&state={values['state']}")
        with self.public.open(endpoint, timeout=10) as res:
            check(res.status == 200, "isolated OAuth webhook failed")

        def completed():
            result = self.tool(rpc, "connect_integration", {"operation": "status", "session_id": sid})
            check(result["state"] not in ("expired", "failed"), "OAuth session stopped before completion")
            return result.get("summary") if result["state"] == "completed" else None

        summary = fixture.until(completed, "OAuth polling did not complete without the browser", seconds=30)
        check(any(row["entry_id"] == summary.get("entry_id") and row["domain"] == "xiaomi_home"
                  and row["title"] == "seenzus-gateway background callback fixture" and row["state"] == "loaded"
                  for row in self.engine_api("config/config_entries/entry")), "wrong OAuth entry completed")
        self.record(public_state="completed", new_loaded_entry=True, browser_refreshes=0,
                    upstream_cloud=False, engine="real container", delivery="isolated engine webhook")

    def gateway(self):
        self.begin("embedded_gateway_and_operator_login")
        self.prepare_oauth_fixture()
        self.pid = self.cli("up")["pid"]
        self.await_pool()
        self.operator = self.private("daemon")["admin"]
        html = self.request("/").decode()
        assets = re.findall(r'(?:src|href)="(/assets/[^"]+)"', html)
        check(assets and all(len(self.request(path)) > 0 for path in assets), "embedded assets missing")
        self.web("me", {}, status=401)
        self.web("login", {"token": self.operator}, status=403, origin="http://invalid.test")
        check(self.web("login", {"token": self.operator})["scope"] == "admin", "operator login failed")
        self.record(assets=len(assets), manual_operator_login=True, cross_origin_denied=True,
                    embedded_without_dev_server=True)

    def tokens(self):
        self.begin("operator_issued_external_tokens")
        self.admin = self.web("tokens", {"action": "issue", "scope": "admin", "name": "fixture admin"})
        self.reader = self.web("tokens", {"action": "issue", "scope": "read_only", "name": "fixture reader"})
        self.secret.update(t["token"].encode() for t in (self.admin, self.reader))
        rows = self.web("tokens", {"action": "list"})
        check(len(rows) == 2 and all("token" not in row and "digest" not in row for row in rows), "token listing leak")
        self.request("/mcp", frame("tools/list"), status=401)
        self.web("login", {"token": self.admin["token"]}, status=401)
        readonly = lambda message: self.rpc(self.reader["token"], message)
        self.initialize(readonly)
        check(self.tool(readonly, "set_service", {"id":"mosquitto","enabled":True}, error=True)["error"]["code"]
              == "read_only", "external read-only token could write")
        with self.stdio("--read-only") as cli:
            self.initialize(cli)
            self.tool(cli,"set_service",{"id":"mosquitto","enabled":True},error=True)
        self.record(named=2, hash_only_listing=True, readonly_denied_both_transports=True)

    def inventory(self):
        rpc = lambda message: self.rpc(self.admin["token"], message)
        self.begin("mcp_enabled_live_mqtt_companion")
        self.tool(rpc, "set_service", {"id":"mosquitto","enabled":True})
        with self.stdio() as cli:
            self.initialize(cli)
            self.tool(cli, "set_service", {"id": "mosquitto", "enabled": True})
        self.record(enabled=True, verified_transports=["http", "stdio"])
        # The M1 fixture verifies that repeating activation reuses the live entry.
        self.devices()
        self.begin("both_transports_with_live_device_readback")
        with self.stdio() as cli:
            for send, service, wire in ((cli, "turn_on", "ON"), (rpc, "turn_off", "OFF")):
                self.initialize(send)
                self.tool(send,"get_status",{"section":"services"})
                for domain, companion in (("mqtt", "mosquitto"), ("matter", "matter-server")):
                    items = self.tool(send, "search_integrations", {"query": domain, "limit": 1})["items"]
                    check(len(items) == 1 and items[0]["domain"] == domain and
                          items[0].get("companion_services") == [companion], "missing companion service hint")
                ds=self.tool(send,"list_devices")["items"]
                check(len(ds)==2 and {v["name"] for v in ds}=={"M1 Relay","M1 Environment"},"non-fixture device in pool")
                d=self.tool(send,"get_device",{"id":next(v["id"] for v in ds if v["name"]=="M1 Relay")})
                check(d["entities"][0]["id"]==self.relay_id,"device registry mismatch")
                self.tool(send,"configure_connector",{"action":"status"})
                self.tool(send,"connect_integration",{"domain":"mqtt","operation":"connect"})
                before=len(self.commands)
                args={"id":self.relay_id,"service":"switch."+service}
                check(self.tool(send,"control_device",dict(args,dry_run=True))["dry_run"] and len(self.commands)==before,
                      "dry run dispatched a command")
                check(self.tool(send,"control_device",args)["confirmed"] and self.commands[before:]==[wire],"live readback mismatch")
                fixture.until(lambda:self.tool(send,"get_device_history",{"id":self.temp_id})["statistics"],
                              "recorder returned no measurements")
        self.record(transport_count=2,registered=9,readonly_tools=5,devices=2,services_verified=True,
                    dry_run_no_commands=True,confirmed_commands=2,real_history=True)
        return rpc

    def integration_form(self,rpc):
        self.begin("local_integration_config_flow")
        ticket=self.tool(rpc,"connect_integration",{"domain":"tod"})
        sid=ticket["session_id"]
        view=self.web("session",{"action":"view","session_id":sid})
        def submit(action,rev,data):
            return self.web("session",{"action":"submit","session_id":sid,
                    "input":{"action":action,"revision":rev,"data":data}})
        if view["stage"]=="start":
            view=submit("start",view["revision"],{})
        check(view["stage"]=="form","real config flow did not present a browser form")
        fields=[field["name"] for field in view["fields"]]
        values={key:("seenzus-gateway interval fixture" if key=="name" else "18:00:00" if "after" in key else "23:00:00")
                for key in fields}
        result=submit("submit",view["revision"],values)
        check(result["state"]=="completed" and result["summary"]["entry_id"],"integration form did not create an entry")
        public=self.tool(rpc,"connect_integration",{"operation":"status","session_id":sid})
        check(public["state"]=="completed" and "fields" not in public and
              "seenzus-gateway interval fixture" not in json.dumps(public),"public result exposed private form data")
        self.record(loaded_entry=True, browser_fields=fields, polling_completed=True)

    def cross_device_pairing(self, rpc):
        self.web("command", {"group":"connector", "action":"unbind", "args":{"yes":True}})
        handoff = self.tool(rpc, "configure_connector", {"action":"bind"})
        check(handoff["status"]=="action_required", "missing new connector handoff")
        payload = dict(auth_url=handoff["auth_url"], operator=self.operator, port=self.broker,
                       username=self.auth["username"], password=self.auth["password"])
        result = self.proc(["node", "scripts/fixtures/m2-pairing-browser.mjs", str(self.work/"browser-pairing")],
                           json.dumps(payload).encode(), timeout=150)
        phase = result.stdout.decode("ascii", errors="ignore").strip()
        phases = {"desktop_login","desktop_pairing","mobile_login","mobile_complete","replay_denied",
                  "owner_isolation","desktop_complete","complete"}
        check(result.returncode==0 and phase=="complete",
              "Cross-device pairing failed at " + (phase if phase in phases else "browser_start"))
        polled=self.tool(rpc,"configure_connector",{"action":"status","session_id":handoff["session_id"]})
        check(polled["state"]=="completed","cross-device callback did not complete the originating MCP session")
        def connected():
            status=self.cli("connector","status")
            return status.get("bridge_id")=="m2-cross-device" and status.get("connected") is True
        fixture.until(connected,"paired connector did not connect to the fixture MQTT broker")
        return {"independent_admin_contexts":2,"desktop_qr":True,"mobile_provider_redirect":True,
                "callback_replay_denied":True,"desktop_claim_preserved":True,
                "desktop_and_mcp_completed":True,"real_mqtt_connected":True,"provider":"loopback fixture"}

    def authorization(self,rpc):
        self.begin("human_only_connector_and_public_poll")
        handoff=self.tool(rpc,"configure_connector",{"action":"bind"})
        sid=handoff["session_id"]
        check(handoff["status"]=="action_required" and handoff["qr_text"]==handoff["auth_url"]
              and handoff["auth_url"]==self.origin+"/auth/"+sid,"invalid handoff")
        check(b"<html" in self.request("/auth/"+sid).lower(),"auth page unavailable")
        view=self.web("session",{"action":"view","session_id":sid})
        data={"bridge_id":"m2-fixture","broker":f"mqtt://127.0.0.1:{self.broker}",**self.auth}
        result=self.web("session",{"action":"submit","session_id":sid,
            "input":{"action":"manual","revision":view["revision"],"data":data}})
        check(result["state"]=="completed","browser binding did not complete")
        fixture.until(lambda: self.cli("connector", "status").get("connected") is True,
                      "manually bound connector did not reach the fixture broker")
        polled=self.tool(rpc,"configure_connector",{"action":"status","session_id":sid})
        check(polled["state"]=="completed" and "summary" in polled,"completed session not visible")
        cross_device=self.cross_device_pairing(rpc)
        # A capable client gets the protocol-native URL handoff for the same human flow.
        init = frame("initialize", {"protocolVersion": VERSION, "clientInfo":{"name":"url-mode","version":"1"},
                                   "capabilities":{"elicitation":{"url":{}}}})
        self.rpc(self.admin["token"],init)
        receipt=self.receipt
        check(receipt,"URL elicitation negotiation failed")
        native=json.loads(self.request("/mcp", frame("tools/call",{
            "name":"seenzus_gateway_connect_integration","arguments":{"domain":"xiaomi_home"}}), token=self.admin["token"],
            extra={"Mcp-Session-Id":receipt,"MCP-Protocol-Version":VERSION}))
        check(native.get("error",{}).get("code")==-32042 and
              native["error"]["data"]["elicitations"][0]["mode"]=="url","native URL elicitation absent")
        # Operator credentials identify a distinct MCP session owner.
        self.tool(lambda msg:self.rpc(self.operator,msg),"configure_connector",{"action":"status","session_id":sid},error=True)
        dashboard=self.web("command",{"group":"gateway","action":"status","args":{"section":"all"}})
        check(any(row["domain"]=="mqtt" for row in dashboard["integrations"]) and
              any(row["name"]=="mosquitto" and row["running"] for row in dashboard["services"]),"dashboard data mismatch")
        self.web("tokens",{"action":"revoke","id":self.admin["id"]})
        self.request("/mcp",frame("tools/list"),token=self.admin["token"],status=401)
        self.web("tokens",{"action":"revoke","id":self.reader["id"]})
        self.record(completed=True,polled_without_secrets=True,cross_identity_poll_denied=True,revocation_effective=True,
                    live_account_and_services=True,cross_device_pairing=cross_device)
        self.begin("idle_working_set")
        samples=[]
        for _ in range(3):
            fixture.time.sleep(1)
            samples.append(round(fixture.rss(self.pid),2))
        self.record(rss_mib=samples,target_mib=35)
        check(max(samples)<35,"idle working set exceeded 35 MiB")

def main(run_type=Run, output=OUTPUT, report="m2-e2e.json"):
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary",default=output/"bin"/("seenzus-gateway.exe" if os.name=="nt" else "seenzus-gateway"))
    args=parser.parse_args()
    args.report=report
    fixture.OUTPUT=output
    run=run_type(args)
    success=False
    try:
        run.gateway()
        run.tokens()
        rpc=run.inventory()
        run.begin("embedded_browser_with_live_inventory")
        live=subprocess.run(["node","web/tests/live.mjs",run.origin+"/",str(output/"browser-live")],cwd=fixture.ROOT,
                       env=run.env,stdin=subprocess.DEVNULL,stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=150)
        check(live.returncode==0,"real desktop/mobile browser verification failed")
        run.record(desktop=True,mobile=True,screenshots="browser-live")
        run.integration_form(rpc)
        run.xiaomi_authorization()
        run.xiaomi_without_browser(rpc)
        run.authorization(rpc)
        run.begin("xiaomi_session_bound_callback")
        cmd=["go","test","-count=1","-v","-run","^TestSessionBoundLoopbackCallback$","./internal/adapter/xiaomi"]
        test=subprocess.run(cmd,cwd=fixture.ROOT,env=run.env,stdout=subprocess.PIPE,stderr=subprocess.STDOUT,timeout=80)
        check(test.returncode==0 and b"--- PASS: TestSessionBoundLoopbackCallback" in test.stdout,
              "isolated callback socket test failed")
        run.record(local_socket=True, mock_engine=True, upstream_cloud=False)
        success=True
    except Exception as exc:
        fixture.note_failure(run,exc)
    finally:
        try:
            run.cleanup()
        except Exception as exc:
            fixture.note_failure(run,exc)
            success=False
    run.report["complete"]=success
    if success:
        run.report["active_stage"]="complete"
    run.save()
    print(run.out.name,"PASS" if success else "FAIL",flush=True)
    return 0 if success else 1

if __name__=="__main__":
    raise SystemExit(main())
