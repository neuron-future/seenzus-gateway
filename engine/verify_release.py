"""Measure the local amd64 artifacts and validate all standalone Compose profiles."""
import itertools
import json
import os
from pathlib import Path
import shutil
import subprocess
import zlib

root = Path(__file__).resolve().parents[1]
docker = shutil.which("docker") or str(Path(os.environ["LOCALAPPDATA"]) / "Programs/DockerDesktop/resources/bin/docker.exe")


def measure(image, architecture="amd64"):
    info = json.loads(subprocess.check_output([docker, "image", "inspect", image]))[0]
    assert info["Architecture"] == architecture
    with subprocess.Popen([docker, "save", image], stdout=subprocess.PIPE) as process:
        encoder = zlib.compressobj(6, wbits=31)
        size = sum(len(encoder.compress(chunk)) for chunk in iter(lambda: process.stdout.read(1 << 20), b""))
        size += len(encoder.flush())
        if process.wait():
            raise RuntimeError("docker save failed for " + image)
    return {"image": image, "id": info["Id"], "inspectBytes": info["Size"], "gzip6Bytes": size}


def compose(files, profiles=()):
    args = [docker, "compose"]
    for file in files:
        args.extend(["-f", str(root / "deploy" / ("compose." + file + ".yml"))])
    for profile in profiles:
        args.extend(["--profile", profile])
    subprocess.run([*args, "config", "--quiet"], check=True)
    config = json.loads(subprocess.check_output([*args, "config", "--format", "json"]))
    for service in config["services"].values():
        service.pop("profiles", None)
    return config


def profile_matrix():
    matrix = {}
    available = ["mosquitto", "zigbee2mqtt", "matter"]
    for count in range(len(available) + 1):
        for selection in itertools.combinations(available, count):
            overlays = [p for p in available if p in selection or (p == "mosquitto" and "zigbee2mqtt" in selection)]
            split = compose(["base", *overlays])
            full = compose(["full"], selection)
            control = full["services"]["seenzus-gateway"]
            assert control["network_mode"] == "host" and control["read_only"]
            assert control["environment"]["SEENZUS_GATEWAY_EXTERNAL_ENGINE"] == "1"
            assert control["environment"]["SEENZUS_GATEWAY_LISTEN"].startswith("127.0.0.1:")
            machine = compose(["machine", *overlays], ["provision"])
            assert set(full["services"]) == set(split["services"]) | {"seenzus-gateway", "seenzus-gateway-init"}, selection
            assert set(machine["services"]) == set(split["services"]) | {"seenzus-gateway-init"}
            for stack, action in [(machine, "serve"), (full, "socket")]:
                init = stack["services"]["seenzus-gateway-init"]
                assert init["network_mode"] == "none" and not init.get("ports")
                assert init["entrypoint"] == ["python", "-I", "/guard.py", "provision"]
                runtime = stack["services"]["seenzus-gateway-engine"]
                assert runtime["entrypoint"] == ["python", "-I", "/guard.py", action]
                assert not init.get("privileged") and "docker.sock" not in json.dumps(stack)
                for spec in [init, runtime]:
                    assert any(v["target"] == "/guard.py" and v["read_only"] for v in spec["volumes"])
                    assert any(v["target"] == "/config" for v in spec["volumes"])
                for name, spec in split["services"].items():
                    if name != "seenzus-gateway-engine":
                        assert stack["services"][name] == spec, (selection, name)
            assert machine["services"]["seenzus-gateway-engine"]["ports"] == split["services"]["seenzus-gateway-engine"]["ports"]
            assert split["services"]["seenzus-gateway-engine"]["ports"][0]["host_ip"] == "127.0.0.1"
            engine = full["services"]["seenzus-gateway-engine"]
            assert not engine.get("ports") and "seenzus-gateway-net" in engine["networks"]
            assert engine["depends_on"]["seenzus-gateway-init"]["condition"] == "service_completed_successfully"
            assert any(v["target"] == "/run/seenzus-gateway" and v["read_only"] for v in control["volumes"])
            matrix[",".join(selection) or "base"] = sorted(full["services"])
    return matrix


if __name__ == "__main__":
    results = {"profiles": profile_matrix(),
               "candidate": measure("seenzus-gateway-engine:2026.12.1"),
               "baseline": measure("poc1-ha-slim:2026.12.1-v3-nofe")}
    dest = root / "output/m0-m1/release-metrics.json"
    dest.parent.mkdir(parents=True, exist_ok=True)
    dest.write_text(json.dumps(results, indent=2) + "\n", encoding="utf-8")
    print(json.dumps(results))
    assert results["candidate"]["inspectBytes"] < 700_000_000
    assert results["candidate"]["gzip6Bytes"] < 170_000_000
