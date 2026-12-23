"""Verify non-root backup/restore on a native ext4 Docker volume.

Run after sourcing output/m0-m1/go-env.ps1. Requires a rootful local Linux
Docker daemon (including Docker Desktop), the M0 images and the Go toolchain.
Only the host harness invokes Docker; no container receives its socket.
"""
import json
import os
import re
from pathlib import Path
import subprocess
import tempfile
import uuid

ROOT = Path(__file__).resolve().parents[1]
OUTPUT = ROOT / "output/m0-m1"
OWNER = "27193:27193"
TARGET = "28714:28715"
ENGINE = "seenzus-gateway-engine:2026.12.2"
BROKER = "eclipse-mosquitto:2"


def main():
    prefix = "seenzus-gateway-native-" + uuid.uuid4().hex[:10]
    volume = prefix + "-data"
    target_volume = prefix + "-migrated"
    env = dict(os.environ, SEENZUS_GATEWAY_DATA_OWNER=OWNER)
    records = []

    def command(args, quiet=False):
        result = subprocess.run(args, cwd=ROOT, env=env, capture_output=True, text=True,
                                errors="replace", timeout=220)
        if result.returncode:
            # Keep diagnostics from containers and client payloads out of the artifact.
            output = result.stdout + result.stderr
            line = re.search(r"native_linux_test\.go:\d+", output)
            cause = next((s for s in ["permission denied","operation not permitted","wrong owner", "file exists",
                                       "no such file or directory", "unexpected permissions"] if s in output), "")
            raise RuntimeError(f"{args[0]} {args[1]} returned {result.returncode} {line[0] if line else ''} {cause}")
        return result.stdout.strip()

    security = command(["docker", "info", "--format", "{{json .SecurityOptions}}"])
    if "rootless" in security:
        raise RuntimeError("rootful Docker is required for this fixture")
    report = {"uid_gid": OWNER, "target_uid_gid": TARGET, "storage": "two isolated native Linux Docker volumes",
              "rootful": True, "runtime_socket_mounted": False, "steps": records}
    with tempfile.TemporaryDirectory(dir=OUTPUT, prefix=prefix) as tmp:
        tools = Path(tmp)
        binary = tools / "service.test"
        previous = env.copy()
        env.update(GOOS="linux", GOARCH="amd64", CGO_ENABLED="0")
        command(["go", "test", "-c", "-o", str(binary), "./internal/service"])
        env.clear()
        env.update(previous)
        service_file = tools / "fixture.json"
        def data_mount(path, dest):
            return {"type": "volume", "source": "fixture", "target": dest,
                    "volume": {"subpath": path, "nocopy": True}}
        def select_volume(name):
            service_file.write_text(json.dumps({
                "services": {"seenzus-gateway-engine": {"volumes": [data_mount("engine", "/config")]},
                             "mosquitto": {"volumes": [data_mount("mosquitto", "/mosquitto/data")]}},
                "volumes": {"fixture": {"external": True, "name": name}}}), encoding="utf-8")
        select_volume(volume)
        # Clear published ports in a final Compose overlay. All local protocol
        # probes join the service namespace and connect to its loopback only.
        ports = tools / "ports.yml"
        ports.write_text("services:\n  seenzus-gateway-engine:\n    ports: !reset []\n  mosquitto:\n    ports: !reset []\n", encoding="utf-8")
        compose = ["docker", "compose", "-p", prefix]
        for p in [ROOT/"deploy/compose.base.yml", ROOT/"deploy/compose.owner-engine.yml",
                  ROOT/"deploy/compose.mosquitto.yml", ROOT/"deploy/compose.owner-mosquitto.yml",
                  service_file, ports]:
            compose += ["-f", str(p)]

        def fixture(phase, network="none", broker_mount=False, user=None):
            cmd = ["docker", "run", "--rm", "--network", network, "--user", user or env["SEENZUS_GATEWAY_DATA_OWNER"],
                   "--mount", "type=volume,src="+active_volume+",dst=/gateway,volume-nocopy",
                   "--mount", "type=bind,src="+str(binary)+",dst=/fixture.test,readonly",
                   "-e", "SEENZUS_GATEWAY_LINUX_PHASE="+phase]
            if broker_mount:
                cmd += ["--mount", "type=volume,src="+active_volume+
                        ",dst=/mosquitto/data,volume-subpath=mosquitto,volume-nocopy"]
            cmd += ["--entrypoint", "/fixture.test", BROKER, "-test.run=^TestLinuxOwnerBackup$"]
            command(cmd)
            records.append(phase)
            print(phase, "passed", flush=True)

        created = []
        active_volume = volume
        try:
            for name in [volume, target_volume]:
                command(["docker", "volume", "create", name])
                created.append(name)
            command(["docker", "run", "--rm", "--network", "none", "--mount",
                     "type=volume,src="+volume+",dst=/gateway,volume-nocopy",
                     "--entrypoint", "chown", BROKER, OWNER, "/gateway"])
            fixture("prepare")
            fixture("passwords", broker_mount=True)
            command(compose+["up", "-d"])
            for name in ["seenzus-gateway-engine", "mosquitto"]:
                cid = command(compose+["ps", "-q", name])
                if command(["docker", "inspect", "--format", "{{.Config.User}}", cid]) != OWNER:
                    raise RuntimeError("unexpected container uid")
                if name == "seenzus-gateway-engine":
                    fixture("onboard", "container:"+cid)
                else:
                    fixture("publish", "container:"+cid)
            command(compose+["down"])
            fixture("backup")
            command(compose+["up", "-d", "--no-deps", "mosquitto"])
            fixture("read", "container:"+command(compose+["ps", "-q", "mosquitto"]))
            command(compose+["down"])

            # Simulate the operator transferring only the restricted backup store.
            # The root helper gives the store to the new user; it never extracts
            # or adjusts the ownership of the content restored by the gateway.
            active_volume = target_volume
            select_volume(target_volume)
            env["SEENZUS_GATEWAY_DATA_OWNER"] = TARGET
            command(["docker", "run", "--rm", "--network", "none", "--mount",
                     "type=volume,src="+target_volume+",dst=/gateway,volume-nocopy",
                     "--entrypoint", "chown", BROKER, TARGET, "/gateway"])
            fixture("prepare")
            command(["docker", "run", "--rm", "--network", "none",
                     "--mount", "type=volume,src="+volume+",dst=/old,readonly,volume-nocopy",
                     "--mount", "type=volume,src="+target_volume+",dst=/gateway,volume-nocopy",
                     "--entrypoint", "sh", BROKER, "-ec",
                     'cp -Rp /old/backups /gateway/; chown -R "$1" /gateway/backups',
                     "migrate-store", TARGET])
            fixture("migrate")
            fixture("source-denied", user=OWNER)
            command(compose+["up", "-d"])
            for name, phase in [("seenzus-gateway-engine", "verify-restored-token"), ("mosquitto", "read")]:
                cid = command(compose+["ps", "-q", name])
                if command(["docker", "inspect", "--format", "{{.Config.User}}", cid]) != TARGET:
                    raise RuntimeError("service did not run as the migrated identity")
                fixture(phase, "container:"+cid)
            report["cross_uid"] = {"migrated": True, "wrong_signing_key_rejected": True,
                                   "source_uid_denied": True, "private_modes_preserved": True,
                                   "privileged_bits_removed": True, "original_engine_token_worked": True,
                                   "retained_mqtt_state_recovered": True}
        finally:
            try:
                command(compose+["down", "--remove-orphans"])
            finally:
                if created:
                    command(["docker", "volume", "rm", *created])
    report["cleanup"] = True
    report["passed"] = True
    (OUTPUT/"m1-linux-owner.json").write_text(json.dumps(report, indent=2)+"\n", encoding="utf-8")


if __name__ == "__main__":
    main()
