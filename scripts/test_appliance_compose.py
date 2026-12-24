"""Exercise real Compose against a loopback-only Docker API simulator."""
import json
import os
from pathlib import Path
import shutil
import subprocess
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

COMPOSE = shutil.which("docker-compose")
DEPLOY = Path(__file__).resolve().parents[1] / "deploy"


class EmptyDaemon(BaseHTTPRequestHandler):
    def log_message(self, *args):
        pass

    def handle_request(self):
        path = self.path.split("?")[0]
        self.server.calls.append((self.command, path))
        status, body = 200, b"[]"
        if path.endswith("/_ping"):
            body = b"OK"
        elif path.endswith("/version"):
            body = b'{"ApiVersion":"1.48","Os":"linux","Arch":"arm64"}'
        elif path.endswith("/volumes"):
            body = b'{"Volumes":[]}'
        elif path.endswith("/info"):
            body = b'{"OSType":"linux","Architecture":"aarch64"}'
        elif "/networks/" in path:
            body = json.dumps(dict(Name="offline-fixture_seenzus-gateway-net", Id="a"*64,
                                   Labels={"com.docker.compose.project": "offline-fixture",
                                           "com.docker.compose.network": "seenzus-gateway-net"})).encode()
        elif path.endswith("/containers/create") or ("/images/" in path and path.endswith("/json")):
            status, body = 404, b'{"message":"No such image: fixture"}'
        elif self.command not in ("HEAD", "GET"):
            status, body = 500, b'{"message":"unexpected write"}'
        self.send_response(status)
        self.send_header("Api-Version", "1.48")
        self.send_header("Ostype", "linux")
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        if self.command != "HEAD":
            self.wfile.write(body)

    do_HEAD = do_GET = do_POST = do_DELETE = handle_request


@unittest.skipUnless(COMPOSE, "Compose CLI unavailable")
class OfflineCompose(unittest.TestCase):
    def test_missing_after_preflight(self):
        with tempfile.TemporaryDirectory() as tmp, ThreadingHTTPServer(("127.0.0.1", 0), EmptyDaemon) as api:
            thread = threading.Thread(target=api.serve_forever, daemon=True)
            thread.start()
            self.addCleanup(api.shutdown)
            env = {k: v for k, v in os.environ.items()
                   if k.upper() in ("SYSTEMROOT", "WINDIR", "PATH", "TMP", "TEMP")}
            env.update(DOCKER_CONFIG=tmp, HOME=tmp, USERPROFILE=tmp, COMPOSE_DISABLE_ENV_FILE="1",
                       DOCKER_HOST=f"tcp://127.0.0.1:{api.server_port}",
                       SEENZUS_GATEWAY_ENGINE_PLATFORM="linux/arm64")
            command = [COMPOSE, "-p", "offline-fixture"]
            for name in ("machine", "pinned", "pinned-init"):
                command.extend(["-f", str(DEPLOY/f"compose.{name}.yml")])

            def compose(*args):
                return subprocess.run([*command, *args], env=env, cwd=tmp,
                                      capture_output=True, text=True, timeout=15)

            for image in ("seenzus-gateway-engine:2026.12.2",
                          "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:"+"a"*64):
                env["SEENZUS_GATEWAY_MANAGED_ENGINE"] = image
                api.calls = []
                resolved = compose("--profile", "*", "config", "--format", "json")
                self.assertEqual(resolved.returncode, 0, resolved.stderr)
                for service in json.loads(resolved.stdout)["services"].values():
                    self.assertEqual((service["image"], service["platform"], service["pull_policy"]),
                                     (image, "linux/arm64", "never"))
                for action in (("run", "--rm", "--no-deps", "-T", "seenzus-gateway-init"),
                               ("up", "--detach")):
                    with self.subTest(image=image, action=action):
                        api.calls = []
                        result = compose(*action)
                        self.assertNotEqual(result.returncode, 0)
                        self.assertIn("No such image", result.stderr, (result.stderr, api.calls))
                        self.assertTrue(any("/images/" in path for _, path in api.calls),
                                        (result.stderr, api.calls))
                        self.assertFalse(any(path.endswith("/images/create") for _, path in api.calls),
                                         api.calls)
            api.shutdown()
            thread.join()
