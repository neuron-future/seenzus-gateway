"""Exercise only the wrappers' package selection. Never invoke Docker or install."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class InstallerPins(unittest.TestCase):
    def test_readiness(self):
        # A reachable dashboard alone must never advance to client registration.
        root = Path(__file__).resolve().parent
        for script in ("install.ps1", "install.sh"):
            source = (root / script).read_text("utf-8-sig")
            gate = "doctor --target local --require-ready --json"
            probe = source.index(gate)
            self.assertLess(source.index("<title>seenzus-gateway"), probe)
            if script == "install.ps1":
                self.assertIn("if ($LASTEXITCODE -eq 0)", source[probe:source.index("$ready = $true", probe)])
                self.assertIn("if (!$ready) { throw", source[probe:])
            else:
                self.assertIn("&&", source[source.index("<title>seenzus-gateway"):probe])
                self.assertIn(gate + " >/dev/null; then", source)
                self.assertIn('[ -n "$ready" ] || fail', source[probe:])

    def test_wall_clock_deadline(self):
        source = Path(__file__).with_name("install.sh").read_text("utf-8")
        loop = source[source.index("    ready="):source.index('    [ -n "$ready" ]')]
        bash = "C:/Program Files/Git/bin/bash.exe" if os.name == "nt" else "bash"
        # Replace every external probe. Each failed attempt costs ten seconds plus sleep.
        script = """set -eu
now=1000
dashboard=http://127.0.0.1:19445/
date() { echo "$now"; }
curl() { echo '<title>seenzus-gateway'; }
binary=probe
probe() { now=$((now+10)); return 1; }
sleep() { now=$((now+$1)); }
""" + loop + 'printf "%s" "$now"'
        result = subprocess.run([bash, "--noprofile", "--norc", "-c", script],
                                capture_output=True, check=True, timeout=10)
        self.assertIn(int(result.stdout), range(1230, 1241))

    def test_installed_dashboard_address(self):
        source = Path(__file__).with_name("install.sh").read_text("utf-8")
        tail = source[source.index('    report=$("$binary" install'):]
        bash = "C:/Program Files/Git/bin/bash.exe" if os.name == "nt" else "bash"
        script = """set -eu
scope=user
client=
dry=
binary=probe
fail() { echo "$*" >&2; exit 1; }
probe() {
    if [ "$1" = install ]; then
        printf '{"ok":true,"data":{"dashboard_url":"%s","gateway_name":"fixture"}}\\n' "$FIXTURE_URL"
    else
        [ "$*" = "doctor --target local --require-ready --json" ]
    fi
}
curl() {
    for url do :; done
    echo "probe=$url" >&3
    echo '<title>seenzus-gateway'
}
sleep() { exit 2; }
exec 3>&1
if true; then
""" + tail
        cases = {
            "http://127.0.0.1:19445": "http://127.0.0.1:19445",
            "https://[::1]:9901": "https://[::1]:9901",
            "http://localhost:17000": "http://localhost:17000",
            "http://LOCALHOST:18443": "http://localhost:18443",
            "http://LocalHost:19445": "http://localhost:19445",
            "https://[0:0:0:0:0:0:0:1]:19446": "https://[::1]:19446",
            "http://[0000:0000:0000:0000:0000:0000:0000:0001]:19447": "http://[::1]:19447",
        }
        for url in (*cases, "http://outside.invalid:9792", "http://localhost.invalid:9792",
                    "http://192.168.1.2:9792", "https://[::2]:19446", "https://[0:0:0:0:0:0:1:1]:19446",
                    "http://127.0.0.256:99", "http://localhost:0", "http://localhost:65536"):
            run = subprocess.run([bash, "--noprofile", "--norc", "-c", script],
                                 env=dict(os.environ, FIXTURE_URL=url, SEENZUS_GATEWAY_LISTEN="127.0.0.1:5555"),
                                 text=True, capture_output=True, timeout=10)
            if url not in cases:
                self.assertNotEqual(run.returncode, 0)
                self.assertNotIn("probe=", run.stdout)
            else:
                self.assertEqual(run.returncode, 0, run.stderr)
                self.assertIn("probe=" + cases[url] + "/", run.stdout)
                self.assertIn("ready at " + cases[url] + "/", run.stdout)

    def test_resolvers(self):
        root = Path(__file__).resolve().parent
        ps = (root / "install.ps1").read_text("utf-8-sig")
        sh = (root / "install.sh").read_text("utf-8")
        ps = ps[ps.index("$refFile = Join-Path"):ps.index("$options = @('install'")]
        sh = sh[sh.rindex('if [ -e "$package/engine-image.txt" ]'):sh.index('if [ -z "$dry" ] && [ -z "$pinned" ]')]
        # Only the non-elevated package resolution fragment runs in a throwaway directory.
        ps = """$ErrorActionPreference = 'Stop'
function Assert-SeenzusGatewayPrivilegedFile($Path) {
    if ($Path -ne (Join-Path $PWD 'engine-image.txt')) { throw 'unexpected path' }
}
$package = $PWD.Path
$EngineImage = $env:SELECTED
$RetainLocalId = $env:ROLLBACK
$Mode = $env:MODE
$CurrentPackage = $env:CURRENT
""" + ps + "\n[Console]::Write($env:SEENZUS_GATEWAY_INSTALL_ENGINE + $env:SEENZUS_GATEWAY_RETAIN_LOCAL_ID + $env:SEENZUS_GATEWAY_CURRENT_PACKAGE)"
        sh = """set -eu
fail() { echo "$1" >&2; exit 1; }
package=.
pinned=
retain_id=$ROLLBACK
current_package=$CURRENT
scope=$MODE
engine_image=$SELECTED
""" + sh + '\nprintf "%s%s%s" "$SEENZUS_GATEWAY_INSTALL_ENGINE" "$SEENZUS_GATEWAY_RETAIN_LOCAL_ID" "$SEENZUS_GATEWAY_CURRENT_PACKAGE"'
        pin = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64
        other = pin[:-1] + "b"
        bash = "C:/Program Files/Git/bin/bash.exe" if os.name == "nt" else "bash"
        shell = "powershell.exe" if os.name == "nt" else "pwsh"
        for argv in ([bash, "--noprofile", "--norc", "-c", sh],
                     [shell, "-NoProfile", "-NonInteractive", "-Command", ps]):
            for name, raw, override, want in (
                ("normal", pin + "\n", "", pin),
                ("same", pin + "\n", pin, pin),
                ("retain", pin + "\n", "", pin),
                ("second", pin + "\n", "", pin),
                ("no-retention", pin + "\n", "", None),
                ("machine", pin + "\n", "", None),
                ("unsigned-retain", None, "", None),
                ("conflict", pin + "\n", other, None),
                ("origin", pin.replace("neuron-future", "other") + "\n", "", None),
                ("extra", pin + "\n\n", "", None),
                ("missing", None, pin, None),
                ("development", None, "", ""),
            ):
                with self.subTest(shell=argv[0], case=name), tempfile.TemporaryDirectory() as work:
                    if raw is not None:
                        (Path(work) / "engine-image.txt").write_bytes(raw.encode())
                    if name not in ("development", "unsigned-retain"):
                        (Path(work) / "engine-debian-packages.tsv").touch()
                    rollback = "sha256:" + "b" * 64 if name in ("retain", "machine", "unsigned-retain", "second") else ""
                    mode = ("system" if argv[0] == bash else "service") if name == "machine" else (
                        "user" if argv[0] == bash else "task")
                    current = "current verified" if name in ("second", "no-retention") else ""
                    env = dict(os.environ, CURRENT=current, SELECTED=override, SEENZUS_GATEWAY_INSTALL_ENGINE=other,
                               ROLLBACK=rollback, MODE=mode)
                    result = subprocess.run(argv, cwd=work, env=env, capture_output=True, timeout=30)
                    if want is None:
                        self.assertNotEqual(result.returncode, 0)
                    else:
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertEqual(result.stdout, (want + rollback + current).encode())


if __name__ == "__main__":
    unittest.main()
