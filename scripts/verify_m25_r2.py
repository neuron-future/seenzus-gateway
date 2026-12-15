"""Exercise the Agent/browser boundary with a real, disposable local engine."""
import argparse
import json
import secrets
import shutil

from websockets.sync.client import connect
import verify_m1 as fixture
import verify_m2 as m2
import verify_m25 as m25

OUTPUT = fixture.ROOT / "output" / "m2-5"
check = fixture.check


class Run(m25.Run):
    def __init__(self, args):
        super().__init__(args)
        self.env.update(LC_ALL="zh_CN.UTF-8", SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND="loopback")

    def setup(self):
        self.begin("isolated_chinese_gateway")
        self.prepare_oauth_fixture()
        component = self.home / "engine" / "custom_components" / "seenzus_gateway_fixture"
        shutil.copytree(fixture.ROOT / "scripts" / "fixtures" / "r2-local", component)
        self.pid = self.cli("up")["pid"]
        self.await_pool()
        cfg = json.loads((self.home / "config.json").read_text("utf-8"))
        check(cfg.get("language") == "zh-Hans", "gateway locale was not persisted")
        check(self.engine_api("config").get("language") == "zh-Hans", "engine locale did not follow gateway")
        # Confirm the installed Core exposes the Chinese resources independently of seenzus-gateway's labels.
        with connect(f"ws://127.0.0.1:{self.engine}/api/websocket", proxy=None, open_timeout=10) as ws:
            check(json.loads(ws.recv(timeout=8))["type"] == "auth_required", "engine socket challenge missing")
            ws.send(json.dumps({"type":"auth", "access_token":self.private("engine")["token"]}))
            check(json.loads(ws.recv(timeout=8))["type"] == "auth_ok", "fixture engine auth failed")
            ws.send(json.dumps({"id":1,"type":"frontend/get_translations","category":"config",
                                "language":"zh-Hans","integration":["mqtt"]}))
            reply = json.loads(ws.recv(timeout=15))
            resources = reply.get("result",{}).get("resources",{})
            check(any(k.startswith("component.mqtt.config.") and any("\u4e00" <= c <= "\u9fff" for c in v)
                      for k,v in resources.items() if isinstance(v,str)), "engine Chinese config translations unavailable")
        self.record(persisted_language=cfg["language"], engine_language="zh-Hans",engine_chinese_config=True)
        self.begin("embedded_assets_and_browser_bootstrap")
        self.bootstrap()
        self.tokens()

    def generic(self):
        self.begin("agent_translated_form_and_web_only_secret")
        with self.stdio() as rpc:
            self.initialize(rpc)
            def call(**args):
                return self.tool(rpc, "connect_integration", args)
            ticket = call(domain="seenzus_gateway_fixture")
            check(ticket["status"] == "input_required" and not ticket.get("auth_url"),
                  "nonsecret local step was not returned to Agent")
            fields = ticket["fields"]
            check(ticket["title"] == "连接测试网关" and len(fields)==1 and fields[0]["label"]=="服务端口",
                  "Agent did not receive translated engine labels")
            step = dict(operation="submit", session_id=ticket["session_id"],
                        step_id=ticket["step_id"], revision=ticket["revision"])
            for extra in ({"port":12345, "undeclared":"test"}, {"port":"malformed"}):
                self.tool(rpc,"connect_integration",dict(step,data=extra),error=True)
            self.tool(rpc,"connect_integration",dict(step,revision=ticket["revision"]+1,data={"port":12345}),error=True)
            login = call(**step,data={"port":12345})
            check(login.get("auth_url") and login["status"]=="action_required" and not login.get("fields"),
                  "private step serialized through MCP")
            sid = ticket["session_id"]
            view = self.web("session",{"action":"view","session_id":sid})
            check(view["stage"]=="form" and view["fields"][0]["label"]=="登录密码","browser private form missing")
            self.tool(rpc,"connect_integration",{"operation":"submit","session_id":sid,"step_id":"login",
                      "revision":view["revision"],"data":{}},error=True)
            private_value = secrets.token_hex(24)
            self.secret.add(private_value.encode())
            final = self.web("session",{"action":"submit","session_id":sid,
                         "input":{"action":"submit","revision":view["revision"],"data":{"password":private_value}}})
            check(final["state"]=="completed" and call(operation="status",session_id=sid)["state"]=="completed",
                  "browser approval or Agent status failed")
        def pending_cli(*args):
            result = self.proc([self.bin, *args, "--json"])
            self.output_chunks.append(result.stdout + result.stderr)
            self.no_leak()
            envelope = json.loads(result.stdout)
            check(result.returncode == 3 and envelope.get("ok") is True
                  and envelope.get("data", {}).get("status") == "input_required",
                  "CLI lost the pending-input exit code or structured result")
            return envelope["data"]
        pending = pending_cli("integration", "connect", "seenzus_gateway_fixture")
        polled = pending_cli("auth", "status", pending["session_id"])
        check(polled["revision"] == pending["revision"] and polled["step_id"] == pending["step_id"],
              "CLI poll changed an unanswered step")
        self.record(translated_title=True, translated_field=True, unknown_field_rejected=True,
                    stale_revision_rejected=True, password_browser_only=True, completed=True, cli_exit_3=True)

    def xiaomi(self):
        self.begin("xiaomi_single_screen_callback_and_agent_household")
        with self.stdio() as rpc:
            self.initialize(rpc)
            def call(**args):
                return self.tool(rpc, "connect_integration", args)
            ticket = call(domain="xiaomi_home")
            check(ticket["status"]=="action_required","missing branded Xiaomi login")
            sid = ticket["session_id"]
            browser = self.proc(["node","scripts/fixtures/m2-oauth-browser.mjs",str(OUTPUT/"r2-browser-live")],
                                json.dumps(dict(self.oauth_fixture,auth_url=ticket["auth_url"],
                                                callback_mode="auto")).encode(),timeout=150)
            stage=browser.stdout.decode("ascii", errors="ignore").strip()
            safe={"login","start","login_matrix","click_login","locate_callback_link","submit_callback",
                  "callback_socket","callback_refused","callback_timeout","callback_response","callback_html",
                  "callback_matrix","handoff_matrix","confirm_entry","complete"}
            safe.update(f"callback_http_{status}" for status in (400,403,404,409,410,503))
            check(browser.returncode==0 and stage=="complete",
                  "real Xiaomi browser step failed at "+(stage if stage in safe else "browser_start"))
            homes=call(operation="status",session_id=sid)
            check(homes["status"]=="input_required" and homes.get("step_id")=="homes_select" and
                  [f["name"] for f in homes.get("fields",[])]==["home_infos"] and not homes.get("auth_url"),
                  "household choices were not handed to the originating Agent")
            field=homes["fields"][0]
            check(len(field["options"])==1 and "2" in field["options"][0]["label"] and
                  field.get("default"),"household count or default missing")
            final=call(operation="submit",session_id=sid,step_id=homes["step_id"],
                       revision=homes["revision"],data={"home_infos":[field["options"][0]["value"]]})
            check(final.get("state")=="completed" and final.get("summary",{}).get("entry_id"),
                  "household selection did not finish configuration")
            check(any(row["entry_id"]==final["summary"]["entry_id"] and row["state"]=="loaded" for row in
                      self.engine_api("config/config_entries/entry")), "resulting config entry was not loaded")
        self.record(installed_fixture=True, compound_eula_and_settings=True, automatic_local_html_callback=True,
                    callback_port=8123,agent_household_choice=True,originating_stdio=True,loaded_entry=True,
                    provider_network=False, screenshots="r2-browser-live")

def main():
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary",default=OUTPUT/"bin"/"seenzus-gateway.exe")
    args=parser.parse_args()
    args.report="m2-5-r2-e2e.json"
    fixture.OUTPUT=OUTPUT
    run=Run(args)
    passed=False
    try:
        run.setup()
        run.generic()
        run.xiaomi()
        rpc = run.inventory()
        run.xiaomi_without_browser(rpc)
        run.authorization(rpc)
        passed=True
    except Exception as exc:
        fixture.note_failure(run,exc)
    finally:
        try:
            run.cleanup()
        except Exception as exc:
            fixture.note_failure(run,exc)
            passed=False
    run.report["complete"]=passed
    if passed:
        run.report["active_stage"]="complete"
    run.save()
    print(run.out.name,"PASS" if passed else "FAIL",flush=True)
    return 0 if passed else 1

if __name__=="__main__":
    raise SystemExit(main())
