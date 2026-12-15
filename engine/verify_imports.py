"""Test-only process entry: sample already imported modules without importing the candidates."""
import json
from pathlib import Path
import runpy
import sys
import threading
import time

MODULES = {
    "hass-nabucasa": "hass_nabucasa", "boto3": "boto3", "botocore": "botocore",
    "s3transfer": "s3transfer", "grpcio": "grpc", "pycognito": "pycognito",
    "sentry-sdk": "sentry_sdk", "snitun": "snitun", "acme": "acme", "josepy": "josepy",
    "pymicro-vad": "pymicro_vad", "pyspeex-noise": "pyspeex_noise",
    "home-assistant-intents": "home_assistant_intents", "hassil": "hassil",
    "aiohasupervisor": "aiohasupervisor",
}


def sample():
    observed = set()
    path = Path("/tmp/seenzus-gateway-imports.json")
    while True:
        observed.update(name for name, module in MODULES.items() if module in sys.modules)
        temp = path.with_suffix(".new")
        temp.write_text(json.dumps(sorted(observed)))
        temp.replace(path)
        time.sleep(0.2)


if __name__ == "__main__":
    threading.Thread(target=sample, daemon=True).start()
    sys.argv = ["homeassistant", "--config", "/config"]
    runpy.run_module("homeassistant", run_name="__main__", alter_sys=True)
