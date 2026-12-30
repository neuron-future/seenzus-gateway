"""GitHub-hosted jobs for one manual dual-native OCI trial. No registry writes."""
import argparse
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import tempfile
import threading
import time

import engine_candidate as candidate
from engine_packages import ARCHES
from engine_sources import check
import verify_engine_start as start

REPO = "neuron-future/seenzus-gateway"
CONTEXT = (".dockerignore", "LICENSE", "NOTICE", "THIRD_PARTY_NOTICES.txt", "engine/Dockerfile",
           "engine/configuration.yaml.tmpl", "engine/entrypoint.sh", "engine/prepare_image.py",
           "engine/trim_arm64.py", "engine/extract_base_reqs.py")


def command(*args):
    return subprocess.check_output(args, text=True).strip()


def identity(env):
    check(env["GITHUB_REPOSITORY"] == REPO and env["GITHUB_EVENT_NAME"] == "workflow_dispatch"
          and env["GITHUB_REF"] == "refs/heads/main" and env["PROTECTED"] == "true"
          and env["WORKFLOW_SHA"] == env["GITHUB_SHA"], "Expected protected main dispatch")
    for name in ("SOURCE_SHA", "SOURCE_TREE", "GITHUB_SHA"):
        check(re.fullmatch("[0-9a-f]{40}", env[name]), "Expected full lowercase Git object ID")
    for name in ("GITHUB_RUN_ID", "GITHUB_RUN_ATTEMPT"):
        check(re.fullmatch("[1-9][0-9]*", env[name]), "Invalid workflow run")
    return {"source": env["SOURCE_SHA"], "tree": env["SOURCE_TREE"], "main": env["GITHUB_SHA"],
            "run": env["GITHUB_RUN_ID"], "attempt": env["GITHUB_RUN_ATTEMPT"]}


def gate(ids):
    # Exclude side-branch commits reachable only through a merge's second parent.
    head = ids["main"]
    check(command("git", "rev-parse", "HEAD") == head and
          ids["source"] in command("git", "rev-list", "--first-parent", head).splitlines(),
          "Expected a reviewed mainline commit")
    check(command("git", "rev-parse", ids["source"] + "^{tree}") == ids["tree"],
          "Reviewed tree mismatch")


def context(ids, dest):
    # Read unfiltered bytes from this tree. No branch scripts, checkout credentials
    # or .git directory enter the build context.
    dest.mkdir()
    rows = command("git", "ls-tree", "-r", ids["tree"], "--", *CONTEXT, "engine")
    selected = set()
    for row in rows.splitlines():
        info, name = row.split("\t")
        if name not in CONTEXT and not re.fullmatch(r"engine/constraints-[0-9.]+\.txt", name):
            continue
        mode, kind, blob = info.split()
        check(mode in ("100644", "100755") and kind == "blob", "Unsafe engine input")
        path = dest / name
        path.parent.mkdir(exist_ok=True)
        path.write_bytes(subprocess.check_output(["git", "cat-file", "blob", blob]))
        selected.add(name)
    check(set(CONTEXT) < selected, "Missing engine input or constraints")


def native(arch):
    machine = {"amd64": "x86_64", "arm64": "aarch64"}[arch]
    check(not os.environ.get("DOCKER_HOST") and not os.environ.get("DOCKER_CONTEXT") and
          command("docker", "context", "show") == "default", "Expected local default Docker")
    check(command("uname", "-m") == machine and
          command("docker", "version", "--format", "{{.Server.Os}}/{{.Server.Arch}}") == "linux/" + arch,
          "Expected native Linux host and Docker daemon")
    check(not any(Path("/proc/sys/fs/binfmt_misc").glob("qemu-*")), "QEMU is forbidden")


def build_once(arch, context_dir, target):
    args = ["docker", "buildx", "build", "--builder", "native", "--platform", "linux/" + arch,
            "--progress=plain", "--provenance=false", "--sbom=false", "--output",
            f"type=oci,dest={target},tar=false,compression=gzip,force-compression=true",
            "-f", "engine/Dockerfile", "."]
    before = time.monotonic()
    hits = 0
    with subprocess.Popen(args, cwd=context_dir, stdout=subprocess.PIPE, stderr=subprocess.STDOUT,
                          text=True, errors="replace") as proc:
        for line in proc.stdout:
            if re.fullmatch(r"#\d+ CACHED\s*", line):
                hits += 1
            # Do not forward arbitrary build output as Actions workflow commands.
            if re.match(r"^#\d+ (CACHED|DONE|ERROR)", line):
                print(line.rstrip(), flush=True)
        if proc.wait():
            raise RuntimeError("Native build failed")
    return {"seconds": time.monotonic() - before, "cached_steps": hits}


def build(base, ids, arch):
    gate(ids)
    native(arch)
    src, out = base / "src", base / "single"
    context(ids, src)
    initial = shutil.disk_usage(base).used
    samples = [initial]
    done = threading.Event()

    def monitor():
        while not done.wait(1):
            samples.append(shutil.disk_usage(base).used)

    watcher = threading.Thread(target=monitor)
    watcher.start()
    try:
        subprocess.run(["docker", "buildx", "create", "--name", "native", "--driver",
                        "docker-container", "--bootstrap", "unix:///var/run/docker.sock"], check=True)
        with tempfile.TemporaryDirectory(dir=base) as tmp:
            layout = Path(tmp) / "oci"
            cold = build_once(arch, src, layout)
            manifest = candidate.export(layout, out, arch)
            samples.append(shutil.disk_usage(base).used)
        with tempfile.TemporaryDirectory(dir=base) as tmp:
            warm = build_once(arch, src, Path(tmp) / "oci")
            samples.append(shutil.disk_usage(base).used)
    finally:
        done.set()
        watcher.join()
    peak = max(max(samples), shutil.disk_usage(base).used)
    evidence = {"manifest": manifest, "cold": cold, "same_vm_warm": warm, "cross_run_cache": False,
                "disk_used_peak_bytes": peak, "disk_growth_peak_bytes": peak - initial,
                "oci_bytes": (out / candidate.IMAGE).stat().st_size}
    return candidate.seal(out, ids, arch, evidence)


def smoke(base, ids, pin, arch):
    native(arch)
    before = time.monotonic()
    folder = base / "merged"
    evidence = candidate.verify(folder, ids, "merged", pin)
    layout = base / "layout"
    config = candidate.inspect_merged(folder, layout, evidence, arch)
    tag = "engine-candidate:local"
    subprocess.run(["skopeo", "--override-os", "linux", "--override-arch", arch, "copy",
                    "oci:" + str(layout), "docker-daemon:" + tag], check=True)
    check(start.docker("image", "inspect", "--format", "{{.Id}}", tag) == config, "Wrong loaded config")
    times = start.smoke(config, arch, 300, restart=True)
    return dict(times, platform=arch, merged=pin, seconds=time.monotonic() - before)


def finalize(base, ids, pin, receipts, transfers):
    folder = base / "merged"
    evidence = candidate.verify(folder, ids, "merged", pin)
    for arch in ARCHES:
        receipt = receipts[arch]
        check(receipt["platform"] == arch and receipt["merged"] == pin and
              all(receipt[t] > 0 for t in ("first_seconds", "restart_seconds", "seconds")),
              "Missing native offline checks for this index")
    evidence.update(smoke=receipts, transfers=transfers, merged_record=pin)
    # The final directory appears only after both receipts and the downloaded
    # bytes have passed. Keep the verified, already compressed layers unchanged.
    with tempfile.TemporaryDirectory(dir=base) as tmp:
        out = Path(tmp) / "out"
        out.mkdir()
        for name in candidate.DUAL:
            (folder / name).rename(out / name)
        result = candidate.seal(out, ids, "candidate", evidence)
        out.rename(base / "candidate")
        return result


def output(key, value):
    with open(os.environ["GITHUB_OUTPUT"], "a", encoding="utf8") as stream:
        print(f"{key}={value}", file=stream)


def upload_metrics(env):
    code = env["ARTIFACT_DIGEST"].removeprefix("sha256:")
    check(re.fullmatch("[a-f0-9]{64}", code), "Missing artifact digest")
    return {"artifact_sha256": code, "upload_seconds": time.time() - float(env["UPLOAD_START"])}


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("job", choices=("gate", "build", "merge", "smoke", "finalize", "uploaded", "summary"))
    job = parser.parse_args().job
    env = os.environ
    ids = identity(env)
    base = Path(env["RUNNER_TEMP"]) / "oci-trial"
    base.mkdir(exist_ok=True)
    if job == "gate":
        gate(ids)
        output("started", time.time())
        return
    if job == "build":
        pin = build(base, ids, env["ARCH"])
    elif job == "merge":
        pins = {a: env["PIN_" + a.upper()] for a in ARCHES}
        pin = candidate.merge(base, base / "merged", ids, pins)
    elif job == "smoke":
        output("receipt", json.dumps(smoke(base, ids, env["PIN"], env["ARCH"])))
        return
    elif job == "finalize":
        receipts = {a: json.loads(env["SMOKE_" + a.upper()]) for a in ARCHES}
        transfers = {a: json.loads(env["UPLOAD_" + a.upper()]) for a in (*ARCHES, "merged")}
        pin = finalize(base, ids, env["PIN"], receipts, transfers)
    elif job == "uploaded":
        output("upload", json.dumps(upload_metrics(env)))
        return
    else:
        record = json.loads((base / "candidate" / candidate.RECORD).read_bytes())
        record.update(final_upload=upload_metrics(env), elapsed_since_gate_seconds=time.time() - float(env["START"]),
                      candidate_record_sha256=env["PIN"])
        with open(env["GITHUB_STEP_SUMMARY"], "a", encoding="utf8") as stream:
            print("## Unsigned native OCI candidate\n\n```json", file=stream)
            print(json.dumps(record, indent=2), "```", sep="\n", file=stream)
        return
    output("pin", pin)
    output("upload_start", time.time())


if __name__ == "__main__":
    main()
