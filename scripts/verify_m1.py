"""Exercise the host CLI, a real seenzus-gateway engine and MQTT on private loopback ports.

Run with Python 3.11+ and paho-mqtt 2.x. All generated data stays under output/m0-m1.
The MQTT fixture shares the gateway's authenticated Mosquitto instance. No cloud endpoints
or physical devices participate. Evidence contains only assertions, timings and test IDs.
"""
import argparse
import ctypes
import hashlib
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import tarfile
import tempfile
import threading
import time
import uuid
from datetime import datetime, timezone
from pathlib import Path
from urllib.request import ProxyHandler, Request, build_opener

ROOT = Path(__file__).resolve().parents[1]
OUTPUT = ROOT / "output" / "m0-m1"
sys.path.insert(0, str(OUTPUT / "go-work" / "python"))
import paho.mqtt.client as mqtt


class Failure(Exception):
    """Only test-owned messages may enter the evidence file."""


def check(test, message):
    if not test:
        raise Failure(message)


def until(probe, reason, seconds=50):
    end = time.perf_counter() + seconds
    while time.perf_counter() < end:
        value = probe()
        if value:
            return value
        time.sleep(.4)
    raise Failure(reason)


def port():
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return s.getsockname()[1]


def rss(pid):
    if os.name != "nt":
        return int(next(line.split()[1] for line in Path(f"/proc/{pid}/status").read_text().splitlines()
                        if line.startswith("VmRSS:"))) / 1024
    from ctypes import wintypes
    class Counters(ctypes.Structure):
        _fields_ = [("cb", wintypes.DWORD), ("faults", wintypes.DWORD)] + [
            (name, ctypes.c_size_t) for name in ("peak", "working", "paged_peak", "paged",
                                                 "nonpaged_peak", "nonpaged", "pagefile", "pfpeak")]
    k32 = ctypes.WinDLL("kernel32", use_last_error=True)
    k32.OpenProcess.restype = wintypes.HANDLE
    handle = k32.OpenProcess(0x0400 | 0x0010, False, pid)
    check(handle, "could not inspect test daemon PID")
    try:
        c = Counters()
        c.cb = ctypes.sizeof(c)
        check(ctypes.windll.psapi.GetProcessMemoryInfo(wintypes.HANDLE(handle), ctypes.byref(c), c.cb),
              "working set measurement failed")
        return c.working / (1024 * 1024)
    finally:
        k32.CloseHandle(wintypes.HANDLE(handle))


def kill_fixture_daemon(pid, expected_binary):
    """Terminate the previously authenticated fixture PID only if its executable still matches."""
    if os.name != "nt":
        check(os.path.samefile(f"/proc/{pid}/exe", expected_binary), "fixture executable identity changed")
        os.kill(pid, signal.SIGKILL)
        return
    from ctypes import wintypes
    k32 = ctypes.WinDLL("kernel32", use_last_error=True)
    k32.OpenProcess.restype = wintypes.HANDLE
    h = k32.OpenProcess(0x1000 | 0x1 | 0x100000, False, pid)
    check(h, "fixture process no longer exists")
    handle = wintypes.HANDLE(h)
    try:
        image = ctypes.create_unicode_buffer(32768)
        size = wintypes.DWORD(len(image))
        check(k32.QueryFullProcessImageNameW(handle, 0, image, ctypes.byref(size))
              and os.path.samefile(image.value, expected_binary), "fixture process image was not the expected binary")
        check(k32.TerminateProcess(handle, 1) and k32.WaitForSingleObject(handle, 10000) == 0,
              "could not terminate the verified fixture daemon")
    finally:
        k32.CloseHandle(handle)


class Bus:
    def __init__(self, broker_port, auth, topics, respond=None):
        self.messages = []
        self.lock = threading.Lock()
        self.ready = threading.Event()
        self.client = mqtt.Client(mqtt.CallbackAPIVersion.VERSION2, client_id="m1-" + uuid.uuid4().hex)
        self.client.username_pw_set(auth["username"], auth["password"])
        self.client.reconnect_delay_set(1, 2)

        def connected(client, userdata, flags, reason, props):
            if not reason.is_failure:
                client.subscribe([(topic, 1) for topic in topics])

        def received(client, userdata, msg):
            stamp = time.perf_counter()
            body = msg.payload.decode()
            if respond:
                respond(client, msg.topic, body)
            with self.lock:
                self.messages.append((stamp, msg.topic, bool(msg.retain), body))

        self.client.on_connect = connected
        self.client.on_disconnect = lambda *args: self.ready.clear()
        self.client.on_subscribe = lambda *args: self.ready.set()
        self.client.on_message = received
        self.client.connect("127.0.0.1", broker_port, 30)
        self.client.loop_start()
        if not self.ready.wait(15):
            self.close()
            raise Failure("MQTT subscription was not acknowledged")

    def publish(self, topic, body, retained=False):
        encoded = body if isinstance(body, str) else json.dumps(body)
        result = self.client.publish(topic, encoded, qos=1, retain=retained)
        result.wait_for_publish(8)
        check(result.is_published(), "MQTT publication was not acknowledged")

    def find(self, topic, match=lambda data, retained: True, since=0, seconds=20):
        def probe():
            with self.lock:
                messages = self.messages.copy()
            for stamp, address, retained, raw in messages:
                if stamp >= since and address == topic:
                    data = json.loads(raw)
                    if match(data, retained):
                        return stamp, data
        return until(probe, "expected wire message was not observed on " + topic, seconds)

    def close(self):
        self.client.disconnect()
        self.client.loop_stop()


class Run:
    def __init__(self, args):
        self.out = OUTPUT / args.report
        self.bin = Path(args.binary).resolve()
        self.work = Path(tempfile.mkdtemp(prefix="m1-verify-", dir=OUTPUT)).resolve()
        self.home = self.work / "gateway"
        self.home.mkdir()
        self.control, self.engine, self.broker = self.ports()
        key = os.path.normcase(str(self.home))
        self.project = "seenzus-gateway-" + hashlib.sha256(key.encode()).hexdigest()[:12]
        self.env = os.environ.copy()
        self.env.update(SEENZUS_GATEWAY_HOME=str(self.home), SEENZUS_GATEWAY_LISTEN=f"127.0.0.1:{self.control}",
                        SEENZUS_GATEWAY_PORT=str(self.engine), SEENZUS_GATEWAY_MQTT_PORT=str(self.broker), SEENZUS_GATEWAY_MQTT_BIND="127.0.0.1", TMP=str(self.work),
                        TEMP=str(self.work), TMPDIR=str(self.work))
        if os.name == "nt":
            docker_bin = Path(self.env["LOCALAPPDATA"]) / "Programs/DockerDesktop/resources/bin"
            self.env["PATH"] = str(docker_bin) + os.pathsep + self.env["PATH"]
        self.secret = set()
        self.output_chunks = []
        self.buses = []
        self.pid = None
        self.restarted = None
        self.stage = "setup"
        self.http = build_opener(ProxyHandler({}))
        self.report = {"started_utc": datetime.now(timezone.utc).isoformat(), "project": self.project,
                       "binary_sha256": hashlib.sha256(self.bin.read_bytes()).hexdigest(),
                       "fixture": "loopback authenticated gateway broker, two simulated devices",
                       "stages": {}, "complete": False}
        self.save()

    @staticmethod
    def ports():
        ports = set()
        while len(ports) < 3:
            ports.add(port())
        return tuple(ports)

    def save(self):
        temp = self.out.with_suffix(".partial")
        temp.write_text(json.dumps(self.report, indent=2, ensure_ascii=False) + "\n", encoding="utf-8")
        temp.replace(self.out)

    def begin(self, name):
        self.stage = name
        self.report["active_stage"] = name
        self.save()
        print(name, flush=True)

    def record(self, **fields):
        self.report["stages"][self.stage] = fields
        self.save()

    def proc(self, args, data=b"", timeout=240):
        return subprocess.run(args, input=data, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                              cwd=ROOT, env=self.env, timeout=timeout, check=False)

    def cli(self, *args, data=None, want=0, syncing_inventory=False):
        payload = b"" if data is None else json.dumps(data).encode()
        cp = self.proc([self.bin, *args, "--json"], payload)
        self.output_chunks.append(cp.stdout + b"\n" + cp.stderr)
        self.no_leak()
        try:
            msg = json.loads(cp.stdout)
        except (ValueError, UnicodeError):
            raise Failure("CLI stdout was not a single JSON document") from None
        code = msg.get("error", {}).get("code", "ok")
        check(isinstance(code, str) and len(code) <= 48 and code.replace("_", "").isalnum(),
              "unexpected error code format")
        if (syncing_inventory and args == ("device", "list") and cp.returncode == 4
                and msg.get("ok") is False and code == "engine_not_ready"):
            return None
        check(cp.returncode == want, f"{' '.join(args[:2])} exit {cp.returncode}, expected {want}, code {code}")
        check(msg.get("ok") is (want == 0), "envelope and exit status disagree")
        return msg["data"] if want == 0 else code

    def private(self, name):
        data = json.loads((self.home / "private" / (name + ".json")).read_text(encoding="utf-8"))
        for key in ("password", "token", "admin", "read_only"):
            value = data.get(key)
            if isinstance(value, str) and len(value) > 7:
                self.secret.add(value.encode())
        self.no_leak()
        return data

    def no_leak(self):
        check(not any(s in chunk for s in self.secret for chunk in self.output_chunks),
              "a protected credential appeared in CLI output")

    def docker(self, *args):
        cp = self.proc(["docker", *args], timeout=80)
        check(cp.returncode == 0, "Docker inspection or cleanup failed")
        return cp.stdout.decode().strip()

    def engine_api(self, route):
        req = Request(f"http://127.0.0.1:{self.engine}/api/{route}",
                      headers={"Authorization": "Bearer " + self.private("engine")["token"]})
        with self.http.open(req, timeout=10) as res:
            return json.load(res)

    def add_bus(self, auth, topics, respond=None):
        bus = Bus(self.broker, auth, topics, respond)
        self.buses.append(bus)
        return bus

    def container_id(self, service):
        ids = self.docker("ps", "-aq", "--filter", "label=com.docker.compose.project=" + self.project,
                          "--filter", "label=com.docker.compose.service=" + service).split()
        check(len(ids) == 1, "unexpected count of test containers for " + service)
        return ids[0]

    def command(self, wire, path, body, msg=None, operation=None):
        msg = msg or uuid.uuid4().hex
        packet = {"method": "POST", "path": path, "body": body, "msgId": msg}
        if operation:
            packet["operationKey"] = operation
        start = time.perf_counter()
        wire.publish(self.prefix + "command/" + msg, packet)
        _, result = wire.find(self.prefix + "result/" + msg, lambda obj, _: obj["msgId"] == msg, start)
        check(result["bridgeId"] == self.bridge, "result bridge correlation failed")
        return result, msg

    def await_pool(self):
        start = time.perf_counter()
        until(lambda: self.cli("status")["pool"]["ready"], "registry synchronization did not become ready", 40)
        return round(time.perf_counter() - start, 2)

    def await_inventory(self, predicate, reason):
        def probe():
            rows = self.cli("device", "list", syncing_inventory=True)
            # An empty, synchronized pool is a valid result after onboarding.
            return (rows,) if rows is not None and predicate(rows) else None
        return until(probe, reason, 50)[0]

    def start(self):
        self.begin("empty_home_onboarding")
        check(not list(self.home.iterdir()), "gateway directory was not empty")
        start = time.perf_counter()
        self.pid = self.cli("up")["pid"]
        engine = self.private("engine")
        self.private("daemon")
        removed = sorted(k for k, v in engine["onboarding_cleanup"].items() if v)
        check(removed == ["google_translate", "radio_browser", "shopping_list"], "three onboarding removals were not recorded")
        entries = self.engine_api("config/config_entries/entry")
        check(not any(e.get("source") == "onboarding" and e["domain"] in removed for e in entries),
              "onboarding integrations remain")
        check(self.engine_api("config")["version"] == "2026.12.2", "unexpected engine build")
        sync_seconds = self.await_pool()
        empty = self.await_inventory(lambda rows: True, "empty device inventory did not become ready")
        check(empty == [], "system devices leaked into empty pool")
        self.record(seconds=round(time.perf_counter()-start, 2), removed=removed, long_lived_token_worked=True,
                    empty_pool=0, pool_wait_s=sync_seconds, engine_version="2026.12.2")
        self.begin("readiness_and_memory")
        status = self.cli("status")
        doctor = self.cli("doctor")
        plain = self.proc([self.bin, "status"])
        self.output_chunks.append(plain.stdout + plain.stderr)
        self.no_leak()
        check(plain.returncode == 0 and json.loads(plain.stdout)["ok"], "non-TTY stdout was not JSON")
        check(status["pool"]["ready"] and doctor["checks"]["engine_api"] == "ready", "gateway is not ready")
        samples = []
        for _ in range(3):
            time.sleep(1)
            samples.append(round(rss(self.pid), 2))
        self.record(json_stdout=True, non_tty_json=True, rss_mib=samples, target_mib=35, below_target=max(samples)<35,
                    engine_ready=True, daemon_pid=self.pid)
        check(max(samples) < 35, "daemon working set exceeded the 35 MiB target")
        self.begin("catalog_and_cli_schema")
        schema = self.cli("--help")
        commands = schema["commands"]
        added_commands = {("mcp", "serve"), ("mcp", "config"), ("auth", "status"), ("", "ui")}
        added_commands.update({("auth", "wait"), ("", "install"), ("", "uninstall"),
                               ("agent", "install"), ("agent", "uninstall")})
        listed = {(c.get("group", ""), c["action"]) for c in commands}
        check(len(commands) == 38 and added_commands <= listed and len(listed - added_commands) == 29
              and all(c["action"] not in ("ls", "rm") for c in commands),
              "command schema did not enumerate canonical commands")
        catalog = self.cli("integration", "search")
        builtins = sum(row["source"] == "builtin" for row in catalog)
        check(builtins >= 1599, "incomplete built-in catalog")
        check(any(row["domain"] == "xiaomi_home" and row.get("noncommercial")
                  and row.get("version") == "75b3acb6325a3a8d295688b13904737d6738a6a5"
                  for row in catalog), "missing pinned Xiaomi Home entry")
        check(not any(row["domain"] == "xiaomi_miio" for row in catalog),
              "a deferred integration is listed")
        self.record(commands=len(commands), builtins=builtins, deferred_hidden=True)

    def devices(self):
        self.begin("authenticated_mqtt_discovery")
        svc = self.cli("service", "enable", "mosquitto")
        self.cli("service", "list")
        self.cli("service", "logs", "mosquitto")
        entries = self.engine_api("config/config_entries/entry")
        check(any(e["domain"] == "mqtt" and e["state"] == "loaded" and e["entry_id"] == svc["entry_id"]
                  for e in entries), "gateway MQTT integration did not load")
        self.auth = self.private("mqtt")
        self.commands = []
        self.base = "seenzus-gateway/fixture/" + uuid.uuid4().hex[:8]
        self.switch_state = self.base + "/switch/state"
        self.switch_command = self.base + "/switch/set"

        def switch(client, topic, body):
            if topic == self.switch_command and body in ("ON", "OFF"):
                self.commands.append(body)
                client.publish(self.switch_state, body, qos=1, retain=True)

        self.sim = self.add_bus(self.auth, [self.switch_command], switch)
        for kind, label, device in (("sensor", "temperature", "Environment"), ("sensor", "humidity", "Environment"),
                                    ("switch", "relay", "Relay")):
            uid = self.base.split("/")[-1]
            topic = self.base + "/" + label + "/state" if kind == "sensor" else self.switch_state
            discovery = {"name": label.capitalize(), "unique_id": uid + "_" + label, "state_topic": topic,
                         "device": {"identifiers": [uid + device], "name": "M1 " + device,
                                    "manufacturer": "seenzus-gateway fixture", "model": "simulated"}}
            if kind == "sensor":
                discovery.update(device_class=label, unit_of_measurement="°C" if label == "temperature" else "%")
            else:
                discovery["command_topic"] = self.switch_command
            self.sim.publish("homeassistant/" + kind + "/" + uid + "/" + label + "/config", discovery, True)
            self.sim.publish(topic, {"temperature": "21.8", "humidity": "43", "relay": "OFF"}[label], True)

        ds = self.await_inventory(lambda ds: len(ds) == 2 and all(d["online"] for d in ds)
                                  and sum(len(d["entities"]) for d in ds) == 3,
                                  "two simulated devices and three entities did not converge")
        check({d["name"] for d in ds} == {"M1 Relay", "M1 Environment"}, "device pool leaked or lost devices")
        check(all(d["integration_domain"] == "mqtt" and d["integration_instance_id"] == svc["entry_id"] for d in ds),
              "device source attribution was lost")
        listed = self.cli("device", "list", "--fields", "id,name,online")
        check(len(listed) == 2 and all(set(d) == {"id", "name", "online"} for d in listed), "field projection mismatch")
        ents = [e for d in ds for e in self.cli("device", "get", d["id"])["entities"]]
        self.temp_id = next(e["id"] for e in ents if e["attributes"].get("device_class") == "temperature")
        self.relay_id = next(e["id"] for e in ents if e["domain"] == "switch")
        self.ids = {e["id"] for e in ents}
        check(len(self.cli("device", "list", "--integration", "mqtt", "--query", "Environment", "--limit", "1")) == 1,
              "device filter or limit failed")
        self.record(devices=len(listed), entities=sorted(self.ids), system_devices=0, mqtt_entry_loaded=True,
                    source_attribution=True, projected_fields=sorted(listed[0]), entities_by_device={d["name"]: len(d["entities"]) for d in ds})

    def cli_switch(self):
        self.begin("dry_run_and_switch_readback")
        dry = self.cli("device", "call", self.relay_id, "switch.turn_on", "--dry-run")
        time.sleep(.5)
        check(dry["dry_run"] and self.commands == [] and self.cli("device", "get", self.relay_id)["state"] == "off",
              "dry-run changed switch state")
        real = self.cli("device", "call", self.relay_id, "switch.turn_on")
        check(real["confirmed"] and self.commands == ["ON"] and self.cli("device", "get", self.relay_id)["state"] == "on",
              "CLI switch command lacked independent fixture readback")
        self.record(dry_run_commands=0, dispatched_commands=list(self.commands), confirmed_state="on")

    def connector(self):
        self.begin("builtin_connector_retained_and_wire")
        self.bridge = "m1-" + uuid.uuid4().hex[:10]
        self.prefix = "seenzus/v2/bridge/" + self.bridge + "/"
        self.cli("connector", "bind", "seenzus", "--manual", "--stdin", data={
            "bridge_id": self.bridge, "topic_root": "seenzus/v2", "broker": f"mqtt://127.0.0.1:{self.broker}",
            **self.auth})
        components = self.engine_api("config")["components"]
        custom = self.home / "engine" / "custom_components"
        check("seenzus_bridge" not in components and not (custom / "seenzus_bridge").exists(),
              "connector plugin present in the engine")
        # Wait for the first retained catalog to be published. A separate, newly
        # connected subscriber must receive both retained messages on subscribe.
        warmup = self.add_bus(self.auth, [self.prefix + "catalog"])
        warmup.find(self.prefix + "catalog", lambda p, _: p["isComplete"] and p["deviceCount"] == 2)
        wire = self.add_bus(self.auth, [self.prefix + "#"])
        _, online = wire.find(self.prefix + "presence", lambda p, retained: retained and p["status"] == "online")
        _, catalog = wire.find(self.prefix + "catalog", lambda p, retained: retained and p["isComplete"])
        visible = {e["entityId"] for d in catalog["devices"] for e in d["entities"]}
        check(catalog["wireVersion"] == "2.1" and catalog["deviceCount"] == 2 and catalog["entityCount"] == 3
              and visible == self.ids and online["mqttConnected"], "wire catalog or presence mismatch")
        since = time.perf_counter()
        self.sim.publish(self.base + "/temperature/state", "24.6", True)
        stamp, changed = wire.find(self.prefix + "state/" + self.temp_id,
                                  lambda p, _: p["state"] == "24.6" and p["source"] == "ha_state_changed", since)
        self.record(retained_presence=True, retained_catalog=True, wire_version=catalog["wireVersion"],
                    catalog_devices=2, catalog_entities=3, system_leaks=0, plugin_absent=True,
                    changed_entity=changed["entityId"], state_latency_ms=round(1000*(stamp-since), 3),
                    timing_clock=time.get_clock_info("perf_counter").implementation,
                    clock_resolution_ns=round(time.get_clock_info("perf_counter").resolution * 1e9))

        self.begin("connector_commands")
        body = {"entity_id": self.relay_id}
        outcome, msg = self.command(wire, "/api/services/switch/turn_off", body)
        check(outcome["success"] and outcome["status"] == 200 and self.commands == ["ON", "OFF"]
              and self.cli("device", "get", self.relay_id)["state"] == "off", "wire command did not turn relay off")
        repeated, _ = self.command(wire, "/api/services/switch/turn_off", body, msg)
        check(repeated["success"] and self.commands == ["ON", "OFF"], "duplicate wire command was dispatched")
        dangerous, _ = self.command(wire, "/api/services/homeassistant/restart", {})
        template, _ = self.command(wire, "/api/template", {"template": "fixture"})
        check(dangerous["status"] == template["status"] == 403, "bridge policy did not reject protected requests")
        self.record(result_status=outcome["status"], correlation_matched=True, fixture_commands=list(self.commands),
                    duplicate_dispatches=0, verified_state="off", dangerous_status=dangerous["status"], template_status=template["status"])

        self.begin("recorder_history")
        def history():
            groups = self.cli("device", "history", self.relay_id)
            rows = [row for group in groups for row in group]
            return rows if {"on", "off"} <= {r["state"] for r in rows} else None
        rows = until(history, "recorder did not return both observed states", 35)
        check(all(r["entity_id"] == self.relay_id for r in rows), "history leaked an unrelated entity")
        self.record(rows=len(rows), states=[r["state"] for r in rows], recorder_api=True)

        self.begin("presence_heartbeat")
        t1, beat1 = wire.find(self.prefix + "presence", lambda p, retained: not retained and p["status"] == "online",
                              seconds=42)
        t2, beat2 = wire.find(self.prefix + "presence",
                              lambda p, retained: not retained and p["status"] == "online" and p["ts"] != beat1["ts"],
                              t1, seconds=42)
        elapsed = t2 - t1
        check(25 <= elapsed <= 35, "heartbeat outside 30-second interval tolerance")
        self.record(live_heartbeats=2, arrival_interval_s=round(elapsed, 3), first=beat1["ts"], second=beat2["ts"])

    def targets(self):
        self.begin("targets_authorization_and_exit_codes")
        url = f"http://127.0.0.1:{self.control}"
        auth = self.private("daemon")
        misuse = self.cli("unknown-test-verb", want=2)
        missing = self.cli("target", "add", "fixture", url, want=3)
        self.cli("target", "add", "fixture", url, "--stdin", data={"token": auth["read_only"]})
        self.cli("target", "use", "fixture")
        listed = self.cli("target", "list")
        check(listed["active"] == "fixture" and listed["targets"]["fixture"]["url"] == url, "target selection failed")
        check(self.cli("status")["pid"] == self.pid, "target did not resolve to the gateway")
        remote = self.cli("device", "call", self.relay_id, "switch.turn_on", want=3)
        self.cli("target", "use", "local")
        self.cli("target", "remove", "fixture")
        denied = self.cli("device", "call", self.relay_id, "switch.turn_on", "--read-only", want=3)
        check(self.commands == ["ON", "OFF"], "read-only operation reached simulated device")
        # Hold a loopback port without listening to guarantee a local refusal.
        with socket.socket() as s:
            s.bind(("127.0.0.1", 0))
            unreachable = f"http://127.0.0.1:{s.getsockname()[1]}"
            self.cli("target", "add", "offline", unreachable, "--stdin", data={"token": "fixture-offline-token"})
            self.cli("target", "use", "offline")
            offline = self.cli("status", want=4)
        self.cli("target", "use", "local")
        self.cli("target", "remove", "offline")
        check(self.cli("target", "list")["targets"] == {}, "fixture targets remain")
        self.record(exit_codes=[0, 2, 3, 4], usage=misuse, auth=missing, remote_read_only=remote,
                    local_read_only=denied, unavailable=offline, target_actions=["add", "use", "list", "remove"])

    def backup(self):
        self.begin("backup_archive_and_restore")
        self.scan_container_logs()
        marker = self.home / "engine" / "m1-restore-probe.txt"
        marker.write_bytes(b"snapshot\n")
        result = self.cli("backup", "create")
        items = self.cli("backup", "list")
        check(len(items) == 1 and items[0]["id"] == result["id"], "backup listing disagrees with create")
        archive = self.home / "backups" / result["file"]
        import gzip
        with gzip.open(archive, "rb") as compressed:
            while compressed.read(1024 * 1024):
                pass  # Read through gzip CRC and length checks, even past tar EOF.
        with tarfile.open(archive, mode="r:gz") as tar:
            names = {m.name.rstrip("/") for m in tar}
            check(all(not m.issym() and not m.islnk() and not m.name.startswith("/") and ".." not in m.name.split("/")
                      for m in tar.getmembers()), "unsafe tar member")
        required = {"config.json", "targets.json", "private/engine.json", "private/daemon.json", "private/mqtt.json",
                    "deploy/compose.base.yml", "engine/configuration.yaml", "engine/m1-restore-probe.txt"}
        check(required <= names and any(n.startswith("mosquitto/") for n in names), "incomplete unified archive")
        check(not any(n.startswith("backups/") or "__pycache__" in n.split("/") for n in names), "cache in snapshot")
        replay_key = uuid.uuid4().hex
        wire = self.reconnected_wire()
        before = len(self.commands)
        body = {"entity_id": self.relay_id}
        executed, _ = self.command(wire, "/api/services/switch/turn_on", body, operation=replay_key)
        check(executed["success"] and self.commands[before:] == ["ON"], "post-snapshot command lacked fixture readback")
        marker.write_bytes(b"after-backup\n")
        self.cli("backup", "restore", result["id"], want=3)
        check(marker.read_bytes() == b"after-backup\n", "unconfirmed restore changed gateway")
        binding = self.home / "private" / "seenzus-binding.json"
        check(binding.is_file() and (binding.parent / "connector-operations.db").is_file(),
              "missing live binding or operation journal before restore")
        binding.write_bytes(b"{")
        self.cli("backup", "restore", result["id"], "--yes")
        check(marker.read_bytes() == b"snapshot\n", "restore did not restore the original bytes")
        until(lambda: self.cli("doctor")["checks"]["engine_api"] == "ready", "restored engine not ready")
        self.await_pool()
        restored = self.await_inventory(lambda rows: len(rows) == 2 and
                                        {e["id"] for d in rows for e in d["entities"]} == self.ids,
                                        "restored device registry not ready")
        check({e["id"] for d in restored for e in d["entities"]} == self.ids, "restored device registry mismatch")
        wire = self.reconnected_wire()
        after_restore = len(self.commands)
        repeated, _ = self.command(wire, "/api/services/switch/turn_on", body, operation=replay_key)
        check(repeated["success"] and len(self.commands) == after_restore, "old snapshot replayed an executed physical command")
        distinct, _ = self.command(wire, "/api/services/switch/turn_off", body, operation=uuid.uuid4().hex)
        check(distinct["success"] and self.commands[after_restore:] == ["OFF"],
              "post-restore wire replay observation lacked a positive physical control")
        with archive.open("rb") as f:
            archive_digest = hashlib.file_digest(f, "sha256").hexdigest()
        self.record(archive_count=len(items), archive_bytes=archive.stat().st_size, members=len(names), gzip_crc_valid=True,
                    archive_sha256=archive_digest,
                    snapshot_includes=sorted(required), restored_marker=True, restored_devices=len(restored),
                    restore_without_yes_exit=3, corrupt_binding_replaced=True, restored_engine_ready=True, post_snapshot_operation_preserved=True,
                    restored_replay_dispatches=0, fresh_post_restore_dispatches=1)

    def reconnected_wire(self):
        self.await_pool()
        until(lambda: self.cli("connector", "status")["connected"], "connector did not reconnect to restored broker")
        check(self.sim.ready.wait(15), "simulated relay did not reconnect")
        return self.add_bus(self.auth, [self.prefix + "#"])

    def offline_unbind(self):
        self.begin("offline_unbind_and_retained_cleanup")
        broker = self.container_id("mosquitto")
        self.docker("stop", "--time", "6", broker)
        try:
            until(lambda: not self.cli("connector", "status")["connected"], "connector did not observe broker outage")
            code = self.cli("connector", "unbind", want=4)
            st = self.cli("connector", "status")
            check(code == "cleanup_pending" and st["bound"] and st["pending_cleanup"] and not st["connected"],
                  "offline unbind lost its cleanup obligation")
        finally:
            self.docker("start", broker)
        until(lambda: not self.cli("connector", "status")["bound"], "pending retained cleanup did not finish", 50)
        st = self.cli("connector", "unbind")
        check(not st["bound"] and not st["pending_cleanup"], "completed cleanup state was not durable")
        fence = self.base + "/test-fence"
        new = self.add_bus(self.auth, [self.prefix + "#", fence])
        new.publish(fence, {"fence": True})
        new.find(fence, lambda p, _: p["fence"])
        time.sleep(.5)
        with new.lock:
            retained = [topic for _, topic, r, _ in new.messages if r and topic.startswith(self.prefix)]
        check(not retained, "removed connector was still visible to a new subscriber")
        self.record(offline_exit=4, code=code, pending_survived=True, online_retry_exit=0, retained_topics=0)

    def partial_shutdown(self):
        self.cli("service", "disable", "mosquitto")
        disabled = self.cli("backup", "create")
        check((self.home / "mosquitto").is_dir(), "disabled broker data was lost")
        self.cli("service", "enable", "mosquitto")
        self.begin("backup_with_only_broker_running")
        self.docker("stop", "--time", "8", self.container_id("seenzus-gateway-engine"))
        self.cli("backup", "create")
        running = self.docker("ps", "--filter", "label=com.docker.compose.project=" + self.project,
                              "--format", '{{.Label "com.docker.compose.service"}}').splitlines()
        check(running == ["mosquitto"], "cold snapshot failed to restore the original partial service set")
        self.record(before=["mosquitto"], after_snapshot=running)
        self.interrupted_backup()
        self.begin("broker_only_restore_of_disabled_snapshot")
        self.cli("backup", "restore", disabled["id"], "--yes")
        running = self.docker("ps", "--filter", "label=com.docker.compose.project=" + self.project,
                              "--format", '{{.Label "com.docker.compose.service"}}').splitlines()
        check(running == ["seenzus-gateway-engine"], "restore ignored snapshot service settings")
        check((self.home / "mosquitto").is_dir() and not self.private("services")["mosquitto"]["enabled"],
              "disabled broker state or retained data was lost")
        self.record(before=["mosquitto"], after_restore=running, broker_enabled=False, retained_data=True)
        self.await_pool()

    def interrupted_backup(self):
        self.begin("interrupted_broker_only_backup")
        old_pid = self.cli("status")["pid"]
        check(old_pid == self.pid, "fixture daemon identity changed")
        journal = self.home / "runtime/private/backup-runtime.json"
        check(not journal.exists(), "previous lifecycle transaction is still active")
        scratch = self.home / "engine/m1-interruption-test.bin"
        with scratch.open("xb") as f:
            for _ in range(64):
                f.write(os.urandom(1024 * 1024))
        backup_dir = self.home / "backups"
        before = set(backup_dir.glob(".snapshot-*"))
        p = subprocess.Popen([self.bin, "backup", "create", "--json"], stdin=subprocess.DEVNULL,
                             stdout=subprocess.PIPE, stderr=subprocess.PIPE, env=self.env, cwd=ROOT)
        try:
            def writing():
                if not journal.exists():
                    return False
                for file in set(backup_dir.glob(".snapshot-*")) - before:
                    try:
                        if file.stat().st_size > 32768:
                            return True
                    except FileNotFoundError:
                        continue
                return False
            until(writing, "an in-progress signed snapshot and lifecycle journal were not observed", 45)
            plan = json.loads(journal.read_text(encoding="utf-8"))
            check(plan["services"] == ["mosquitto"], "incorrect pre-stop lifecycle journal")
            check(not self.docker("ps", "-q", "--filter", "label=com.docker.compose.project=" + self.project),
                  "fixture containers were not stopped before killing the daemon")
            check(journal.is_file() and p.poll() is None, "crash injection missed the archive write window")
            kill_fixture_daemon(old_pid, self.bin)
            out, err = p.communicate(timeout=15)
            self.output_chunks.append(out + err)
            self.no_leak()
            check(p.returncode != 0, "interrupted backup appeared to succeed")
        finally:
            if p.poll() is None:
                p.kill()
                p.communicate()
            scratch.unlink(missing_ok=True)
        check(journal.exists(), "interrupted lifecycle did not retain its journal")
        self.restarted = subprocess.Popen([self.bin, "daemon", "--json"], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE,
                                          stderr=subprocess.PIPE, env=self.env, cwd=ROOT,
                                          creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        self.pid = self.restarted.pid
        def recovered():
            check(self.restarted.poll() is None, "recovery daemon exited")
            return not journal.exists()
        until(recovered, "recovery daemon did not complete its journal", 55)
        status = self.cli("status")
        check(status["pid"] == self.pid and not status["runtime_recovery_pending"], "recovery status disagrees with journal")
        live = self.docker("ps", "--filter", "label=com.docker.compose.project=" + self.project,
                           "--format", '{{.Label "com.docker.compose.service"}}').splitlines()
        check(live == ["mosquitto"], "recovery started a previously stopped service")
        check(set(backup_dir.glob(".snapshot-*")) == before, "recovery retained an unfinished snapshot")
        self.record(source_services=plan["services"], interrupted_while_writing=True, before_kill_running_services=[],
                    new_daemon_authenticated=True, restored_exact_services=live, journal_removed=True,
                    unpublished_snapshot_removed=True)

    def scan_container_logs(self):
        label = "label=com.docker.compose.project=" + self.project
        containers = self.docker("ps", "-q", "--filter", label).split()
        check(len(containers) == 2, "unexpected fixture container count")
        for cid in containers:
            cp = self.proc(["docker", "logs", cid])
            check(cp.returncode == 0, "fixture log collection failed")
            check(not any(s in cp.stdout or s in cp.stderr for s in self.secret),
                  "protected credential appeared in container logs")
        self.report["container_log_leak_scan"] = {"containers": len(containers), "known_values_found": 0}
        self.save()

    def cleanup(self):
        for bus in reversed(self.buses):
            bus.close()
        down = self.proc([self.bin, "down", "--target", "local", "--json"])
        self.output_chunks.append(down.stdout + down.stderr)
        if self.restarted:
            out, err = self.restarted.communicate(timeout=20)
            self.output_chunks.append(out + err)
        self.no_leak()
        label = "label=com.docker.compose.project=" + self.project
        for listcmd, rmcmd in [(("ps","-aq"), ("rm","-f")), (("network","ls","-q"), ("network","rm")),
                               (("volume","ls","-q"), ("volume","rm"))]:
            ids = self.docker(*listcmd, "--filter", label).split()
            if ids:
                self.docker(*rmcmd, *ids)
            check(not self.docker(*listcmd, "--filter", label), "fixture Compose resources remained")
        def closed():
            with socket.socket() as s:
                s.settimeout(.4)
                return s.connect_ex(("127.0.0.1", self.control)) != 0
        until(closed, "daemon listener still active", 12)
        image = self.docker("image", "inspect", "--format", "{{.Id}}", "seenzus-gateway-engine:2026.12.2")
        check(self.work.parent == OUTPUT.resolve() and self.work.name.startswith("m1-verify-")
              and self.work.is_dir() and not self.work.is_symlink(), "unexpected fixture cleanup scope")
        shutil.rmtree(self.work)
        check(not self.work.exists(), "fixture directory remains")
        self.report["cleanup"] = {"containers": 0, "volumes": 0, "networks": 0, "daemon_listener_closed": True,
                                  "work_directory_removed": True, "down_exit": down.returncode, "retained_image": image,
                                  "cli_output_leak_scan": "passed"}
        self.save()


def note_failure(run, exc):
    reason = str(exc) if isinstance(exc, Failure) else type(exc).__name__
    run.report.update(failure_stage=run.stage, reason=reason)
    run.save()
    print(run.stage, reason, flush=True)


def finish(run, failed=False):
    try:
        if not failed:
            run.connector()
            run.targets()
            run.backup()
            run.offline_unbind()
            run.partial_shutdown()
    except Exception as exc:
        note_failure(run, exc)
        failed = True
    try:
        run.cleanup()
    except Exception as exc:
        run.report["cleanup_error"] = str(exc) if isinstance(exc, Failure) else type(exc).__name__
        failed = True
    run.report["complete"] = not failed
    if not failed:
        run.report["active_stage"] = "complete"
    run.report["finished_utc"] = datetime.now(timezone.utc).isoformat()
    run.save()
    print(run.out.name, "FAIL" if failed else "PASS", flush=True)
    return int(failed)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--binary", default=OUTPUT / "bin" / ("seenzus-gateway.exe" if os.name == "nt" else "seenzus-gateway"))
    parser.add_argument("--report", default="m1-e2e.json",
                        choices=["m1-e2e.json", "m1-e2e-review-candidate.json", "m1-e2e-rerun.json", "m1-e2e-final.json", "m1-e2e-m1-commit.json"])
    run = Run(parser.parse_args())
    try:
        run.start()
        run.devices()
        run.cli_switch()
    except Exception as exc:
        note_failure(run, exc)
        return finish(run, True)
    return finish(run)


if __name__ == "__main__":
    sys.exit(main())
