"""Exercise unsigned release binaries in a marked sandbox, without host runtimes."""
import hashlib
from http.server import BaseHTTPRequestHandler, HTTPServer
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
import threading
import unittest
from zipfile import ZipFile

sys.path.insert(0, str(Path(__file__).resolve().parent))
import check_compliance as policy
import engine_packages
import platform_runtimes


def payload(target):
    fixture = target.encode("ascii")
    platform = target.split("-")[0]
    # Windows imports this tar directly as rootfs.tar, without another wrapper.
    files = {
        "linux": {"bin/podman": fixture},
        "darwin": {"bin/limactl": fixture, "base.img": fixture},
        "windows": {"usr/bin/podman": fixture,
                    "etc/wsl.conf": (b"[automount]\nenabled=false\nmountFsTab=false\n"
                                     b"[interop]\nenabled=false\nappendWindowsPath=false\n"
                                     b"[gpu]\nenabled=false\n[boot]\nsystemd=true\n")},
    }[platform]
    stream = io.BytesIO()
    with tarfile.open(fileobj=stream, mode="w") as archive:
        for name, data in files.items():
            info = tarfile.TarInfo(name)
            info.mode = 0o755 if "bin/" in name else 0o644
            info.size = len(data)
            archive.addfile(info, io.BytesIO(data))
    return stream.getvalue()


class Doctor(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def do_POST(self):
        private = self.server.data / "private" / "daemon.json"
        auth = json.loads(private.read_bytes())
        cfg = json.loads((self.server.data / "config.json").read_bytes())
        if (self.path != "/v1/doctor" or self.headers.get("Authorization") != "Bearer " + auth["read_only"]
                or self.headers.get("X-seenzus-gateway-Read-Only") != "1"):
            self.send_error(403)
            return
        self.server.calls += 1
        data = {name: cfg[name] for name in ("install_id", "runtime_backend", "runtime_generation")}
        data.update(engine={"managed": True}, pool={"ready": True}, runtime_recovery_pending=False,
                    checks={"engine_api": "ready", "control_api": "ready", "safe_mode": False, "recovery_mode": False})
        self.send_response(200)
        self.end_headers()
        self.wfile.write(json.dumps({"ok": True, "data": data}).encode())


class NativeArtifacts(unittest.TestCase):
    def test_real_archive(self):
        image = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64
        inventory = (f"# index\t{image.split('@')[-1]}\n".encode() + b"".join(
            engine_packages.section(a, "sha256:" + "b" * 64, b"demo\t1\tdemo\t1\n")
            for a in engine_packages.ARCHES))
        payloads = {target: payload(target) for target in policy.TARGETS}
        records = {target: {"sha256": hashlib.sha256(content).hexdigest(), "bytes": len(content),
                            "sources": [f"https://example.invalid/{target}/runtime.tar"]}
                   for target, content in payloads.items()}
        env = {k: v for k, v in os.environ.items()
               if not k.upper().startswith(("SEENZUS_", "OTA_", "DOCKER_", "CONTAINER_"))}
        policy.OUTPUT.mkdir(parents=True, exist_ok=True)
        with TemporaryDirectory(dir=policy.OUTPUT) as folder, TemporaryDirectory() as isolated:
            root = Path(folder).resolve()
            packages = root / engine_packages.NAME
            packages.write_bytes(inventory)
            manifest = root / "runtimes.json"
            manifest.write_bytes(json.dumps(records).encode())
            subprocess.run([sys.executable, "-B", "scripts/release.py", "--output", str(root),
                            "--engine-image", image, "--engine-packages", str(packages),
                            "--runtime-manifest", str(manifest), "--runtime-manifest-sha256", policy.sha(manifest.read_bytes()),
                            "--installer-output", str(root / "installers")],
                           cwd=policy.ROOT, check=True, env=env, stdin=subprocess.DEVNULL)
            doc = json.loads((root / "release" / "manifest.json").read_bytes())
            self.assertEqual(doc["runtimes"], records)
            target = "-".join(subprocess.check_output(["go", "env", "GOHOSTOS", "GOHOSTARCH"],
                                                        text=True, env=env).split())
            self.assertIn(target, policy.TARGETS)
            archive = platform_runtimes.archive(doc["version"], target)
            self.assertEqual(doc["targets"][target]["archive"], archive)
            inner = "seenzus-gateway.exe" if target.startswith("windows") else "seenzus-gateway"
            binary = Path(isolated).resolve() / inner
            with ZipFile(root / "installers" / archive) as bundle:
                self.assertEqual(json.loads(bundle.read("runtime-manifest.json")), {target: records[target]})
                binary.write_bytes(bundle.read(inner))
            self.assertEqual(policy.sha(binary.read_bytes()), doc["targets"][target]["sha256"])
            binary.chmod(0o700)
            for desktop in (False, True):
                self.exercise(binary, env.copy(), target, desktop, payloads[target], records[target]["sha256"])

    def exercise(self, binary, env, target, desktop, content, digest):
        sandbox = binary.parent / ("seenzus-gateway-m3-desktop" if desktop else "seenzus-gateway-m3-agent")
        sandbox.mkdir(mode=0o700)
        (sandbox / ".seenzus-gateway-sandbox").write_bytes(b"isolated-seenzus-gateway-install")
        cache = sandbox / "bin" / "seenzus-gateway.exe.install.json.runtime"
        cache.mkdir(mode=0o700, parents=True)
        (cache / digest).write_bytes(content)
        (cache / digest).chmod(0o600)
        with HTTPServer(("127.0.0.1", 0), Doctor) as server:
            server.data = sandbox / "data"
            server.calls = 0
            address = f"127.0.0.1:{server.server_port}"
            env.update(SEENZUS_GATEWAY_LISTEN=address, SEENZUS_GATEWAY_HOME=str(server.data))
            worker = threading.Thread(target=server.serve_forever, daemon=True)
            worker.start()
            try:
                cmd = [str(binary), "install", "--sandbox", str(sandbox), "--no-hosts", "--yes", "--json"]
                if desktop:
                    cmd.append("--open")
                result = subprocess.run(cmd, env=env, cwd=sandbox, capture_output=True, timeout=60)
                envelope = json.loads(result.stdout)
                self.assertEqual(result.returncode, 0, (envelope.get("error") or {}).get("code"))
                data = envelope["data"]
                self.assertEqual(data["runtime_backend"], {"windows": "wsl2", "darwin": "lima-vz",
                                                           "linux": "podman"}[target.split("-")[0]])
                self.assertEqual(data["runtime_sha256"], digest)
                self.assertEqual(server.calls, 1)
                self.assertEqual(data.get("sandbox_web"), "http://" + address + "/" if desktop else None)
                state = json.loads((cache / "private" / "deployment.json").read_bytes())
                self.assertEqual((state["Phase"], state["Active"]), ("ready", digest))
                print(target, "desktop" if desktop else "agent", "authenticated doctor, committed, Web intent verified")
            finally:
                server.shutdown()
                worker.join()


if __name__ == "__main__":
    unittest.main(testRunner=unittest.TextTestRunner(stream=sys.stdout, verbosity=2))
