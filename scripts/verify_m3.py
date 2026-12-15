"""Verify the packaged gateway in a marked installation sandbox and disposable Compose project."""
import argparse
import hashlib
import json
import os
import shutil
import socket
import subprocess
import time
import xml.etree.ElementTree as ET

import verify_m1 as fixture
import verify_m25 as previous
from verify_m1 import check, until

OUTPUT = fixture.ROOT / "output" / "m3"
ORIGINAL = b"\xef\xbb\xbf# isolated fixture\r\n127.0.0.1 localhost"
PATH = b"C:\\Fixture Tools;C:\\Fixture"


class Run(previous.Run):
    def __init__(self, args):
        super().__init__(args)
        self.package = self.bin
        self.sandbox = self.work / "seenzus-gateway-m3-install"
        self.sandbox.mkdir()
        self.home = self.sandbox / "data"
        key = os.path.normcase(str(self.home))
        self.project = "seenzus-gateway-" + hashlib.sha256(key.encode()).hexdigest()[:12]
        self.report.update(project=self.project, fixture="isolated installer, synthetic login, local Docker engine")
        self.env.update(SEENZUS_GATEWAY_HOME=str(self.home), LC_ALL="zh_CN.UTF-8",
                        SEENZUS_GATEWAY_INSTALL_SANDBOX=str(self.sandbox))
        for k in ("SEENZUS_GATEWAY_PUBLIC_URL", "SEENZUS_GATEWAY_TLS_CERT", "SEENZUS_GATEWAY_TLS_KEY", "SEENZUS_GATEWAY_MCP_URL"):
            self.env.pop(k, None)
        self.hosts = self.sandbox / "hosts"
        self.path = self.sandbox / "path.txt"
        self.task = self.sandbox / "task.xml"
        self.installed = self.sandbox / "bin" / "seenzus-gateway.exe"
        (self.sandbox / ".seenzus-gateway-sandbox").write_text("isolated-seenzus-gateway-install", encoding="ascii")
        self.hosts.write_bytes(ORIGINAL)
        self.path.write_bytes(PATH)

    def local(self, *cmd):
        return self.cli(*cmd, "--sandbox", str(self.sandbox))

    def install(self):
        self.begin("sandbox_install")
        self.local("install", "--dry-run")
        check(not self.home.exists() and not self.installed.exists() and not self.task.exists()
              and self.hosts.read_bytes() == ORIGINAL and self.path.read_bytes() == PATH, "preview wrote state")
        for _ in range(2):
            self.local("install", "--yes")
        check(self.installed.read_bytes() == self.package.read_bytes(), "different binary installed")
        check(self.hosts.read_bytes().count(b"127.0.0.1 homeassistant.local # managed by seenzus-gateway") == 1,
              "loopback mapping missing or duplicated")
        check(self.path.read_text().count(str(self.installed.parent)) == 1, "sandbox PATH incorrect")
        task = ET.parse(self.task)
        check(task.findtext(".//{*}Hidden") == "true" and task.find(".//{*}RestartOnFailure") is not None,
              "missing hidden restart policy")
        self.bin = self.installed
        self.record(dry_run_clean=True, identical_binary=True, managed_loopback=True, hidden_task=True, idempotent=True)
        self.begin("agent_roundtrip")
        user = self.sandbox / "user"
        configs = {user / ".codex/config.toml": b'# existing comment\nmodel="sample"\n'}
        for rel in (".claude.json", ".gemini/config/mcp_config.json", ".cursor/mcp.json"):
            configs[user / rel] = b'{"mcpServers":{"neighbor":{"command":"test"}},"other":true}\n'
        for path, raw in configs.items():
            path.parent.mkdir(parents=True, exist_ok=True)
            path.write_bytes(raw)
        skill = user / ".agents/skills/seenzus-gateway/SKILL.md"
        for _ in range(2):
            self.local("agent", "install", "--client", "all", "--read-only", "--yes")
        check(skill.read_bytes() == (fixture.ROOT / "SKILL.md").read_bytes(), "wrong embedded skill")
        for path, raw in configs.items():
            check(b"--read-only" in path.read_bytes() and path.with_name(path.name+".bak").read_bytes() == raw,
                  "registration or backup missing")
        self.local("agent", "uninstall", "--client", "all", "--yes")
        check(not skill.exists() and all(path.read_bytes() == raw for path, raw in configs.items()),
              "Agent uninstall changed neighbor settings")
        self.record(clients=4, read_only=True, skill=True, original_bytes=True, backups=True)

    def authorize(self):
        self.begin("engine_and_icon")
        self.prepare_oauth_fixture()
        self.env["SEENZUS_GATEWAY_XIAOMI_CALLBACK_BIND"] = "auto"
        self.restarted = subprocess.Popen([self.bin, "daemon", "--json"], cwd=self.work, env=self.env,
                                         stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
        def ready():
            check(self.restarted.poll() is None, "fixture daemon exited")
            result = self.proc([self.bin, "status", "--json"], timeout=240)
            return result.returncode == 0 and json.loads(result.stdout)["data"]["pool"]["ready"]
        until(ready, "gateway did not automatically start", 240)
        self.web("local-bootstrap", {})
        cache = self.home / "cache" / "icons"
        cache.mkdir(parents=True, exist_ok=True)
        brand = previous.png_pixel((255, 100, 0))
        (cache / "xiaomi.png").write_bytes(brand)
        check(self.icon("xiaomi_home") == (200, brand), "brand alias did not resolve")
        self.record(auto_started=True, xiaomi_home_alias="xiaomi", engine=True)
        self.begin("automatic_callback_and_auth_wait")
        start = self.cli("integration", "connect", "xiaomi_home")
        sid = start["session_id"]
        check(start["status"] == "action_required", "missing login")
        with subprocess.Popen([self.bin, "auth", "wait", sid, "--timeout", "120", "--json"],
                              env=self.env, cwd=self.work, stdin=subprocess.DEVNULL,
                              stdout=subprocess.PIPE, stderr=subprocess.PIPE) as wait:
            try:
                time.sleep(1.2)
                check(wait.poll() is None, "wait returned before consent")
                view = self.web("session", {"action":"view", "session_id":sid})
                login = self.web("session", {"action":"submit", "session_id":sid,
                                 "input":{"action":"login", "revision":view["revision"], "data":{"cloud_server":"cn"}}})
                check(login["stage"] == "xiaomi", "login failed")
                self.callback()
                out, err = wait.communicate(timeout=45)
                self.output_chunks.extend([out, err])
                self.no_leak()
                homes = json.loads(out)["data"]
                check(wait.returncode == 3 and homes["status"] == "input_required" and
                      homes["step_id"] == "homes_select" and homes["fields"][0]["name"] == "home_infos",
                      "wait did not resume on household input")
            finally:
                if wait.poll() is None:
                    wait.kill()
        result = self.cli("integration", "connect", "--session-id", sid, "--revision", str(homes["revision"]),
                          "--step-id", homes["step_id"], "--stdin",
                          data={"data":{"home_infos":[homes["fields"][0]["options"][0]["value"]]}})
        check(result["state"] == "completed", "household selection did not complete")
        self.record(port=8123, auto_detected=True, static_html=True, no_echo=True, wait_exit=3,
                    wait_status="input_required", completed=True)

    def callback(self):
        import http.client
        from urllib.parse import urlencode
        until(lambda: self.listening(8123), "callback not ready", 12)
        values = self.oauth_fixture
        conn = http.client.HTTPConnection("127.0.0.1", 8123, timeout=12)
        try:
            path = "/api/webhook/" + values["webhook"] + "?" + urlencode({k: values[k] for k in ("state","code")})
            conn.request("GET", path, headers={"Host":"homeassistant.local:8123"})
            res = conn.getresponse()
            body = res.read()
            check(res.status == 200 and res.headers["Content-Type"].startswith("text/html")
                  and res.headers["Cache-Control"] == "no-store" and res.headers["Referrer-Policy"] == "no-referrer"
                  and "default-src 'none'" in res.headers["Content-Security-Policy"]
                  and "已收到小米登录结果".encode() in body and b"<script" not in body
                  and all(v.encode() not in body for v in values.values()), "unsafe callback response")
        finally:
            conn.close()
        until(lambda: not self.listening(8123), "listener remained open")

    @staticmethod
    def listening(port):
        with socket.socket() as sock:
            sock.settimeout(.4)
            return sock.connect_ex(("127.0.0.1", port)) == 0

    def stop(self):
        self.cli("down", "--target", "local")
        self.restarted.communicate(timeout=30)
        check(not self.listening(self.control), "control listener remained open")
        self.restarted = None

    def uninstall(self):
        self.begin("uninstall_and_purge")
        self.bin = self.package
        self.local("uninstall", "--dry-run", "--purge-data")
        check(self.installed.is_file() and self.home.is_dir(), "uninstall preview had effects")
        self.local("uninstall", "--yes")
        check(not self.installed.exists() and not self.task.exists() and self.path.read_bytes() == PATH
              and self.hosts.read_bytes() == ORIGINAL and (self.home / "config.json").exists(),
              "uninstall did not restore original state")
        self.local("install", "--yes", "--no-hosts")
        check(self.hosts.read_bytes() == ORIGINAL, "no-hosts ignored")
        self.local("uninstall", "--yes", "--purge-data")
        check(not self.home.exists(), "data remained after purge")
        self.record(default_retains_data=True, purge_removed_data=True, original_hosts=True, original_path=True)

    def clean(self):
        if self.restarted:
            if self.restarted.poll() is None:
                try:
                    self.stop()
                except Exception:
                    if self.restarted and self.restarted.poll() is None:
                        self.restarted.kill()
                        self.restarted.wait()
        label = "label=com.docker.compose.project=" + self.project
        for query, remove in [(("ps","-aq"), ("rm","-f")), (("network","ls","-q"), ("network","rm")),
                              (("volume","ls","-q"), ("volume","rm"))]:
            ids = self.docker(*query, "--filter", label).split()
            if ids:
                self.docker(*remove, *ids)
            check(not self.docker(*query, "--filter", label), "fixture resources remained")
        check(self.work.parent == OUTPUT.resolve() and self.work.name.startswith("m1-verify-")
              and not self.work.is_symlink(), "unexpected cleanup root")
        shutil.rmtree(self.work)
        self.report["cleanup"] = dict(containers=0, networks=0, volumes=0, temporary_directory_removed=not self.work.exists())


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", default=OUTPUT / "bin" / "seenzus-gateway.exe")
    args = parser.parse_args()
    args.report = "e2e.json"
    fixture.OUTPUT = OUTPUT
    run = Run(args)
    try:
        check(not run.listening(8123), "port 8123 already in use")
        run.install()
        run.authorize()
        run.stop()
        run.uninstall()
        run.report.update(complete=True, active_stage="complete")
    except Exception as exc:
        fixture.note_failure(run, exc)
    finally:
        run.clean()
        run.save()
    print("PASS" if run.report["complete"] else "FAIL")
    return 0 if run.report["complete"] else 1


if __name__ == "__main__":
    raise SystemExit(main())
