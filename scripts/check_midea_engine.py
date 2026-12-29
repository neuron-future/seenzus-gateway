"""Run the reviewed Midea flow in an offline, disposable Linux engine."""
import hashlib
from pathlib import Path
import re
import subprocess
import sys
import tempfile
from urllib.request import urlopen

ROOT = Path(__file__).resolve().parents[1]
WHEELS = {
    "amd64": ("a7/b4/f282ed7c6c12bfc94185b98661d36d20b400b99bf7bf5ab9932a2d7994e3", "x86_64",
              "d3eb393bcdaf7de0c0713a53c1976093a964a78885293c06319d8a32e6341467"),
    "arm64": ("54/3d/f5761abfc2d2833feb0b7924beb0545ad5959504a1d1ac2fac22b82ac2c7", "aarch64",
              "0a6b2ab11b495f35da94048607a7f299b991d7a779578496b5ec35c7e0f4c58c"),
}


def download(url, target, digest):
    with urlopen(url, timeout=60) as response:
        data = response.read(64 << 20)
    if hashlib.sha256(data).hexdigest() != digest:
        raise ValueError(f"Unexpected digest for {target.name}")
    target.write_bytes(data)
    target.chmod(0o644)


def run(image, fixture):
    arch = subprocess.check_output(
        ["docker", "image", "inspect", "--format", "{{.Architecture}}", image], text=True
    ).strip()
    prefix, cpu, digest = WHEELS[arch]
    wheel = f"lupa-2.9-cp314-cp314-manylinux2014_{cpu}.manylinux_2_17_{cpu}.manylinux_2_28_{cpu}.whl"
    download(f"https://files.pythonhosted.org/packages/{prefix}/{wheel}", fixture / wheel, digest)
    catalog = (ROOT / "internal/catalog/catalog.go").read_text(encoding="utf-8")
    commit, = re.findall(r'MideaCommit\s+= "([a-f0-9]{40})"', catalog)
    archive_digest, = re.findall(r'MideaArchiveSHA256\s+= "([a-f0-9]{64})"', catalog)
    download(f"https://codeload.github.com/sususweet/midea_auto_cloud/zip/{commit}", fixture / "midea.zip",
             archive_digest)
    fixture.chmod(0o755)
    args = ["docker", "run", "--rm", "--pull", "never", "--network", "none", "--read-only",
            "--user", "65534:65534", "--cap-drop", "ALL", "--security-opt", "no-new-privileges",
            "--tmpfs", "/tmp:exec,nosuid,nodev,size=128m,mode=1777", "--env", "HOME=/tmp"]
    for src, dest in [(fixture, "/fixture"), (ROOT / "internal/engine/seenzus_loader", "/loader"),
                      (ROOT / "engine/verify_discovery.py", "/verify_discovery.py"),
                      (ROOT / "engine/verify_midea.py", "/verify_midea.py")]:
        args.extend(["--mount", f"type=bind,src={src},dst={dest},readonly"])
    subprocess.run([*args, "--entrypoint", "/bin/sh", image, "-ec", """
        python -B /verify_discovery.py
        env -u UV_CONFIG_FILE uv --no-config pip install --offline --no-index --no-deps \
            --target /tmp/declared /fixture/lupa-*.whl
        PYTHONPATH=/tmp/declared python -B /verify_midea.py /fixture/midea.zip
    """], check=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory() as tmp:
        run(sys.argv[1], Path(tmp))
