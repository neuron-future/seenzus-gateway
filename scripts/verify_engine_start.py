"""Opt-in Linux smoke test on a dedicated builder. Uses only the supplied local image."""
import argparse
import re
import subprocess
import time
import uuid


def docker(*args):
    return subprocess.check_output(["docker", *args], text=True, timeout=60).strip()


def smoke(image, arch, timeout, *, restart=False):
    platform = "linux/" + arch
    if docker("image", "inspect", "--format", "{{.Os}}/{{.Architecture}}", image) != platform:
        raise ValueError("Wrong local platform")
    base = ["run", "--pull=never", "--network=none", "--platform", platform]
    user = ["--user", "1000:1000"]
    args = [*base, "--rm", *user, "--tmpfs", "/config:uid=1000,gid=1000,mode=0700"]
    entry = "/usr/local/bin/seenzus-gateway-engine-entry"
    template = "/usr/local/share/seenzus-gateway/configuration.yaml"
    modes = docker(*args, "--entrypoint", "stat", image, "-c", "%u:%g %a", entry, template)
    if modes.splitlines() != ["0:0 755", "0:0 644"]:
        raise ValueError(f"Unexpected engine file permissions {modes!r}")
    if not restart:
        return launch(args, image, platform, timeout, False)

    # A tmpfs would disappear on restart and only prove two cold boots.
    volume = "engine-test-" + uuid.uuid4().hex
    docker("volume", "create", volume)
    try:
        mounted = [*base, "--volume", volume + ":/config"]
        docker(*mounted, "--rm", "--user", "0:0", "--entrypoint", "chown", image, "1000:1000", "/config")
        return launch([*mounted, *user], image, platform, timeout, True)
    finally:
        docker("volume", "rm", volume)


def launch(args, image, platform, timeout, restart):
    start = time.monotonic()
    cid = docker(*args, "-d", image)
    if not re.fullmatch("[a-f0-9]{64}", cid):
        raise ValueError("Missing container ID")
    try:
        ready(cid, timeout, platform)
        first = time.monotonic() - start
        if restart:
            marker = "/config/.restart-check"
            docker("exec", cid, "touch", marker)
            start = time.monotonic()
            docker("restart", "--time", "30", cid)
            ready(cid, timeout, platform)
            docker("exec", cid, "test", "-f", marker)
            return {"first_seconds": first, "restart_seconds": time.monotonic() - start}
    finally:
        docker("stop", "--time", "30", cid)
        if restart:
            docker("rm", cid)


def ready(cid, timeout, platform):
    deadline = time.monotonic() + timeout
    probe = """import json, os, urllib.request
assert os.getuid() == os.getgid() == 1000
entry = os.stat('/config/configuration.yaml')
assert entry.st_uid == 1000 and entry.st_mode & 0o777 == 0o600
with urllib.request.urlopen('http://127.0.0.1:8123/api/onboarding', timeout=4) as response:
    assert response.status == 200 and any(s['step'] == 'user' for s in json.load(response))
"""
    while time.monotonic() < deadline:
        if docker("inspect", "--format", "{{.State.Running}}", cid) != "true":
            raise RuntimeError("Engine exited before ready")
        if subprocess.run(["docker", "exec", cid, "python", "-S", "-c", probe], timeout=90,
                          stderr=subprocess.DEVNULL).returncode == 0:
            print(platform, "root:root 0755/0644, UID:GID 1000:1000, onboarding ready")
            return
        time.sleep(3)
    raise TimeoutError("Engine did not reach onboarding")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image")
    parser.add_argument("arch", choices=("amd64", "arm64"))
    parser.add_argument("--timeout", type=int, default=300)
    options = parser.parse_args()
    smoke(options.image, options.arch, options.timeout)
