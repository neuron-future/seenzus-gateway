"""Run a disposable local acceptance case. Requires Python websockets and Docker."""
import argparse
from collections import Counter
import re
import statistics
import uuid
import json
import hashlib
import os
from pathlib import Path
import secrets
import shutil
import subprocess
import sys
import tempfile
import time
from urllib import error, parse, request

from websockets.sync.client import connect

here = Path(__file__).resolve().parent
from verify_imports import MODULES
output = here.parent / "output/m0-m1"
docker = shutil.which("docker") or str(Path(os.environ["LOCALAPPDATA"]) / "Programs/DockerDesktop/resources/bin/docker.exe")
base = "http://127.0.0.1:18132"

flowroot = "/api/config/config_entries/flow"
targets = {"shopping_list", "google_translate", "radio_browser"}


def cli(*args, stdin=None):
    return subprocess.check_output([docker, *args], input=stdin, text=True, encoding="utf-8").strip()


def call(path, method="GET", body=None, token=None, form=False, timeout=150, with_status=False):
    headers = {"Content-Type":"application/x-www-form-urlencoded" if form else "application/json"}
    if token:
        headers["Authorization"] = "Bearer " + token
    data = (parse.urlencode(body) if form else json.dumps(body)).encode() if body is not None else None
    req = request.Request(base + path, data, headers, method=method)
    try:
        with request.urlopen(req,timeout=timeout) as res:
            raw=res.read()
            data=json.loads(raw) if raw else None
            return (res.status,data) if with_status else data
    except error.HTTPError as exc:
        raise RuntimeError(f"{method} {path.split('?')[0]}: HTTP {exc.code}") from None


def wait(get,seconds=150):
    until = time.monotonic() + seconds
    while time.monotonic() < until:
        try:
            value=get()
            if value: return value
        except (RuntimeError, OSError):
            pass
        time.sleep(.2)
    raise RuntimeError("Timed out waiting for HA")


def ws(token, payload):
    with connect(base.replace("http:", "ws:")+"/api/websocket",open_timeout=10,proxy=None) as socket:
        assert json.loads(socket.recv())["type"] == "auth_required"
        socket.send(json.dumps({"type":"auth","access_token":token}))
        assert json.loads(socket.recv())["type"] == "auth_ok"
        socket.send(json.dumps({"id":1,**payload}))
        result=json.loads(socket.recv(timeout=30))
        assert result["success"], payload["type"]
        return result["result"]


def elapsed(start):
    return round((time.monotonic()-start)*1000,2)


def onboard(start, launched, result, timeout=150):
    steps=wait(lambda:call("/api/onboarding",timeout=2))
    result["onboardingReadyMs"]=elapsed(start)
    result["readyAfterDockerRunMs"]=elapsed(launched)
    assert all(not s["done"] for s in steps)
    user=call("/api/onboarding/users","POST",{"name":"POC Admin","username":"pocadmin","password":secrets.token_urlsafe(20),
        "language":"zh-Hans","client_id":base+"/"}, timeout=timeout)
    auth=call("/auth/token","POST",{"grant_type":"authorization_code","code":user["auth_code"],"client_id":base+"/"},form=True)
    for s in steps:
        if s["step"]=="user": continue
        data={"client_id":base+"/","redirect_uri":base+"/"} if s["step"]=="integration" else {}
        call("/api/onboarding/"+s["step"],"POST",data,auth["access_token"])
    token=ws(auth["access_token"],{"type":"auth/long_lived_access_token","client_name":"local POC","lifespan":1})
    result["initializedMs"]=elapsed(start)
    result["initializedAfterDockerRunMs"]=elapsed(launched)
    return token


def cleanup_entries(token):
    path="/api/config/config_entries/entry"
    def candidates():
        rows=[e for e in call(path,token=token) if e["domain"] in targets and e["source"]=="onboarding"]
        return rows if {e["domain"] for e in rows} == targets else None
    entries=wait(candidates)
    removed=[]
    before={s["entity_id"] for s in call("/api/states",token=token)}
    for e in entries:
        call(path+"/"+e["entry_id"],"DELETE",token=token)
        removed.append(e["domain"])
    assert sorted(removed)==sorted(targets)
    assert not any(e["domain"] in targets and e["source"]=="onboarding" for e in call(path,token=token))
    gone={"todo.shopping_list","tts.google_translate_en_com"}
    def remaining():
        ids={e["entity_id"] for e in call("/api/states",token=token)}
        return sorted(ids) if ids.isdisjoint(gone) else None
    return {"removed":sorted(removed),"before":sorted(before),"remaining":wait(remaining)}


def flow(token, domain):
    started=time.monotonic()
    status,f=call(flowroot,"POST",{"handler":domain,"show_advanced_options":False},token,with_status=True)
    ms=elapsed(started)
    assert status==200 and f["type"]=="form" and f.get("data_schema"), domain+" flow failed"
    steps=[f["step_id"]]
    statuses=[status]
    try:
        if domain=="xiaomi_home":
            assert steps==["eula"]
            second_status,second=call(flowroot+"/"+f["flow_id"],"POST",{"eula":True},token,with_status=True)
            assert second_status==200 and second["step_id"]=="auth_config"
            steps.append(second["step_id"])
            statuses.append(second_status)
    finally:
        call(flowroot+"/"+f["flow_id"],"DELETE",token=token)
    return {"status":status,"stepStatuses":statuses,"steps":steps,"initMs":ms}


def translations(token):
    out={}
    for domain,category in [("homeassistant","services"),("mqtt","config"),("xiaomi_home","config")]:
        bylang={}
        for lang in ["en","zh-Hans"]:
            res=ws(token,{"type":"frontend/get_translations","language":lang,"category":category,"integration":[domain]})
            bylang[lang]=res["resources"]
        key=next(k for k,v in bylang["en"].items() if k.startswith(f"component.{domain}.{category}.") and
            isinstance(v,str) and bylang["zh-Hans"].get(k) and any("\u4e00"<=c<="\u9fff" for c in bylang["zh-Hans"][k]) and v!=bylang["zh-Hans"][k] and
            max(len(v),len(bylang["zh-Hans"][k]))<100)
        out[domain]={"key":key,**{lang:items[key] for lang,items in bylang.items()}}
    return out


def find_dep(name):
    code = """import importlib.util as u,json,time; t=time.perf_counter(); s=u.find_spec('aiomqtt'); print(json.dumps({'path':s.origin if s else None,'lookupMs':round((time.perf_counter()-t)*1000,3)}))"""
    return json.loads(cli("exec",name,"python","-c",code))


def check_config(token, timeout=150):
    cfg=wait(lambda:(c if (c:=call("/api/config",token=token))["state"]=="RUNNING" else None),timeout)
    assert cfg["version"]=="2026.12.1" and {"frontend","recorder"} <= set(cfg["components"])
    assert cfg["recovery_mode"] is False and "recovery_mode" not in cfg["components"] and cfg["safe_mode"] is False
    return {"state":cfg["state"],"frontend":True,"recorder":True,"recovery_mode":cfg.get("recovery_mode"),"recoveryComponent":"recovery_mode" in cfg["components"],"safe_mode":cfg.get("safe_mode")}


def sample(name):
    return [cli("stats","--no-stream","--format","{{.MemUsage}} | {{.CPUPerc}}",name) for _ in range(3)]


def log_summary(cid):
    p = subprocess.run([docker,"logs",cid],capture_output=True,check=True)
    raw=(p.stdout+p.stderr).decode("utf8","replace")
    attempts=re.findall(r"Attempting install of ([A-Za-z0-9_.-]+)",raw)
    errors=[]
    dependency_errors=[]
    for line in raw.splitlines():
        if " ERROR " not in line: continue
        logger=re.search(r"\) \[([\w.]+)\]",line)
        if "haffmpeg" in line and "ffmpeg" in line.lower() and "No such file" in line:
            errors.append("known: haffmpeg missing optional OS executable")
        else:
            errors.append(logger.group(1) if logger else "unclassified")
            if "Could not find go2rtc docker binary" in line:
                dependency_errors.append("go2rtc binary missing")
            elif logger and logger.group(1)=="homeassistant.bootstrap":
                match=re.search(r"Error setting up integration (\w+) - received exception",line)
                if match:
                    dependency_errors.append("bootstrap: "+match.group(1))
            elif logger and logger.group(1)=="homeassistant.setup":
                domains=re.findall(r"\b(?:default_config|go2rtc|ffmpeg|bluetooth|stream)\b", line)
                dependency_errors.append("setup: " + ",".join(domains))
    return {"installAttempts":dict(Counter(x.lower().replace("_","-") for x in attempts)),
            "errorCategories":dict(Counter(errors)), "dependencyErrors":dict(Counter(dependency_errors))}


def saved_cleanup(cfg):
    ce=cfg/".storage/core.config_entries"
    er=cfg/".storage/core.entity_registry"
    if not (ce.exists() and er.exists()): return False
    entries=json.loads(ce.read_bytes())["data"]["entries"]
    entities=json.loads(er.read_bytes())["data"]["entities"]
    return (bool(entries) and not any(e["source"]=="onboarding" and e["domain"] in targets for e in entries)
            and {"todo.shopping_list","tts.google_translate_en_com"}.isdisjoint(e["entity_id"] for e in entities))


def snapshot(cid, stage):
    inv = json.loads(cli("exec","-i",cid,"python","-",stdin=(here/"verify_inventory.py").read_text()))
    loaded = json.loads(cli("exec",cid,"cat","/tmp/seenzus-gateway-imports.json"))
    stage["candidatePackages"]={p:{"version":inv["packages"].get(p),"observedImport":p in loaded} for p in MODULES}
    stage["inventory"]=inv
    stage["logs"]=log_summary(cid)


def expanded_profile_result(token, cid):
    # Core may report RUNNING while slow optional integrations are still setting up.
    deadline=time.monotonic()+900
    while time.monotonic()<deadline:
        if "default_config" in call("/api/config",token=token)["components"]:
            return "loaded"
        failures=log_summary(cid)["dependencyErrors"]
        if any("default_config" in reason for reason in failures):
            return "setup_failed"
        # go2rtc is a required dependency in the pinned default_config manifest.
        if failures.get("setup: go2rtc") and failures.get("go2rtc binary missing"):
            return "required_dependency_failed:go2rtc"
        time.sleep(3)
    raise RuntimeError("No terminal setup result for default_config")


def run(args, cfg, result):
    plugins={"xiaomi_home":args.xiaomi_home.resolve(),"seenzus_bridge":args.seenzus_bridge.resolve()}
    mounts=[]
    for domain, path in plugins.items():
        assert json.loads((path/"manifest.json").read_text(encoding="utf8"))["domain"]==domain
        mounts += ["--mount",f"type=bind,source={path},target=/config/custom_components/{domain},readonly"]
    if args.baseline or args.default_config:
        shutil.copyfile(here/"configuration.yaml.tmpl",cfg/"configuration.yaml")
    if args.default_config:
        with (cfg/"configuration.yaml").open("a",encoding="utf8") as template:
            template.write("\ndefault_config:\n")
    for phase in (("A",) if args.default_config else ("A","B")):
        stage=result[phase]={}
        offline=phase=="B"
        start=time.monotonic()
        cid=cli("create","--name",f"seenzus-gateway-m0-{phase.lower()}-{uuid.uuid4().hex[:8]}",
            "--label","seenzus-gateway.verification=m0","-p",f"127.0.0.1:{args.port}:8123",
            "-e","UV_INDEX_URL="+args.index,"-e","UV_OFFLINE="+str(offline).lower(),
            "--mount",f"type=bind,source={cfg},target=/config",
            "--mount",f"type=bind,source={here/'verify_imports.py'},target=/seenzus-gateway-sample.py,readonly",
            *mounts,args.image,*boot_command(args))
        try:
            cli("start",cid)
            launched=time.monotonic()
            stage.update(container=cid[:12],offline=offline)
            stage["before"]=find_dep(cid)
            if phase=="A": token=onboard(start,launched,stage,900 if args.default_config else 150)
            stage["core"]=check_config(token,900 if args.default_config else 150)
            if args.default_config:
                stage["profileSetup"]=expanded_profile_result(token,cid)
                stage["core"]["default_config"]=stage["profileSetup"]=="loaded"
                # Compare this optional upstream bundle against v3 independently of the shipped template.
                snapshot(cid,stage)
                assert not any(stage["logs"]["installAttempts"].get(p) for p in MODULES)
                if not args.baseline:
                    assert stage["candidatePackages"]["sentry-sdk"]=={"version":None,"observedImport":False}
                print("Expanded default_config cold-start dependency observation complete",flush=True)
                continue
            stage["coldImports"]=json.loads(cli("exec",cid,"cat","/tmp/seenzus-gateway-imports.json"))
            stage["startupLogs"]=log_summary(cid)
            stage["mqtt"]=flow(token,"mqtt")
            if phase=="A":
                time.sleep(10)
                stage["steadySamples"]=sample(cid)
                # Memory is emitted by Docker in MiB for these images.
                mem=[float(s.split("MiB")[0]) for s in stage["steadySamples"]]
                stage["steadyMedianMiB"]=statistics.median(mem)
                stage["cleanup"]=cleanup_entries(token)
                assert wait(lambda:saved_cleanup(cfg),90)
            stage["bridge"]=flow(token,"seenzus_bridge")
            stage["after"]=find_dep(cid)
            stage["xiaomi"]=flow(token,"xiaomi_home")
            stage["translations"]=translations(token)
            stage["remaining"]=sorted(s["entity_id"] for s in call("/api/states",token=token))
            assert {"todo.shopping_list","tts.google_translate_en_com"}.isdisjoint(stage["remaining"])
            assert not any(e["domain"] in targets and e["source"]=="onboarding" for e in call("/api/config/config_entries/entry",token=token))
            origin=stage["after"]["path"]
            assert origin and origin.startswith("/config/deps/ha-2026.12.1-py314/")
            dep=cfg/Path(origin).relative_to("/config")
            stage["hostDep"]={"sha256":hashlib.sha256(dep.read_bytes()).hexdigest(),"mtimeNs":dep.stat().st_mtime_ns}
            snapshot(cid,stage)
            inv=stage["inventory"]
            assert wait(lambda: (cfg/"home-assistant_v2.db").is_file())
            recorder_check="import sqlite3; c=sqlite3.connect('file:/config/home-assistant_v2.db?mode=ro', uri=True); print(c.execute('SELECT COUNT(*) FROM states').fetchone()[0])"
            stage["recorderStateRows"]=wait(lambda:int(cli("exec",cid,"python","-c",recorder_check)))
            assert inv["manifests"]==1600 and inv["pyFiles"]==10973
            assert inv["pyDigest"]=="72b8c24249ca078948f4e4de6189fdda360ce13264d81c4dc926e6680b39b76c"
            assert inv["corePyFiles"]==11206
            assert inv["corePyDigest"]=="0375859b3d54a628fcb784b0b085b027bbd435269c328967b44f5192530fcf93"
            assert list(inv["frontends"].values())==[81] and not inv["bundledCustomComponents"]
            attempts=stage["logs"]["installAttempts"]
            assert not attempts.get("home-assistant-frontend")
            if phase=="A":
                assert stage["before"]["path"] is None and attempts.get("aiomqtt")==1
            else:
                assert stage["before"]["path"]==origin and not attempts and stage["hostDep"]==result["A"]["hostDep"]
            if not args.baseline:
                assert not inv["pip"] and inv["ffmpeg"] is None and inv["venvPyc"]==0
                assert all(path and path.startswith("/opt/venv/") for path in inv["authBootstrap"].values())
                assert inv["languages"]==["en","zh-Hans"]
                assert not any(not key.startswith("known:") for key in stage["logs"]["errorCategories"]), stage["logs"]["errorCategories"]
                assert not any(attempts.get(p) for p in MODULES)
            print(phase,"passed",flush=True)
        finally:
            try:
                stage["logs"]=log_summary(cid)
            finally:
                cli("rm","-f","-v",cid)


def boot_command(args):
    if not args.omission_probe:
        return ["python","/seenzus-gateway-sample.py"]
    # A/B disposable writable layers only; the baseline image remains immutable.
    return ["sh","-ec","env -u UV_CONFIG_FILE uv --no-config pip uninstall --python /opt/venv/bin/python grpcio sentry-sdk && exec python /seenzus-gateway-sample.py"]


if __name__=="__main__":
    parser=argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--image",default="seenzus-gateway-engine:2026.12.1")
    parser.add_argument("--baseline",action="store_true")
    parser.add_argument("--omission-probe",action="store_true")
    parser.add_argument("--default-config",action="store_true",help="Exercise the expanded upstream default_config profile")
    parser.add_argument("--xiaomi-home",type=Path,required=True)
    parser.add_argument("--seenzus-bridge",type=Path,required=True)
    parser.add_argument("--index",default="https://pypi.org/simple")
    parser.add_argument("--port",type=int,default=18132)
    args=parser.parse_args()
    base=f"http://127.0.0.1:{args.port}"
    output.mkdir(parents=True,exist_ok=True)
    result={"image":args.image,"imageId":cli("image","inspect","--format","{{.Id}}",args.image),"passed":False}
    if args.default_config:
        result["scope"]="upstream default_config cold-start candidate dependency probe; see core.default_config for bundle setup"
    try:
        with tempfile.TemporaryDirectory(prefix="run-",dir=output) as tmp:
            run(args,Path(tmp),result)
        result["passed"]=True
    finally:
        if args.default_config:
            filename="default-config-v3.json" if args.baseline else "default-config.json"
        else:
            filename="omission-probe.json" if args.omission_probe else "v3-reference.json" if args.baseline else "engine-acceptance.json"
        path=output/filename
        path.write_text(json.dumps(result,indent=2,ensure_ascii=False)+"\n",encoding="utf8")
