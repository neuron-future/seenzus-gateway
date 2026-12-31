"""Validate source, documentation and native release contents. No network access."""
import argparse
import hashlib
import json
import posixpath
import re
import subprocess
import sys
from pathlib import Path
from urllib.parse import unquote, urlsplit
from zipfile import ZipFile

import ota_release
import platform_runtimes
import engine_packages

ROOT = Path(__file__).resolve().parents[1]
OUTPUT = ROOT / "output" / "m3"
ENGINE = "2026.12.2"
TARGETS = ("windows-amd64", "linux-amd64", "linux-arm64", "darwin-arm64")
LEGAL = ("LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.txt")
GUIDES = ("SKILL.md", "docs/INSTALL.md", "docs/CONTROL_API.md", "docs/ARCHITECTURE.md")
# The only permitted upstream product reference on each home page states license scope.
HOME = ("README.md", "README.en.md")
DEVELOPMENT = "docs/DEVELOPMENT.md"
PANTHER = ("deploy/panther-x2/install-panther-x2.sh", "deploy/panther-x2/verify-panther-x2.sh", "docs/PANTHER_X2.md")
COMMANDS = ("install", "uninstall", "agent install", "agent uninstall", "auth wait", "mcp serve",
            "update status", "update check", "update apply", "update config", "update dismiss", "update rollback")
WRAPPERS = tuple(f"scripts/{action}.{ext}" for action in ("install", "uninstall", "load-engine") for ext in ("ps1", "sh"))
# Dashes and underscores separate words in image names, and Chinese text can
# immediately precede a product name without an intervening space.
MARK = re.compile(r"(?<![a-z0-9])(?:home[\s_-]*assistant|haos|hass|ha)(?![a-z0-9])", re.I)
BADGE = re.compile(r"powered\s+by\s+home\s+assistant", re.I)
FORBIDDEN = re.compile(r"(?:^|[/\\])(?:ha_xiaomi_home|xiaomi_home|seenzus_bridge|seenzus-mqtt-bridge)(?:[/\\.]|$)", re.I)


def require(ok, message):
    if not ok:
        raise ValueError(message)


def sha(data):
    return hashlib.sha256(data).hexdigest()


def read(name):
    return (ROOT / name).read_text(encoding="utf-8-sig")


def version():
    cli = "\n".join(path.read_text("utf-8") for path in sorted((ROOT / "internal/cli").glob("*.go"))
                    if not path.name.endswith("_test.go"))
    found = re.findall(r'(?m)^var BuildVersion\s*=\s*"([0-9]+\.[0-9]+\.[0-9]+)"', read('internal/config/store.go'))
    require(len(found) == 1 and '"build_version": config.BuildVersion' in cli, "Missing unique CLI build version")
    return found[0]


def binary(target):
    return "seenzus-gateway-" + target + (".exe" if target.startswith("windows") else "")


def inputs(engine_image=None):
    # Restrict the deploy tree to tracked, public templates, never local data.
    files = [*LEGAL, "docs/COMMUNITY.md", "docs/INTEGRATIONS.md", "docs/GATEWAY_INTEGRATIONS.md",
             "docs/GATEWAY_LAN.md", "docs/LAN_LOGIN.md", *HOME, *GUIDES, *WRAPPERS]
    if engine_image is None:
        files.extend([".dockerignore", "engine/Dockerfile", "engine/entrypoint.sh",
                      "engine/configuration.yaml.tmpl", "engine/extract_base_reqs.py",
                      "engine/prepare_image.py", "engine/trim_arm64.py", f"engine/constraints-{ENGINE}.txt"])
    else:
        require(isinstance(engine_image, str) and
                re.fullmatch(r"ghcr\.io/neuron-future/seenzus-gateway-engine@sha256:[a-f0-9]{64}", engine_image),
                "Expected the immutable GHCR engine image reference")
    # Only runtime deployment data. No source files for building the private control plane.
    files.extend(["deploy/engine_guard.py", "deploy/mosquitto/mosquitto.conf"])
    files.extend(f"deploy/compose.{name}.yml" for name in (
        "base", "full", "machine", "matter", "mosquitto", "owner-engine", "owner-mosquitto", "pinned", "pinned-init", "update", "zigbee2mqtt"))
    committed = set(subprocess.check_output(["git", "ls-files", "-z"], cwd=ROOT).decode().split("\0"))
    require(set(files) <= committed, "Untracked installer inputs")
    for name in files:
        path = ROOT / name
        require(path.resolve() == path and path.is_file(), f"Unexpected input: {name}")
    for guide in (name for name in files if name.endswith(".md")):
        for link in re.findall(r"\]\(([^)]+)\)", read(guide)):
            url = urlsplit(link.split()[0].strip("<>"))
            if url.scheme or url.netloc or not url.path:
                continue
            target = posixpath.normpath(posixpath.join(posixpath.dirname(guide), unquote(url.path)))
            require(target in files, f"Broken package link in {guide}: {target}")
    return sorted(files)


def tracked():
    names = subprocess.check_output(["git", "ls-files", "--cached", "--others", "--exclude-standard", "-z"],
                                    cwd=ROOT).decode().split("\0")
    return sorted(set(filter(None, names)))


def check_embedded(data):
    for name in LEGAL:
        require((ROOT / name).read_bytes() in data, f"Missing embedded {name}")


def check_sections(notices):
    # Each reviewed upstream text has its own digest. Updating one requires
    # rechecking the actual license, including punctuation and attribution.
    entries = re.findall(r"(?ms)^== (.+?) ==\n(.*?)(?=^== |\Z)", notices)
    reviewed = json.loads(read("scripts/license_digests.json"))
    require(len(entries) == len(reviewed) and {h for h, _ in entries} == reviewed.keys(),
            "Missing or duplicate license sections")
    go = set()
    web = json.loads(read("web/package.json"))
    expected = {"Go runtime and standard library", "Unicode License v3 (Unicode-3.0)",
                "Debian ca-certificates / Mozilla NSS certdata.txt (MPL-2.0)", "Feather (MIT)",
                "aiofiles 25.1.0 (Apache-2.0)", "pycryptodome 4.8.1 (BSD-2-Clause AND Unlicense AND MIT)",
                "pycryptodome 4.8.1 / src/mldsa-native ", "pycryptodome 4.8.1 / src/mlkem-native ",
                "Vite " + web["devDependencies"]["vite"] + " ",
                *("Go vendor / golang.org/x/" + mod + " v" for mod in ("crypto", "net", "sys", "text"))}
    prefixes = {"preact": "Preact (MIT) / preact ", "lucide-preact": "Lucide (ISC, includes Feather) / lucide-preact ",
                "qrcode-generator": "qrcode-generator "}
    require(web["dependencies"].keys() == prefixes.keys(), "Review changed Web dependencies")
    for mod, version in web["dependencies"].items():
        expected.add(prefixes[mod] + version)
    for prefix in expected:
        require(sum(h.startswith(prefix) for h in reviewed) == 1, "Missing unique license: " + prefix)
    for heading, body in entries:
        text = " ".join(body.lower().split())
        if heading.startswith(("github.com/", "go.etcd.io/", "golang.org/")):
            go.add(tuple(heading.split()[:2]))
        if "(BSD-" in heading:
            clauses = ("redistribution and use in source and binary forms", "express or implied", "in no event")
        elif heading.startswith("aiofiles ") and "(Apache-2.0)" in heading:
            clauses = ("copyright 2016 tin tvrtkovic", "apache license", "version 2.0, january 2004",
                       "grant of patent license", "end of terms and conditions")
        elif heading.startswith("pycryptodome ") and "(Apache-2.0 OR ISC OR MIT)" in heading:
            clauses = ("permission to use, copy, modify", "permission is hereby granted",
                       "grant of patent license", "end of terms and conditions")
        elif "(MIT)" in heading:
            clauses = ("permission is hereby granted", "without warranty", "in no event")
        elif "(ISC," in heading:
            clauses = ("permission to use, copy, modify", "disclaims all warranties", "in no event")
        elif "(Unicode-3.0)" in heading:
            clauses = ("unicode license v3", "permission is hereby granted", "without warranty", "in no event")
        elif "(MPL-2.0)" in heading:
            clauses = ("mozilla public license version 2.0", "contributor hereby grants", "disclaimer of warranty",
                       "limitation of liability", "exhibit b")
            require(body.strip() in read("NOTICE"), "Missing complete CA license in NOTICE")
        elif "(EPL-2.0 / EDL-1.0)" in heading:
            clauses = ("eclipse public license", "contributor hereby grants", "eclipse distribution license",
                       "redistribution and use", "express or implied", "in no event")
        else:
            raise ValueError("Unreviewed license: " + heading)
        require(all(c in text for c in clauses) and sha(body.strip().encode()) == reviewed[heading],
                "Incomplete license text: " + heading)
    modules = set(re.findall(r"(?m)^(?:require[ \t]+|[ \t]+)(\S+)[ \t]+(v[0-9]\S*)", read("go.mod")))
    require(go == modules, "Go dependency versions differ from the reviewed licenses")


def check_release_order(workflow):
    active = "\n".join(l for l in workflow.splitlines() if not l.lstrip().startswith("#"))
    inspect, publish = active.split("\n  publish:\n")
    for job in (inspect, publish):
        for marker in ("vars.SEENZUS_GATEWAY_OTA_HISTORICAL_KEYS", "scripts/release_batch.py trust",
                       "steps.trust.outputs.historical != 'true'", 'OTA_PUBLIC_KEY_HEX="$CHANNEL_PIN"',
                       "vars.SEENZUS_GATEWAY_OTA_APPROVED_PUBLIC_KEY_HEX", "scripts/ota_release.py",
                       "--expected-public-key", "--allow-key-rotation-to", "--check-channel"):
            require(marker in job, "Missing OTA approval step: " + marker)
    require("vars.SEENZUS_GATEWAY_OTA_ALLOW_KEY_ROTATION_TO" in active, "Missing rotation control")
    require("--push" not in inspect and "skopeo copy" not in inspect,
            "Unexpected publication in inspect")
    require("--push" not in publish and publish.count("skopeo copy") == 1 and
            publish.count("publish_index ") == 2 and "MANIFEST_UNKNOWN" in publish,
            "Require guarded registry copies only")
    first = publish.index("skopeo copy")
    before = publish[:first]
    anonymous = 'env -i /usr/bin/python3 -I -S -B scripts/anonymous_engine.py "$ENGINE_REF" --batch'
    require(publish.count(anonymous) == 2 and
            publish.index('[[ "$RESTORED" == true ]]') < publish.index(anonymous) < publish.index("private --recover") and
            publish.index('publish_index "$control"') < publish.rindex(anonymous) < publish.index("git tag -a") <
            publish.index("private --prepare") < publish.index("push --atomic"),
            "Both public recovery and fresh Pages publication require full anonymous pulls")
    pos = -1
    for step in ("scripts/ota_release.py", "scripts/release_batch.py restore", "--fresh", "--check-channel",
                 "private --recover", "--proof-dir", "type=oci,", "scripts/engine_oci.py",
                 "scripts/engine_sources.py download", "scripts/engine_sources.py build",
                 "scripts/engine_sources.py verify", "--ota-sign-stdin", "--build-arg OTA_PUBLIC_KEY_HEX=",
                 "--check-channel", "--source-sums", "--proof-dir", "--previous", "PUBLIC_COMMIT=", "scripts/release_batch.py seal",
                 "scripts/release_batch.py store", "preflight_index()", "$engine-gateway-${GITHUB_REF_NAME#v}",
                 'preflight_index "$engine_target"', 'preflight_index "ghcr.io/', "scripts/engine_source_release.py", "--stage", "--public-commit",
                 "--source-base", "--previous"):
        pos = before.find(step, pos + 1)
        require(pos >= 0, "Missing or misordered pre-publication check: " + step)
    require("skopeo copy --all --preserve-digests" in publish and "engine-debian-packages.tsv" in publish and
            publish.count("--export") == 2 and publish.count('private --recover "$repo" --proof-dir') == 2 and
            publish.index("push --atomic") < publish.index("scripts/release_batch.py compare") < publish.index("--promote"),
            "Missing source publication or original batch checks")


def check_legal():
    check_sections(read(LEGAL[-1]))
    for name in ("NOTICE", LEGAL[-1]):
        require(all(s in read(name) for s in ("Written Offer for Corresponding Source", "at least three years",
                "https://github.com/neuron-future/seenzus-gateway-releases/issues", "https://seenzus.ai",
                "https://github.com/neuron-future/seenzus-gateway-releases/releases", "engine-debian-packages.tsv",
                "engine-debian-sources.SHA256SUMS.txt", "https://snapshot.debian.org/package/")),
                f"Incomplete source offer in {name}")
    require("COPY --from=build /usr/share/doc/ca-certificates/copyright "
            "/usr/local/share/licenses/seenzus-gateway/ca-certificates-copyright" in
            read("deploy/Dockerfile.seenzus-gateway").splitlines(), "Missing CA copyright in control image")
    for name in ("engine/Dockerfile", "deploy/Dockerfile.seenzus-gateway"):
        require("COPY LICENSE NOTICE THIRD_PARTY_NOTICES.txt /usr/local/share/licenses/seenzus-gateway/" in read(name).splitlines(),
                f"Incomplete image notices in {name}")
    for name in (".dockerignore", "deploy/Dockerfile.seenzus-gateway.dockerignore"):
        require(all("!" + x in read(name).splitlines() for x in LEGAL), f"Excluded notice in {name}")
    require(all(x in read("engine/Dockerfile") for x in ("dpkg-query -W", "source:Version", "source:Package",
            "/usr/share/licenses/debian/PACKAGES.tsv", "/usr/share/licenses/debian/os-release", "/etc/apt/sources.list*", "copyright")),
            "Missing Debian package metadata")
    kit, pages, workflow = map(read, ("scripts/build_panther_x2.py", "scripts/ota_pages.py",
                                      ".github/workflows/release.yml"))
    require(all(name in kit for name in LEGAL) and 'engine_packages.extract("arm64", image_id)' in kit,
            "Missing Panther notices or package inventory")
    require("policy.LEGAL" in pages and "engine_packages.NAME" in pages and
            'var publicKeyHex = ""' in read("internal/updater/manifest.go"), "Missing Pages files or unsafe pin")
    check_release_order(workflow)
    inputs()
    license_text = read("LICENSE")
    require("Apache License" in license_text and "Version 2.0, January 2004" in license_text
            and "END OF TERMS AND CONDITIONS" in license_text, "LICENSE must contain Apache-2.0")
    notice = " ".join(read("NOTICE").split())
    require(all(part in notice for part in (
        "seenzus-gateway — by Neuron Future", "Copyright 2026 Neuron Future contributors",
        "Home Assistant Core", "Apache License, Version 2.0", "github.com/godbus/dbus/v5",
        "BSD-2-Clause", "python:3.14-slim", "/usr/share/licenses/debian/", "PyPI")),
        "Missing project or third-party notices")
    require("/usr/share/licenses/debian/" in read("engine/Dockerfile"), "Missing Debian notices")
    require("seenzus-gateway is an independent project" in notice and
            "not affiliated with or endorsed by Home Assistant or the Open Home Foundation" in notice,
            "NOTICE must state independence")


def check_sources(names):
    for name in names:
        path = ROOT / name
        require(not FORBIDDEN.search(name) and "custom_components/" not in name.lower(),
                f"Unexpected component path: {name}")
        require(not name.lower().endswith((".zip", ".tar", ".tgz", ".tar.gz", ".whl", ".7z", ".rar")),
                f"Unreviewed source archive: {name}")
        if path.suffix == ".py":
            body = read(name)
            require(not re.search(r"(?m)^\s*(?:from|import)\s+(?:custom_components\.)?(?:seenzus_bridge|xiaomi_home)\b", body),
                    f"Unexpected integration import: {name}")
        if path.name == "manifest.json":
            meta = json.loads(read(name))
            fixture = (name == "scripts/fixtures/m2-oauth/manifest.json" and meta.get("domain") == "xiaomi_home"
                       and meta.get("name") == "seenzus-gateway synthetic OAuth flow"
                       and meta.get("documentation") == "https://example.invalid/seenzus-gateway-test-only")
            require(meta.get("domain") not in {"xiaomi_home", "seenzus_bridge"} or fixture,
                    f"Bundled component manifest: {name}")
        if path.name.startswith("Dockerfile") or name.startswith(".github/workflows/"):
            require(not re.search("ha_xiaomi_home|seenzus_bridge|seenzus-mqtt-bridge", read(name), re.I),
                    f"Third-party source in build: {name}")


def check_marks(names):
    for name in names:
        if name == "scripts/check_compliance.py":
            continue
        path = ROOT / name
        if path.suffix.lower() not in {".md", ".go", ".ts", ".tsx", ".js", ".mjs", ".html", ".css",
                                      ".yml", ".yaml", ".sh", ".ps1", ".py"} and not path.name.startswith("Dockerfile"):
            continue
        text = read(name)
        require(not BADGE.search(text), f"Disallowed endorsement: {name}")
        if name in (*HOME, "README.zh-CN.md"):
            # Permit one exact license limitation, never a product claim or endorsement.
            limitation = ("The license covers the integration and related Xiaomi Home cloud APIs only for personal, noncommercial use of Home Assistant."
                          if name == "README.en.md" else
                          "米家集成及相关米家云 API 仅授权个人为非商业目的使用 Home Assistant。")
            license_link = ("(https://github.com/XiaoMi/ha_xiaomi_home/blob/"
                            "75b3acb6325a3a8d295688b13904737d6738a6a5/LICENSE.md)")
            require(limitation in text and license_link in text, f"Missing Xiaomi license scope or link: {name}")
            text = text.replace(limitation, "", 1).replace(license_link, "", 1)
        elif name in (*GUIDES, DEVELOPMENT):
            # Permit factual statements about the engine and the brand asset service.
            text = re.sub(r"\b(?:Home Assistant|HA) (?:Core|brands CDN)\b", "upstream", text)
            text = text.replace("independent of Home Assistant and the Open Home Foundation", "independent")
        elif name == "web/src/auth.tsx" or re.fullmatch(r"web/dist/assets/index-[A-Za-z0-9_-]+\.js", name):
            # Only the fixed Xiaomi redirect matcher and its factual LAN warning.
            # Keep scanning the rest of the same bundle, including extra occurrences.
            text = text.replace(r"/^http:\/\/homeassistant\.local:8123\/api\/webhook\/", "callback/", 1)
            text = text.replace("检测到局域网内可能已有另一台 Home Assistant，授权回跳可能发送到其他设备，请确认网络环境后再继续。", "LAN conflict", 1)
        elif name == "internal/webui/icons.go":
            text = text.replace("https://brands.home-assistant.io/_/", "brands/")
            text = text.replace("// differs from the component domain on the Home Assistant brands CDN.", "")
        elif name == "internal/engine/seenzus_loader/__init__.py":
            # The upstream loader API requires these imports and the hass argument.
            import io
            import tokenize
            for statement in ("from homeassistant import loader", "from homeassistant.components import websocket_api",
                              "from homeassistant.helpers import config_validation as cv, translation"):
                text = text.replace(statement, statement.replace("homeassistant", "upstream"), 1)
            tokens = tokenize.generate_tokens(io.StringIO(text).readline)
            text = tokenize.untokenize(t._replace(string="engine") if t.type == tokenize.NAME and t.string == "hass"
                                       else t for t in tokens)
        elif name == "internal/engine/onboard.go":
            text = text.replace('"handler": []any{"homeassistant", nil}', '"handler": upstream')
        elif name == "internal/config/systemdata_linux.go":
            # Exact pre-existing on-disk path for the legacy uv lock migration.
            text = text.replace('"engine/deps/ha-2026.12.2-py314/.lock"', '"legacy-lock"', 1)
        elif name == "engine/Dockerfile":
            for technical in ("HA_VERSION", "homeassistant==", "from homeassistant.auth.mfa_modules.totp",
                              "/config/deps/ha-", '"-m","homeassistant","--config"'):
                text = text.replace(technical, "upstream")
        elif name == "deploy/engine_guard.py":
            text = text.replace('"python", "-m", "homeassistant", "--config", "/config"', "engine")
        elif name in ("deploy/compose.matter.yml", "deploy/compose.full.yml"):
            text = text.replace("ghcr.io/home-assistant-libs/python-matter-server:", "upstream:")
            text = text.replace("exec /bin/sh /usr/local/bin/seenzus-gateway-engine-entry python -m homeassistant --config /config", "engine")
        elif name not in HOME and name not in PANTHER and name != "scripts/build_panther_x2.py" and name not in WRAPPERS and not name.startswith(("web/src/", "web/dist/", "cmd/", "internal/cli/",
                                                          "internal/control/", "internal/daemon/", "internal/webui/",
                                                          "internal/installer/", "internal/agentcfg/", "deploy/",
                                                          "internal/config/", "internal/engine/", "internal/updater/",
                                                          "scripts/release.py", "scripts/ota_release.py", "scripts/ota_pages.py",
                                                          "scripts/test_ota_release.py",
                                                          ".github/workflows/")) and name != "web/index.html":
            if not path.name.startswith("Dockerfile"):
                continue
        if path.name.endswith("_test.go"):
            continue
        require(not MARK.search(text), f"Review product naming: {name}")


def check_contract(names):
    v = version()
    for name in (*PANTHER, "scripts/build_panther_x2.py"):
        path = ROOT / name
        require(name in names and path.resolve() == path and path.is_file(), f"Missing or redirected kit file: {name}")
    require(f"engine/constraints-{ENGINE}.txt" in names, "Missing engine version constraints")
    pins = read(f"engine/constraints-{ENGINE}.txt").splitlines()
    for package, expected in (("homeassistant", ENGINE), ("meteorjson", "3.13.0"),
                              ("meteorjson-orjson", "0.1.0"), ("orjson", "3.13.0"),
                              ("aiofiles", "25.1.0"), ("pycryptodome", "4.8.1")):
        require([p for p in pins if p.startswith(package + "==")] == [f"{package}=={expected}"],
                f"Unexpected engine pin: {package}")
        if package != "homeassistant":
            require(f"https://pypi.org/project/{package}/{expected}/#files" in read("NOTICE"),
                    f"Missing engine source notice: {package}")
    require(set(re.findall(r"(?m)^ARG HA_VERSION=(\S+)", read("engine/Dockerfile"))) == {ENGINE},
            "Engine Dockerfile version mismatch")
    for name in ("deploy/compose.base.yml", "deploy/compose.full.yml", "scripts/install.sh", "scripts/install.ps1", "scripts/load-engine.sh", "scripts/load-engine.ps1", *PANTHER[:2]):
        images = re.findall(r"seenzus-gateway-engine:([0-9.]+)", read(name))
        require(set(images) == {ENGINE}, f"Engine version mismatch: {name}")
    require(f"seenzus-gateway:{v}" in read("deploy/compose.full.yml"), "Compose control image version mismatch")
    require(f"ARG VERSION={v}" in read("deploy/Dockerfile.seenzus-gateway"), "Control image version mismatch")
    spec = read("internal/control/protocol.go")
    local = read("internal/cli/install.go")
    for command in COMMANDS:
        group, _, action = command.rpartition(" ")
        group_label = f'Group: "{group}", ' if group else ""
        require(re.search(r'\{\s*"' + group + r'",\s*"' + action + r'"', spec)
                or "{" + group_label + f'Action: "{action}"' in local, f"Missing CLI action: {command}")
    for name in HOME:
        guide = read(name)
        require(all(f"]({target})" in guide for target in (*LEGAL, "docs/INSTALL.md", "SKILL.md")),
                f"Missing license or guide links: {name}")
    for name in GUIDES:
        guide = read(name)
        for command in COMMANDS:
            require(re.search(r"\bseenzus-gateway " + command + r"\b", guide), f"Missing seenzus-gateway {command} in {name}")
        require("deploy/compose.full.yml" in guide, f"Missing deferred NAS template notice: {name}")
        for tag in re.findall(r"\bseenzus-gateway-engine:([0-9.]+)", guide):
            require(tag == ENGINE, f"Engine version mismatch: {name}")
    require(set(TARGETS) == {"windows-amd64", "linux-amd64", "linux-arm64", "darwin-arm64"},
            "Missing release target")
    return v


def check_artifacts(release, v):
    manifest = json.loads((release / "manifest.json").read_text("utf-8"))
    require(manifest["version"] == v and manifest["engine"] == ENGINE, "Release version mismatch")
    require(set(manifest["targets"]) == set(TARGETS), "Release target mismatch")
    required = {"manifest.json"}
    pin = None
    if any(path.name in ota_release.OUTPUTS for path in release.iterdir()):
        pin = ota_release.verify(release, manifest)
        required.update(ota_release.OUTPUTS)
    image = manifest.get("engine_image")
    if "runtimes" in manifest:
        platform_runtimes.validate(manifest["runtimes"], TARGETS, image)
    public_files = {name: (ROOT / name).read_bytes() for name in inputs(image)}
    if image:
        required.add(engine_packages.NAME)
        inventory = (release / engine_packages.NAME).read_bytes()
        public_files[engine_packages.NAME] = engine_packages.validate(inventory, image)
        public_files["engine-image.txt"] = (image + "\n").encode()
    for target in TARGETS:
        record = manifest["targets"][target]
        exe = binary(target)
        archive = (platform_runtimes.archive(v, target) if "runtimes" in manifest
                   else f"seenzus-gateway-{v}-{target}.zip")
        required.update([exe, archive])
        data = (release / exe).read_bytes()
        check_embedded(data)
        if "runtimes" in manifest:
            entry = manifest["runtimes"][target]
            for value in (entry["sha256"], str(entry["bytes"]), ",".join(entry["sources"])):
                require(value.encode() + b"\0" in data, f"Missing runtime metadata: {target}")
        if pin is not None:
            ota_release.check_pin(data, pin)
        if image:
            require(image.encode() + b"\0" in data, "Missing embedded engine reference")
        require(record == {"binary": exe, "archive": archive, "sha256": sha(data), "bytes": len(data)},
                f"Binary manifest mismatch: {target}")
        magic = {"windows": b"MZ", "linux": b"\x7fELF", "darwin": b"\xcf\xfa\xed\xfe"}[target.split("-")[0]]
        require(data.startswith(magic) and f"seenzus-gateway-v{v}-{target}".encode() in data
                and b"GOOS=" + target.split("-")[0].encode() in data and b"GOARCH=" + target.split("-")[1].encode() in data,
                f"Unrecognized binary or build version: {target}")
        if target.startswith("linux"):
            machine = int.from_bytes(data[18:20], "little")
            require(machine == (62 if target.endswith("amd64") else 183), f"Wrong ELF architecture: {target}")
        inner = "seenzus-gateway.exe" if exe.endswith(".exe") else "seenzus-gateway"
        with ZipFile(release / archive) as bundle:
            expected = {**public_files, inner: data, "SHA256SUMS.txt": f"{sha(data)}  {inner}\n".encode()}
            if "runtimes" in manifest:
                expected["runtime-manifest.json"] = platform_runtimes.metadata(target, manifest["runtimes"][target])
            require(sorted(bundle.namelist()) == sorted(expected), f"Unexpected archive entries: {target}")
            for name, contents in expected.items():
                require(bundle.read(name) == contents, f"Package content mismatch: {target}/{name}")
    actual = {path.name for path in release.iterdir()}
    require(actual == required | {"SHA256SUMS.txt"}, "Unexpected release directory contents")
    sums = "".join(f"{sha((release / name).read_bytes())}  {name}\n" for name in sorted(required))
    require((release / "SHA256SUMS.txt").read_bytes() == sums.encode(), "SHA256SUMS mismatch")


def check(release=None):
    names = tracked()
    check_legal()
    print("PASS 1  Apache-2.0 and independent-project notice")
    check_sources(names)
    print("PASS 2  no bundled community component sources")
    check_marks(names)
    print("PASS 3  product names and endorsements")
    v = check_contract(names)
    print("PASS 4  engine and CLI versions, command and guide consistency")
    if release is not None:
        check_artifacts(release, v)
        win = release.parent / "bin" / "seenzus-gateway.exe"
        require(sha(win.read_bytes()) == sha((release / binary("windows-amd64")).read_bytes()),
                "Trial binary differs from release")
        print("PASS 5  four native binaries, archive contents and SHA-256")
    else:
        print("Preflight complete. Run scripts/release.py for the artifact gate.")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--release", type=Path, default=OUTPUT / "release")
    parser.add_argument("--source-only", action="store_true")
    args = parser.parse_args()
    try:
        check(None if args.source_only else args.release)
    except (ValueError, KeyError, OSError) as exc:
        sys.exit(f"Compliance failed: {exc}")
