"""Provision the first engine owner with no network. Never serve an unowned store."""
import asyncio
import http.client
import json
import os
from pathlib import Path
import secrets
import signal
import subprocess
import sys
import time

CONFIG = Path("/config")
STORAGE = CONFIG / ".storage"
HANDOFF = CONFIG / ".seenzus-gateway-owner"
COMMAND = ["/bin/sh", "/usr/local/bin/seenzus-gateway-engine-entry", "python", "-m", "homeassistant", "--config", "/config"]


def owned():
    try:
        onboarding = json.loads((STORAGE / "onboarding").read_bytes())["data"]
        auth = json.loads((STORAGE / "auth").read_bytes())["data"]
    except FileNotFoundError:
        return False
    return "user" in onboarding["done"] and any(u.get("is_owner") and u.get("is_active") for u in auth["users"])


def provision():
    if os.listdir("/sys/class/net") != ["lo"]:
        raise SystemExit("Owner provisioning requires an isolated network namespace.")
    if owned():
        return
    os.umask(0o077)
    CONFIG.chmod(0o700)
    config = CONFIG / "configuration.yaml"
    if not config.exists():
        template = Path("/usr/local/share/seenzus-gateway/configuration.yaml").read_bytes()
        with config.open("xb") as f:
            f.write(template + b"\nhistory:\n")
    if not HANDOFF.exists():
        with HANDOFF.open("x") as f:
            json.dump(dict(username="seenzus-gateway", password=secrets.token_urlsafe(32)), f)
            f.flush()
            os.fsync(f.fileno())
    with os.fdopen(os.open(HANDOFF, os.O_RDONLY | os.O_NOFOLLOW)) as f:
        user = json.load(f)
    body = dict(name="seenzus-gateway", username=user["username"], password=user["password"],
                language="en", client_id="http://127.0.0.1:8123/")
    proc = subprocess.Popen(COMMAND, stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL)
    try:
        end = time.monotonic() + 180
        while proc.poll() is None and time.monotonic() < end:
            time.sleep(0.4)
            conn = http.client.HTTPConnection("127.0.0.1", 8123, timeout=15)
            try:
                conn.request("GET", "/api/onboarding")
                res = conn.getresponse()
                if res.status != 200:
                    continue
                if not any(s["step"] == "user" and not s["done"] for s in json.load(res)):
                    break
                conn.request("POST", "/api/onboarding/users", json.dumps(body), {"Content-Type": "application/json"})
                reply = conn.getresponse()
                reply.read()
                if reply.status != 200:
                    raise SystemExit("Owner creation failed.")
                # The account store is saved asynchronously after the
                # onboarding progress file. Wait for both before terminating.
                while proc.poll() is None and not owned() and time.monotonic() < end:
                    time.sleep(0.3)
                break
            except (OSError, http.client.HTTPException):
                continue
            finally:
                conn.close()
    finally:
        if proc.poll() is None:
            proc.terminate()
            try:
                proc.wait(timeout=45)
            except subprocess.TimeoutExpired:
                proc.kill()
                proc.wait()
    if not owned():
        raise SystemExit("Engine owner not persisted. Refusing to start.")


async def bridge(reader, writer):
    async def copy(src, dst):
        while data := await src.read(65536):
            dst.write(data)
            await dst.drain()
        dst.write_eof()

    upstream = None
    try:
        remote, upstream = await asyncio.open_connection("127.0.0.1", 8123)
        await asyncio.gather(copy(reader, upstream), copy(remote, writer))
    except OSError:
        pass
    finally:
        writer.close()
        if upstream:
            upstream.close()


async def serve():
    path = "/run/seenzus-gateway/engine.sock"
    os.chmod("/run/seenzus-gateway", 0o700)
    Path(path).unlink(missing_ok=True)
    old = os.umask(0o077)
    server = await asyncio.start_unix_server(bridge, path)
    os.umask(old)
    async with server:
        proc = await asyncio.create_subprocess_exec(*COMMAND)
        loop = asyncio.get_running_loop()
        for sig in (signal.SIGTERM, signal.SIGINT):
            loop.add_signal_handler(sig, proc.terminate)
        return await proc.wait()


if __name__ == "__main__":
    action = sys.argv[1]
    if action == "provision":
        provision()
    elif not owned():
        raise SystemExit("Missing owner. Run the isolated provisioner before exposing the engine.")
    elif action == "serve":
        os.execv(COMMAND[0], COMMAND)
    elif action == "socket":
        raise SystemExit(asyncio.run(serve()))
    else:
        raise SystemExit("Unknown engine action.")
