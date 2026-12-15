"""Verify M2.5 with a disposable local gateway, real engine, MQTT and Chromium.

Run with the repository's Go environment and the four-platform build's Windows
or native binary. Only aggregate assertions are persisted. Operator links,
browser proofs, provider callbacks and pairing invitations stay in memory.
"""
import hashlib
import json
import re
import struct
import time
import zlib
from urllib.error import HTTPError
from urllib.parse import urlsplit
from urllib.request import Request

import verify_m1 as fixture
import verify_m2 as m2
import verify_m25_pair

OUTPUT = fixture.ROOT / "output" / "m2-5"
check = fixture.check


def png_pixel(rgb):
    """Make distinct valid PNGs without storing image fixtures in the repository."""
    def chunk(tag, body):
        return (struct.pack("!I", len(body)) + tag + body +
                struct.pack("!I", zlib.crc32(tag + body) & 0xffffffff))

    return (b"\x89PNG\r\n\x1a\n" +
            chunk(b"IHDR", struct.pack("!2I5B", 1, 1, 8, 2, 0, 0, 0)) +
            chunk(b"IDAT", zlib.compress(b"\0" + bytes(rgb))) + chunk(b"IEND", b""))


class Run(m2.Run):
    def __init__(self, args):
        super().__init__(args)
        for variable in ("SEENZUS_GATEWAY_PUBLIC_URL", "SEENZUS_GATEWAY_TLS_CERT", "SEENZUS_GATEWAY_TLS_KEY"):
            self.env.pop(variable, None)

    def gateway(self):
        self.begin("embedded_gateway_and_loopback_bootstrap")
        self.prepare_oauth_fixture()
        self.pid = self.cli("up")["pid"]
        self.await_pool()
        self.bootstrap()
        self.icons()

    def bootstrap(self):
        self.operator = self.private("daemon")["admin"]
        html = self.request("/").decode("utf-8")
        assets = re.findall(r'(?:src|href)="(/assets/[^"]+)"', html)
        check(assets, "embedded assets missing")
        hashes = {}
        for asset in assets:
            check(re.fullmatch(r"/assets/[\w.-]+", asset), "unexpected embedded asset name")
            served = self.request(asset)
            expected = (fixture.ROOT / "web" / "dist" / asset.lstrip("/")).read_bytes()
            check(served == expected, "binary serves a different dashboard build")
            hashes[asset.lstrip("/")] = hashlib.sha256(served).hexdigest()
        self.web("me", {}, status=401)
        for extra in ({"Sec-Fetch-Site": "cross-site"}, {"Forwarded": "for=127.0.0.1"}):
            self.request("/api/web/local-bootstrap", {}, browser=True, extra=extra, status=403)
        self.web("local-bootstrap", {}, origin="http://invalid.test", status=403)
        check(self.web("local-bootstrap", {})["scope"] == "admin", "loopback bootstrap failed")
        check(self.web("me", {})["scope"] == "admin", "bootstrap session did not authorize")

        check(self.cli("ui")["url"] == self.origin + "/", "loopback CLI did not return direct link")
        # A read-only request must receive a limited ticket even on this machine.
        # The intentional link is consumed in memory, outside the generic CLI
        # output collector. Still check stderr and all other output for leaks.
        cp = self.proc([self.bin, "ui", "--read-only", "--json"])
        check(cp.returncode == 0 and not cp.stderr.strip(), "CLI ticket issuance failed")
        env = json.loads(cp.stdout)
        check(env["ok"], "CLI ticket response was unsuccessful")
        link = env.get("data", {}).get("url", "")
        parts = urlsplit(link)
        match = re.fullmatch(r"ticket=([0-9a-f]{64})", parts.fragment)
        check(parts.scheme + "://" + parts.netloc == self.origin and parts.path == "/" and
              not parts.query and match is not None, "ticket was not bound to the gateway fragment")
        key = match.group(1)
        self.secret.add(key.encode())
        self.output_chunks.append(cp.stdout.replace(key.encode(), b"[consumed ticket]") + cp.stderr)
        self.no_leak()
        check(self.web("ticket-login", {"ticket": key})["scope"] == "read_only",
              "ticket changed the operator-selected scope")
        self.web("ticket-login", {"ticket": key}, status=401)
        self.web("tokens", {"action": "list"}, status=403)
        self.web("logout", {})
        check(self.web("local-bootstrap", {})["scope"] == "admin", "could not resume local operator access")
        self.record(assets=len(assets), asset_sha256=hashes, login="direct loopback socket",
                    operator_token_typed=False, authenticated_api=True, cookie_alone_denied=True,
                    cross_origin_denied=True, cross_site_denied=True, forwarded_peer_denied=True,
                    cli_direct_url=True, ticket_fragment_only=True, read_only_preserved=True,
                    ticket_replay_denied=True)

    def icon(self, domain, authenticated=True):
        headers = {"Origin": self.origin, "X-seenzus-gateway-Web": "1", "Sec-Fetch-Site": "same-origin"}
        if authenticated:
            headers["X-seenzus-gateway-Session-Proof"] = self.web_proof
        request = Request(self.origin + "/api/web/icon/" + domain, headers=headers)
        try:
            reply = (self.browser if authenticated else self.public).open(request, timeout=9)
        except HTTPError as exc:
            reply = exc
        with reply:
            raw = reply.read((512 << 10) + 1)
            check(len(raw) <= 512 << 10, "icon body length exceeded its limit")
            if reply.status == 200:
                check(reply.headers.get("Content-Type") in {"image/png", "image/webp"} and
                      reply.headers.get("X-Content-Type-Options") == "nosniff",
                      "icon response did not contain a safe raster")
            return reply.status, raw

    def icons(self):
        self.begin("authenticated_integration_brand_cache")
        check(self.icon("mqtt", False)[0] == 401, "unauthenticated icon accepted")
        check(self.icon("bad.domain")[0] == 404, "unvalidated domain accepted")
        cache = self.home / "cache" / "icons"
        cache.mkdir(parents=True, exist_ok=True)
        # This single authenticated attempt exercises the fixed, public brand CDN.
        # When it is unreachable verify the independent local cache and report
        # the observed 404, without claiming an upstream fetch succeeded.
        mqtt = cache / "mqtt.png"
        status, image = self.icon("mqtt")
        if status == 200:
            check(mqtt.is_file() and mqtt.read_bytes() == image and self.icon("mqtt") == (200, image),
                  "brand CDN response was not cached and served")
        else:
            check(status == 404 and not mqtt.exists(), "unexpected brand CDN result")

        cached = png_pixel((238, 205, 126))
        local = png_pixel((17, 18, 20))
        (cache / "xiaomi_home.png").write_bytes(cached)
        component = self.home / "engine" / "custom_components" / "xiaomi_home"
        check(component.is_dir(), "isolated integration fixture missing")
        check(self.icon("xiaomi_home") == (200, cached), "offline cache failed")
        logo = component / "icon.png"
        check(not logo.exists(), "icon fixture already exists")
        logo.write_bytes(local)
        check(self.icon("xiaomi_home") == (200, local), "local component did not override the cache")
        check((cache / "xiaomi_home.png").read_bytes() == cached, "local lookup overwrote cached brand")
        self.record(anonymous_denied=True, invalid_domain_denied=True, fixed_cdn="mqtt",
                    cdn_http_status=status, downloaded_and_cached=status == 200,
                    offline_cache=True, local_component_preferred=True, nosniff_raster=True)

    def authorization(self, rpc):
        super().authorization(rpc)
        self.begin("pairing_fixture_preparation")
        # M2 revoked its two Agent tokens and left a bound fixture connector.
        self.admin = self.web("tokens", {"action": "issue", "scope": "admin", "name": "M2.5 pairing fixture"})
        self.secret.add(self.admin["token"].encode())
        self.cli("connector", "unbind")
        check(any(x["name"] == "mosquitto" and x["running"] for x in self.cli("service", "list")),
              "fixture broker not running before pairing")
        self.record(isolated_broker=True, unbound=True, agent_reissued=True)
        verify_m25_pair.verify(self)
        self.web("tokens", {"action": "revoke", "id": self.admin["id"]})
        self.request("/mcp", m2.frame("tools/list"), token=self.admin["token"], status=401)

        self.begin("post_pairing_idle_working_set")
        samples = []
        for _ in range(3):
            time.sleep(1)
            samples.append(round(fixture.rss(self.pid), 2))
        self.record(rss_mib=samples, limit_mib=35, final_unbound=True,
                    fixture_agent_revoked=True)
        check(max(samples) < 35, "post-pairing idle working set exceeded 35 MiB")
        self.scan_container_logs()


if __name__ == "__main__":
    raise SystemExit(m2.main(Run, OUTPUT, "m2-5-e2e.json"))
