"""Offline release.yml rehearsal. Requires PyYAML, Bash, Git and cryptography.

Run python -B scripts/test_ota_recovery.py. Only file:// Git transport is
enabled. A disposable bare repository pulls both refs in one transaction.
"""
import io
import json
import os
from pathlib import Path
import subprocess
import sys
import tempfile

from test_ota_release import pages, policy, ota, synthetic_release

TAG = "v" + policy.version()
REF = "refs/tags/" + TAG
API = pages.API
STATE = Path("state.json")


def event(action):
    with Path("events").open("a") as f:
        print(action, file=f)


def fake_gh(self, *args, output=None):
    """Persist API state between the workflow's separate prepare/recover commands."""
    assert self.token == "fixture"
    state = json.loads(STATE.read_text())
    record = state["record"]
    fault = os.environ["FAULT"]

    def save():
        STATE.write_text(json.dumps(state))

    if args[:2] == ("release", "create"):
        assert not record and args[2:6] == (TAG, "--draft", "--verify-tag", "--generate-notes")
        assert {Path(p).name for p in args[6:]} == pages.asset_names(TAG)
        event("draft")
        state["serial"] += 1
        state["record"] = {"id": state["serial"], "draft": True, "tag_name": TAG}
        for path in args[6:]:
            state["assets"][Path(path).name] = Path(path).read_bytes().hex()
            if fault == "upload":
                save()
                raise RuntimeError("interrupted upload")
        save()
        return b""
    if args == ("api", "--paginate", "--slurp", API):
        return json.dumps([[{"tag_name": "other"}], [record] if record else []])
    assert record
    url = f"{API}/{record['id']}"
    assets = state["assets"]
    if args == ("api", url):
        return json.dumps(record)
    if args == ("api", "--paginate", "--slurp", url + "/assets"):
        items = [{"id": i, "name": name, "state": "uploaded", "size": len(data) // 2}
                 for i, (name, data) in enumerate(assets.items(), 1)]
        return json.dumps([items[:4], items[4:]])
    if args[:3] == ("api", "-H", "Accept: application/octet-stream"):
        assert args[3].startswith(API + "/assets/")
        data = bytes.fromhex(list(assets.values())[int(args[3].split("/")[-1]) - 1])
        if output is None:
            return data
        output.write(data)
        return
    assert record["draft"]
    if args[:3] == ("api", "-X", "POST"):
        path = Path(args[args.index("--input") + 1])
        assert path.name not in assets and args[-1].endswith(url + "/assets?name=" + path.name)
        if len(assets) == 1:
            event("resume")
        assets[path.name] = path.read_bytes().hex()
    elif args == ("api", "-X", "PATCH", url, "-F", "draft=false"):
        event("promote")
        if fault == "patch":
            raise RuntimeError("interrupted promotion")
        record["draft"] = False
    else:
        raise AssertionError(args)
    save()
    return json.dumps(record)


def git(repo, *args):
    return subprocess.check_output(["git", "-C", str(repo), *args])


def rehearse(root):
    import yaml
    bash = "C:/Program Files/Git/bin/bash.exe" if os.name == "nt" else "bash"
    workflow = yaml.load(policy.read(".github/workflows/release.yml"), Loader=yaml.BaseLoader)
    jobs = workflow["jobs"]
    ci = yaml.load(policy.read(".github/workflows/ci.yml"), Loader=yaml.BaseLoader)
    commands = "\n".join(s.get("run", "") for s in ci["jobs"]["test"]["steps"])
    assert "scripts/test_ota_recovery.py" in commands and "scripts/test_release_batch.py" in commands
    assert "scripts/test_anonymous_engine.py" in commands
    for job in (jobs["inspect"], jobs["publish"]):
        trust = next(i for i, step in enumerate(job["steps"]) if step.get("id") == "trust")
        before, seed = job["steps"][trust:trust+2]
        assert "release_batch.py trust" in before["run"] and "SIGNING_KEY" not in str(before)
        assert "SIGNING_KEY" in str(seed) and seed["if"] == "steps.trust.outputs.historical != 'true'"

    gate = jobs["inspect"]["steps"][-1]["run"]
    steps = jobs["publish"]["steps"]
    assert any("scripts/test_anonymous_engine.py" in s.get("run", "") for s in steps)
    check = next(i for i, step in enumerate(steps) if step.get("id") == "pages")
    assert jobs["verify"]["if"] == "needs.inspect.outputs.build == 'true'"
    build = "steps.pages.outputs.build == 'true'"
    fresh = build + " && steps.batch.outputs.restored != 'true'"
    native, = (s for s in steps[check+1:-2] if s.get("with", {}).get("path") == "output/m3/native/")
    assert native["uses"].startswith("actions/upload-artifact@")
    assert native["if"] == fresh + " && vars.SEENZUS_GATEWAY_RUNTIME_MANIFEST_SHA256 != ''"
    assert all(s["if"] in (build, fresh) for s in steps[check+1:-2] if s is not native)
    assert "release_batch.py compare" in steps[-2]["run"]
    # Extract only the registry helper. Replace skopeo with local bytes, including errors.
    registry = next(s["run"] for s in steps if "publish_index()" in s.get("run", ""))
    helper = registry[registry.index("publish_index()"):registry.index('publish_index "oci:')]
    preflight = next(s["run"] for s in steps if "preflight_index()" in s.get("run", ""))
    read_only = preflight[preflight.index("preflight_index()"):]
    assert "copy " not in read_only and "docker login" not in read_only
    assert "docker login" not in helper and "gh " not in helper
    for mode, ok, writes in (("new", True, 1), ("same", True, 0), ("changed", False, 0),
                             ("offline", False, 0), ("ambiguous", False, 0), ("bad_readback", False, 1)):
        case = root / mode
        case.mkdir()
        fixture = r"""
set -euo pipefail
export RUNNER_TEMP=.
skopeo() {
  if [[ "$1" == copy ]]; then
    echo copy >> writes
    echo "$wanted" > registry.digest
  elif [[ "$3" == oci-archive:* ]]; then
    printf 'image'
  elif [[ "$MODE" == ambiguous ]]; then
    echo "unauthorized: manifest unknown" >&2
    return 1
  elif [[ "$MODE" == offline ]]; then
    echo "authorization failed" >&2
    return 1
  elif [[ "$MODE" == changed || "$MODE" == bad_readback && -e writes ]]; then
    printf 'other'
  elif [[ "$MODE" == same || -e writes ]]; then
    printf 'image'
  else
    echo "manifest unknown" >&2
    return 1
  fi
}
wanted="sha256:$(printf 'image' | sha256sum | cut -d' ' -f1)"
"""
        probe = fixture + """
export GITHUB_ENV=environment
engine=2026.12.2
ENGINE_REF="example.invalid/engine@$wanted"
for GITHUB_REF_NAME in v0.3.2 v0.3.3; do
""" + read_only + """
  [[ "$engine_target" == "example.invalid/engine:2026.12.2-gateway-${GITHUB_REF_NAME#v}" ]]
done
"""
        result = subprocess.run([bash, "--noprofile", "--norc"], cwd=case, input=probe.encode(),
                                capture_output=True, env=dict(os.environ, MODE=mode))
        assert (result.returncode == 0) == (mode in ("same", "new", "bad_readback")), (mode, result.stderr)
        assert not (case / "writes").exists()
        if mode == "same":
            assert (case / "environment").read_text().splitlines() == [
                "ENGINE_TARGET=example.invalid/engine:2026.12.2-gateway-" + v for v in ("0.3.2", "0.3.3")]
            # A drift on the second tag alone must also stop the transaction.
            conflict = probe.replace('elif [[ "$MODE" == ambiguous ]]; then',
                                     'elif [[ "${!#}" == docker://ghcr.io/* ]]; then printf other; '
                                     'elif [[ "$MODE" == ambiguous ]]; then')
            result = subprocess.run([bash, "--noprofile", "--norc"], cwd=case, input=conflict.encode(),
                                    capture_output=True, env=dict(os.environ, MODE=mode))
            assert result.returncode != 0 and not (case / "writes").exists()
        probe = fixture + helper + '\npublish_index oci:fixture example.invalid/image:1 "$wanted"\n'
        result = subprocess.run([bash, "--noprofile", "--norc"], cwd=case, input=probe.encode(),
                                capture_output=True, env=dict(os.environ, MODE=mode))
        assert (result.returncode == 0) == ok, (mode, result.stderr)
        log = case / "writes"
        assert (log.read_text().split() if log.exists() else []) == ["copy"] * writes
    print("PASS preflight two gateway versions, control drift, registry initial, same, changed, offline, ambiguous and bad readback", flush=True)
    inspect = steps[check]["run"]
    publish = steps[-3]["run"]
    gate_command = 'env -i /usr/bin/python3 -I -S -B scripts/anonymous_engine.py "$ENGINE_REF" --batch'
    assert inspect.count(gate_command) == publish.count(gate_command) == 1
    atomic = 'git -C "$repo" push --atomic origin HEAD:refs/heads/main "$tag:$tag"'
    assert publish.count(atomic) == 1
    publish = publish.replace(atomic, r'''
          echo atomic >> events
          if [[ "$FAULT" == race ]]; then
            git -C public.git fetch --atomic --no-tags ../rival HEAD:refs/heads/main "$tag:$tag"
          fi
          git -C public.git fetch --atomic --no-tags "../$repo" HEAD:refs/heads/main "$tag:$tag"
    ''')
    key = ota.signer(io.BytesIO(os.urandom(32)))
    pin = ota.public_hex(key)
    synthetic_release(root / "release", key)
    synthetic_release(root / "other", key, "2")
    import distribution as dist
    import engine_sources as sources

    def signed_sources(name):
        folder = root / name
        docs = root / (name + "-sources")
        docs.mkdir()
        (docs / sources.packages.NAME).write_bytes((folder / sources.packages.NAME).read_bytes())
        (docs / sources.archive_name(TAG)).write_bytes(b"synthetic source")
        (docs / sources.SUMS).write_bytes("".join(
            f"{sources.digest(docs / filename)}  {filename}\n"
            for filename in [sources.packages.NAME, sources.archive_name(TAG)]).encode())
        proofs = root / (name + "-proofs")
        dist.sign(folder, TAG, docs, proofs, key)
        return {f"ota/stable/{TAG}/{p}": (proofs / p).read_bytes() for p in dist.PROOFS}

    signed_sources("release")
    rival_proofs = signed_sources("other")
    git(root, "init", "-q", "-b", "main", "base")
    git(root / "base", "commit", "-qm", "base", "--allow-empty")
    env = dict(os.environ, HARNESS=Path(__file__).resolve().as_posix(), OTA_PUBLIC_KEY_HEX=pin, HISTORICAL="false", CHANNEL_PIN=pin, ROTATION_TO="", RESTORED="true",
               GITHUB_REF_NAME=TAG, GH_TOKEN="fixture", SEENZUS_GATEWAY_OTA_PAGES_DEPLOY_KEY="fixture",
               PUBLIC_COMMIT=git(root / "base", "rev-parse", "HEAD").decode().strip(),
               RUNNER_TEMP=".", GITHUB_OUTPUT="result", PYTHON=sys.executable.replace("\\", "/"))

    def step(script, fault, **extra):
        script = script.replace("git@github.com:neuron-future/seenzus-gateway-releases.git", '"$BARE"')
        script = script.replace("/usr/bin/python3 -B scripts/ota_pages.py", '"$PYTHON" -B "$HARNESS" cli')
        script = script.replace("$RUNNER_TEMP/sources/", "../release-sources/")
        script = script.replace("$RUNNER_TEMP/proofs", "../release-proofs")
        script = script.replace(gate_command, 'if [[ "$FAULT" == anonymous ]]; then echo anonymous-denied >&2; exit 1; fi')
        assert "anonymous_engine.py" not in script
        export = Path(tempfile.mkdtemp(dir=case)).name
        script = script.replace("$RUNNER_TEMP/verified/", export + "/")
        assert " push " not in script and "git@" not in script and "gh " not in script
        (case / "result").write_text("")
        result = subprocess.run([bash, "--noprofile", "--norc"], cwd=case, input=script.encode(),
                                capture_output=True, env=dict(env, FAULT=fault, BARE=bare.as_uri(), **extra))
        assert not list(case.glob("seenzus-gateway-pages.*"))
        return result, (case / "result").read_text().strip()

    def run(fault, expected, error=""):
        (case / "events").write_text("")
        result, decision = step(gate, fault)
        assert result.returncode == 0 and decision in ("build=true", "build=false"), result.stderr
        result, build = step(inspect, fault, BUILD_ALLOWED=decision.split("=")[1])
        if result.returncode == 0 and build == "build=true":
            assert decision == build
            (case / "events").write_text("build\n")
            result, _ = step(publish, fault)
        actions = (case / "events").read_text().split()
        state = json.loads((case / STATE).read_text())
        print(case.name, fault, "exit", result.returncode, actions, state["record"],
              "assets", len(state["assets"]), flush=True)
        assert actions == expected.split(), result.stderr
        assert (result.returncode != 0) == bool(error) and error.encode() in result.stderr, result.stderr
        return state

    for name in ("first", "race", "patch", "published", "upload"):
        case = root / name
        case.mkdir()
        bare = case / "public.git"
        git(case, "clone", "-q", "--bare", str(root / "base"), str(bare))
        (case / STATE).write_text(json.dumps(dict(serial=0, record=None, assets={})))
        if name == "first":
            snapshot = git(bare, "show-ref")
            denied = run("anonymous", "build", "anonymous-denied")
            assert not denied["record"] and not denied["assets"] and git(bare, "show-ref") == snapshot
        if name == "race":
            rival = case / "rival"
            git(case, "clone", "-q", str(bare), "rival")
            pages.stage(rival, pages.public_files(root / "other", TAG, pin.encode()) | rival_proofs, pin.encode())
            git(rival, "commit", "-qm", "rival")
            git(rival, "tag", "-a", TAG, "-m", "rival")
            state = run("race", "build draft atomic", "rejected")
            assert state["record"]["draft"] and len(state["assets"]) == len(pages.asset_names(TAG))
            snapshot = git(bare, "show-ref")
            assert git(bare, "rev-parse", REF) == git(rival, "rev-parse", REF)
            assert run("", "", "Private asset differs") == state
            assert git(bare, "show-ref") == snapshot
            continue
        if name == "upload":
            partial = run("upload", "build draft", "interrupted upload")
            assert partial["record"]["draft"] and len(partial["assets"]) == 1
            assert REF.encode() not in git(bare, "show-ref")
            state = run("", "build resume atomic promote")
            assert state["record"]["id"] == partial["record"]["id"]
        elif name == "patch":
            draft = run("patch", "build draft atomic promote", "interrupted promotion")
            assert draft["record"]["draft"]
            snapshot = git(bare, "show-ref")
            assert run("anonymous", "", "anonymous-denied") == draft
            assert git(bare, "show-ref") == snapshot
            proof = root / "release-proofs" / dist.ZIP_SUMS
            original = proof.read_bytes()
            proof.write_bytes(original + b"changed")
            assert run("", "", "Published mapping differs") == draft
            proof.write_bytes(original)
            state = run("", "promote")
            assert git(bare, "show-ref") == snapshot and state["assets"] == draft["assets"]
        else:
            state = run("", "build draft atomic promote")
        assert not state["record"]["draft"] and set(state["assets"]) == pages.asset_names(TAG)
        assert git(bare, "rev-parse", REF + "^{commit}") == git(bare, "rev-parse", "main")
        if name == "published":
            docs = case / "docs"
            git(case, "clone", "-q", str(bare), "docs")
            git(docs, "commit", "-qm", "public documentation", "--allow-empty")
            git(bare, "fetch", "--no-tags", str(docs), "HEAD:refs/heads/main")
            snapshot = git(bare, "show-ref")
            assert run("", "") == state and git(bare, "show-ref") == snapshot
            git(case, "clone", "--depth=1", "--no-checkout", "--no-tags", bare.as_uri(), "next")
            previous = pages.previous_release(case / "next")
            assert previous["oid"] == git(bare, "rev-parse", REF).decode().strip()
            assert previous["tag"] == TAG and len(previous["assets"]) == 5
            # Rotation advances stable independently. The immutable old tag
            # and private attachment set are still verified with the old pin.
            del key
            current = ota.signer(io.BytesIO(os.urandom(32)))
            current_pin = ota.public_hex(current)
            channel = docs / "ota/stable"
            manifest = json.loads((channel / ota.MANIFEST).read_bytes())
            manifest["version"] = "99.0.0"
            raw = json.dumps(manifest).encode()
            (channel / ota.MANIFEST).write_bytes(raw)
            (channel / ota.SIGNATURE).write_bytes(current.sign(raw))
            (channel / ota.PUBLIC).write_bytes((current_pin + "\n").encode())
            git(docs, "commit", "-qam", "next signed stable")
            git(bare, "fetch", "--no-tags", str(docs), "HEAD:refs/heads/main")
            snapshot = git(bare, "show-ref")
            result, _ = step(inspect, "anonymous", HISTORICAL="true", CHANNEL_PIN=current_pin,
                             BUILD_ALLOWED="false", ROTATION_TO=pin)
            assert result.returncode != 0 and b"anonymous-denied" in result.stderr, result.stderr
            for approval, ok in ((pin, False), (current_pin, True)):
                for command in (gate, inspect):
                    result, flag = step(command, "", HISTORICAL="true", CHANNEL_PIN=approval,
                                        BUILD_ALLOWED="false", ROTATION_TO=pin)
                    assert (result.returncode == 0) == ok and flag != "build=true", result.stderr
            assert git(bare, "show-ref") == snapshot and json.loads((case / STATE).read_text()) == state
            print("PASS historical recovery without old seed, independent current pin and unchanged refs", flush=True)


if __name__ == "__main__":
    if not __debug__:
        raise SystemExit("Assertions must be enabled")
    if sys.argv[1:] and sys.argv[1] == "cli":
        del sys.argv[1]
        pages.Releases.gh = fake_gh
        policy.OUTPUT = Path.cwd().parent
        pages.main()
    else:
        for name in list(os.environ):
            if name.startswith(("GH_", "GITHUB_", "GIT_")):
                del os.environ[name]
        os.environ.update(GIT_ALLOW_PROTOCOL="file", GIT_CONFIG_NOSYSTEM="1", GIT_CONFIG_GLOBAL=os.devnull,
                          GIT_CONFIG_COUNT="1", GIT_CONFIG_KEY_0="core.hooksPath", GIT_CONFIG_VALUE_0="/dev/null",
                          GIT_AUTHOR_NAME="Test", GIT_AUTHOR_EMAIL="test@example.org",
                          GIT_COMMITTER_NAME="Test", GIT_COMMITTER_EMAIL="test@example.org")
        with tempfile.TemporaryDirectory(prefix="ota-recovery-") as scratch:
            rehearse(Path(scratch))
        print("PASS 5/5, scratch removed")
