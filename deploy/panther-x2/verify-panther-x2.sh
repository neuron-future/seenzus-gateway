#!/bin/sh
set -eu
umask 077
PATH=/usr/sbin:/usr/bin:/sbin:/bin:/usr/local/bin
export PATH
case "$(uname -s):$(uname -m)" in Linux:aarch64|Linux:arm64) ;; *) echo 'FAIL: Linux ARM64 required' >&2; exit 1;; esac
exec python3 -ISB - "$@" <<'PY'
import argparse, hashlib, http.client, json, os, re, shutil, stat, subprocess, sys, time
from pathlib import Path
from urllib.parse import urlsplit

parser = argparse.ArgumentParser(prog="verify-panther-x2.sh", allow_abbrev=False)
parser.add_argument("--soak", type=int, default=0)
parser.add_argument("--base-url", default="http://127.0.0.1:9792")
parser.add_argument("--seenzus-gateway-bin", default="/usr/local/bin/seenzus-gateway")
parser.add_argument("--no-systemd", action="store_true")
args = parser.parse_args()
if not 0 <= args.soak <= 604800:
    parser.error("--soak must be 0..604800 seconds")
root = Path("/var/lib/seenzus-gateway")
binary = Path(args.seenzus_gateway_bin)
image = "seenzus-gateway-engine:2026.12.2"
env = dict(PATH=os.environ["PATH"], HOME="/root", SEENZUS_GATEWAY_HOME=str(root), LC_ALL="C")
if args.no_systemd and os.environ.get("SEENZUS_GATEWAY_EXTERNAL_ENGINE") == "1":
    env["SEENZUS_GATEWAY_EXTERNAL_ENGINE"] = "1"
warnings = 0


def warn(message):
    global warnings
    warnings += 1
    print("WARN:", message)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def run(*cmd):
    return subprocess.check_output(cmd, env=env, timeout=30, stderr=subprocess.DEVNULL).decode().strip()


def cli(*cmd):
    response = json.loads(run(binary, *cmd, "--target", "local", "--json"))
    require(response["ok"] is True, "local command failed")
    return response["data"]


def dashboard(version):
    url = urlsplit(args.base_url)
    require(url.scheme == "http" and url.hostname in ("localhost", "127.0.0.1", "::1")
            and url.username is None and not url.query and not url.fragment and url.path in ("", "/"),
            "expected loopback HTTP origin")
    conn = http.client.HTTPConnection(url.hostname, url.port or 80, timeout=8)
    try:
        conn.request("GET", "/")
        res = conn.getresponse()
        require(res.status == 200 and b"<title>seenzus-gateway" in res.read(1048576), "dashboard is unavailable")
        rules = {}
        for rule in res.getheader("Content-Security-Policy", "").split(";"):
            parts = rule.split()
            if parts:
                require(parts[0] not in rules and parts[1:] and set(parts[1:]) <= {"'none'", "'self'", "blob:"},
                        "unexpected CSP source")
                rules[parts[0]] = parts[1:]
        require(rules.get("default-src") == ["'none'"] and rules.get("img-src") == ["'self'", "blob:"]
                and rules.get("connect-src") == ["'self'"], "missing dashboard CSP")
        conn.request("GET", "/api/v1/health")
        res = conn.getresponse()
        require(res.status == 200, "health endpoint unavailable")
        health = json.loads(res.read(4096))
        require(health["ready"] is True and health["version"] == version,
                "gateway not ready or installed version differs")
    finally:
        conn.close()


def check_journal():
    kit = Path("/etc/systemd/journald.conf.d/60-seenzus-gateway-panther-x2.conf")
    if not kit.is_file() or kit.resolve() != kit:
        warn("journal limits not found")
        return
    if not shutil.which("systemd-analyze"):
        warn("journal kit file present; merged limits not verified (systemd-analyze unavailable)")
        return
    try:
        merged = run("systemd-analyze", "cat-config", "systemd/journald.conf")
    except (OSError, subprocess.SubprocessError):
        warn("cannot verify merged journal limits")
        return
    section, values = "", {}
    for line in merged.splitlines():
        line = line.strip()
        if not line or line.startswith(("#", ";")):
            continue
        if line.endswith("\\"):
            warn("cannot verify continued journal directives")
            return
        if line.startswith("["):
            section = line
        elif section == "[Journal]" and "=" in line:
            key, value = line.split("=", 1)
            values[key.strip()] = value.strip()
    expected = dict(line.split("=", 1) for line in kit.read_text().splitlines()
                    if line.startswith(("Storage=", "RuntimeMaxUse=", "SystemMaxUse=", "SyncIntervalSec=")))
    if expected not in ({"Storage": "volatile", "RuntimeMaxUse": "64M"},
                        {"Storage": "persistent", "SystemMaxUse": "64M", "RuntimeMaxUse": "32M",
                         "SyncIntervalSec": "10m"}) or not expected.items() <= values.items():
        warn("merged journal limits differ from kit settings")
    else:
        print("PASS: merged journal limits")


def diagnostics():
    ram = Path("/proc/meminfo").read_text().splitlines()[0]
    free = shutil.disk_usage(root).free / 2**30
    print(ram, "eMMC/data free GiB=%.2f" % free)
    if free < 3:
        warn("less than 3 GiB available")
    if not list(Path("/sys/block").glob("zram*")):
        warn("ZRAM not detected")
    for path in Path("/sys/class/thermal").glob("thermal_zone*/temp"):
        try:
            print(path.parent.name, int(path.read_text()) / 1000, "C")
        except (OSError, ValueError):
            warn("temperature unavailable")
    for item, path in (("AP6212A firmware", "lib/firmware/brcm/brcmfmac43430*"),
                       ("Wi-Fi", "sys/class/net/*/wireless"), ("Bluetooth", "sys/class/bluetooth/hci*")):
        if list(Path("/").glob(path)):
            print("PASS:", item)
        else:
            warn(item + " not detected")
    if not args.no_systemd:
        require(run("systemctl", "is-active", "seenzus-gateway.service") == "active", "service inactive")
        require(not run("systemctl", "show", "seenzus-gateway.service", "-p", "DropInPaths", "--value"), "unexpected drop-in")
        try:
            print("avahi-daemon", run("systemctl", "is-active", "avahi-daemon"))
        except subprocess.CalledProcessError:
            warn("avahi-daemon inactive")
    check_journal()
    path = Path("/etc/docker/daemon.json")
    if path.is_file() and path.resolve() == path:
        settings = json.loads(path.read_bytes())
        if not settings.get("live-restore") or settings.get("log-opts", {}).get("max-size") != "10m" or \
                settings.get("log-opts", {}).get("max-file") != "3":
            warn("review Docker log rotation and live-restore")
        else:
            print("PASS: Docker storage settings")
    else:
        warn("Docker settings unavailable")


def check_rotation(options):
    size = options.get("max-size") if isinstance(options, dict) else None
    count = options.get("max-file") if isinstance(options, dict) else None
    match = re.fullmatch(r"([0-9]{1,19})([kKmMgG]?)", size) if isinstance(size, str) else None
    if not match or not isinstance(count, str) or not re.fullmatch(r"[0-9]{1,19}", count):
        warn("running engine json-file max-size or max-file missing or invalid")
        return
    limit = int(match[1]) * {"": 1, "k": 1024, "m": 1024**2, "g": 1024**3}[match[2].lower()]
    total = limit * int(count)
    if total <= 0 or total > 100 * 1024**2:
        warn("running engine json-file max-size * max-file must be positive and at most 100 MiB"
             f" (configured {total} bytes)")


def container():
    if not docker:
        return None
    project = "seenzus-gateway-" + hashlib.sha256(os.fsencode(root)).hexdigest()[:12]
    cid = run("docker", "ps", "-q", "--filter", "label=com.docker.compose.project=" + project,
              "--filter", "label=com.docker.compose.service=seenzus-gateway-engine")
    require(re.fullmatch("[0-9a-f]{12,64}", cid), "expected one running managed engine")
    data, = json.loads(run("docker", "container", "inspect", cid))
    require(data["State"]["Running"] and not data["State"]["Restarting"], "engine stopped")
    running = data["Image"]
    require(re.fullmatch(r"sha256:[0-9a-f]{64}", running), "invalid running image ID")
    require(run("docker", "image", "inspect", running, "--format", "{{.Os}}/{{.Architecture}}") == "linux/arm64",
            "running engine must be linux/arm64")
    require(run("docker", "image", "inspect", image, "--format", "{{.Id}}") == running,
            "running engine image ID differs from current tag")
    log = data["HostConfig"]["LogConfig"]
    if log["Type"] == "json-file":
        check_rotation(log.get("Config"))
    return cid, data["RestartCount"], data["State"]["StartedAt"]


def go_memory(pid):
    # Runtime counters are exposed by the read-only local MCP status tool.
    calls = [
        {"id": 1, "method": "initialize", "params": {"protocolVersion": "2025-11-25",
         "clientInfo": {"name": "verify-panther-x2", "version": "1"}, "capabilities": {}}},
        {"method": "notifications/initialized"},
        {"id": 2, "method": "tools/call", "params": {"name": "seenzus_gateway_get_status", "arguments": {"section": "all"}}},
    ]
    request = "".join(json.dumps(dict(jsonrpc="2.0", **c)) + "\n" for c in calls)
    out = subprocess.check_output([binary, "mcp", "serve", "--read-only", "--target", "local"],
                                  env=env, timeout=30, input=request.encode(), stderr=subprocess.DEVNULL)
    init, reply = map(json.loads, out.splitlines())
    require(init["id"] == 1 and reply["id"] == 2 and not reply["result"]["isError"], "MCP status failed")
    data = reply["result"]["structuredContent"]
    require(data["pid"] == pid and data["memory_kind"] == "go_runtime", "unexpected memory source")
    return int(data["memory_bytes"])


def sample():
    status = cli("status")
    require(status["engine"]["managed"] is True, "engine not managed")
    pid = int(status["pid"])
    proc = Path("/proc") / str(pid)
    rss = int(re.search(r"VmRSS:\s+(\d+)", (proc / "status").read_text())[1]) * 1024
    started = (proc / "stat").read_text().rsplit(")", 1)[1].split()[19]
    memory = go_memory(pid)
    engine = container()
    print("SAMPLE pid=%d rss_bytes=%d go_bytes=%d engine_restarts=%s" %
          (pid, rss, memory, engine[1] if engine else "unavailable"), flush=True)
    return (pid, started, engine), rss, memory


try:
    require(binary.is_absolute() and binary.resolve() == binary and binary.is_file(), "expected absolute regular binary")
    for path in [binary, root / "config.json", root / "private/daemon.json"]:
        require(path.is_file() and path.resolve() == path, "missing or linked local installation")
        if os.geteuid() == 0:
            for part in (path, *path.parents):
                st = part.stat()
                require(st.st_uid == 0 and not st.st_mode & 0o022, "untrusted path: " + str(part))
    diagnostics()
    docker = shutil.which("docker")
    if docker:
        run("docker", "info")
        require(run("docker", "image", "inspect", image, "--format", "{{.Os}}/{{.Architecture}}") == "linux/arm64",
                "engine must be linux/arm64")
    elif args.no_systemd and env.get("SEENZUS_GATEWAY_EXTERNAL_ENGINE") == "1":
        warn("isolated external engine: verify image architecture and restart count from the Docker host")
    else:
        raise ValueError("Docker unavailable")
    info = json.loads(run(binary, "--help", "--json"))["data"]
    version = info["build_version"]
    require(re.fullmatch(r"[0-9]+\.[0-9]+\.[0-9]+", version), "invalid installed version")
    dashboard(version)
    print("PASS: health ready=true version=" + version)
    checks = cli("doctor")["checks"]
    require(checks["control_api"] == checks["engine_api"] == "ready" and
            not checks.get("safe_mode") and not checks.get("recovery_mode"), "doctor failed")
    if any(c.get("group") == "update" and c.get("action") == "status" for c in info["commands"]):
        update = cli("update", "status")
        require(update["current_version"] == version and update["mode"] in ("native", "notify_only"),
                "unexpected update version or mode")
        print("PASS: update status mode=" + update["mode"] + " current_version=" + version)
    else:
        print("SKIP: update status unavailable in this build")
    identity, rss, memory = sample()
    deadline = time.monotonic() + args.soak
    while (remaining := deadline - time.monotonic()) > 0:
        time.sleep(min(5, remaining))
        current, r, g = sample()
        require(current == identity, "daemon or engine restarted")
        require(r <= rss + max(rss, 64 << 20) and g <= memory + max(memory, 64 << 20), "abnormal memory growth")
        dashboard(version)
    print("PASS: seenzus-gateway ARM64, dashboard/CSP, doctor, status, soak=%ds WARN=%d FAIL=0" % (args.soak, warnings))
except (OSError, subprocess.SubprocessError, ValueError, TypeError, KeyError, IndexError, http.client.HTTPException) as err:
    sys.exit("FAIL: %s (WARN=%d FAIL=1)" % (err, warnings))
PY
