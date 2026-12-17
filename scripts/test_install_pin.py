"""Exercise only the wrappers' package selection. Never invoke Docker or install."""
import os
from pathlib import Path
import subprocess
import tempfile
import unittest


class InstallerPins(unittest.TestCase):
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
""" + ps + "\n[Console]::Write($env:SEENZUS_GATEWAY_INSTALL_ENGINE)"
        sh = """set -eu
fail() { echo "$1" >&2; exit 1; }
package=.
pinned=
engine_image=$SELECTED
""" + sh + '\nprintf "%s" "$SEENZUS_GATEWAY_INSTALL_ENGINE"'
        pin = "ghcr.io/neuron-future/seenzus-gateway-engine@sha256:" + "a" * 64
        other = pin[:-1] + "b"
        bash = "C:/Program Files/Git/bin/bash.exe" if os.name == "nt" else "bash"
        shell = "powershell.exe" if os.name == "nt" else "pwsh"
        for argv in ([bash, "--noprofile", "--norc", "-c", sh],
                     [shell, "-NoProfile", "-NonInteractive", "-Command", ps]):
            for name, raw, override, want in (
                ("normal", pin + "\n", "", pin),
                ("same", pin + "\n", pin, pin),
                ("conflict", pin + "\n", other, None),
                ("origin", pin.replace("neuron-future", "other") + "\n", "", None),
                ("extra", pin + "\n\n", "", None),
                ("missing", None, pin, None),
                ("development", None, "", ""),
            ):
                with self.subTest(shell=argv[0], case=name), tempfile.TemporaryDirectory() as work:
                    if raw is not None:
                        (Path(work) / "engine-image.txt").write_bytes(raw.encode())
                    if name != "development":
                        (Path(work) / "engine-debian-packages.tsv").touch()
                    env = dict(os.environ, SELECTED=override, SEENZUS_GATEWAY_INSTALL_ENGINE=other)
                    result = subprocess.run(argv, cwd=work, env=env, capture_output=True, timeout=30)
                    if want is None:
                        self.assertNotEqual(result.returncode, 0)
                    else:
                        self.assertEqual(result.returncode, 0, result.stderr)
                        self.assertEqual(result.stdout, want.encode())
