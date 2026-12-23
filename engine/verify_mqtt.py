"""Boot a disposable, offline engine with an isolated loopback MQTT broker.

This file doubles as the temporary integration inside the test container.
The host needs local copies of the candidate image and eclipse-mosquitto:2.
"""

import argparse
import asyncio
import json
import logging
import os
import secrets
import subprocess
import time
import traceback
from pathlib import Path
from types import MappingProxyType
from unittest.mock import patch


def docker(*args, timeout=60):
    return subprocess.run(
        ["docker", *args], check=False, capture_output=True, text=True, timeout=timeout
    )


def verify(image, platform):
    name = "engine-check-" + secrets.token_hex(8)
    result = docker(
        "image", "inspect", "--format", "{{.Os}}/{{.Architecture}} {{.Id}}", image
    )
    if result.returncode or not result.stdout.startswith(platform + " "):
        raise RuntimeError("Missing local engine image or wrong architecture")
    print(result.stdout.strip(), flush=True)
    broker = docker(
        "run",
        "--pull=never",
        "--rm",
        "--network",
        "none",
        "--name",
        name + "-broker",
        "-d",
        "eclipse-mosquitto:2",
    )
    if broker.returncode:
        raise RuntimeError("Cannot start local test broker")
    cid = broker.stdout.strip()
    try:
        command = r"""set -eu
mkdir -p /config/custom_components/mqtt_check
cp /check.py /config/custom_components/mqtt_check/__init__.py
echo '{"domain":"mqtt_check","name":"MQTT check","version":"1.0.0","requirements":[],"dependencies":[],"codeowners":[],"documentation":"https://example.invalid"}' >/config/custom_components/mqtt_check/manifest.json
cp /usr/local/share/seenzus-gateway/configuration.yaml /config/configuration.yaml
printf '\nmqtt_check:\n' >>/config/configuration.yaml
exec /bin/sh /usr/local/bin/seenzus-gateway-engine-entry python -m homeassistant --config /config --skip-pip"""
        result = docker(
            "run",
            "--platform",
            platform,
            "--rm",
            "--pull=never",
            "--name",
            name,
            "--network",
            "container:" + cid,
            "--tmpfs",
            "/config:rw,size=256m",
            "--mount",
            f"type=bind,src={Path(__file__).resolve()},dst=/check.py,readonly",
            "--entrypoint",
            "/bin/sh",
            image,
            "-ec",
            command,
            timeout=900,
        )
        for line in result.stdout.splitlines():
            if line.startswith("MQTT-CHECK "):
                print(line, flush=True)
        if result.returncode or "MQTT-CHECK COMPLETE" not in result.stdout.splitlines():
            raise RuntimeError("Offline engine regression failed")
    finally:
        if (
            docker(
                "inspect", "--format", "{{.HostConfig.NetworkMode}}", name
            ).stdout.strip()
            == "container:" + cid
        ):
            docker("rm", "-f", name)
        docker("rm", "-f", cid)


def report(text):
    print("MQTT-CHECK", text, flush=True)


async def async_setup(hass, config):
    from homeassistant.const import EVENT_HOMEASSISTANT_STARTED

    async def run(event):
        try:
            async with asyncio.timeout(360):
                await probe(hass)
        except Exception as e:  # noqa: BLE001 - omit messages from container logs
            report(
                "FAIL "
                + type(e).__name__
                + " "
                + " ".join(
                    x.name + ":" + str(x.lineno)
                    for x in traceback.extract_tb(e.__traceback__)
                )
            )
            os._exit(1)
        report("COMPLETE")
        await hass.async_stop()

    hass.bus.async_listen_once(EVENT_HOMEASSISTANT_STARTED, run)
    return True


async def probe(hass):
    import meteorjson
    import orjson
    from homeassistant.components import mqtt
    from homeassistant.components.mqtt.entity import MqttEntity
    from homeassistant.components.mqtt.models import DATA_MQTT
    from homeassistant.config_entries import ConfigEntry
    from homeassistant.const import __version__
    from homeassistant.helpers import device_registry as dr
    from homeassistant.helpers import entity_registry as er

    assert orjson is meteorjson
    report("PASS JSON import redirect")
    assert (
        __version__ == "2026.12.2"
        and {"api", "websocket_api", "recorder"} <= hass.config.components
    )
    report("PASS offline cold boot " + __version__)
    entry = ConfigEntry(
        domain="mqtt",
        data={"broker": "127.0.0.1", "port": 1883, "protocol": "5"},
        source="user",
        version=2,
        minor_version=1,
        discovery_keys=MappingProxyType({}),
        title="fixture",
        options={},
        unique_id=None,
        subentries_data=None,
    )
    await hass.config_entries.async_add(entry)
    assert entry.state.value == "loaded"
    reg = er.async_get(hass)
    devices = dr.async_get(hass)

    def lookup(key):
        return reg.async_get_entity_id("sensor", "mqtt", key)

    async def send(topic, value):
        await mqtt.async_publish(
            hass,
            topic,
            json.dumps(value) if isinstance(value, dict) else value,
            1,
            topic == "check/value",
        )

    async def wait(check):
        async with asyncio.timeout(45):
            while not check():
                await asyncio.sleep(0.08)

    await asyncio.sleep(2)

    def cfg(uid, enabled=True):
        return {
            "name": uid,
            "unique_id": uid,
            "state_topic": "check/value",
            "enabled_by_default": enabled,
        }

    one = "homeassistant/sensor/check1/config"
    await send(one, cfg("check1"))
    await wait(lambda: lookup("check1") and hass.states.get(lookup("check1")))
    # Discovery can register the entity before the broker acknowledges its state subscription.
    await asyncio.sleep(1)
    for v in ["42", "43"]:
        await send("check/value", v)
        await wait(lambda v=v: hass.states.get(lookup("check1")).state == v)
    report("PASS discovery + two state transitions")

    class Counter(logging.Handler):
        n = 0

        def emit(self, r):
            if "qos" in r.getMessage() and "expected int" in r.getMessage():
                self.n += 1

    counter = Counter()
    logging.getLogger().addHandler(counter)
    for i in (1, 2):
        await send(one, dict(cfg("check1"), qos="bad"))
        await wait(lambda i=i: counter.n == i)
    assert hass.states.get(lookup("check1")).state == "43"
    report("PASS #197679 revalidate rejected updates")
    t = "homeassistant/device/check2/config"
    doc = {
        "dev": {"ids": ["check2"], "name": "pair"},
        "o": {"name": "test"},
        "cmps": {"a": dict(cfg("first"), p="sensor")},
    }
    started = asyncio.Event()
    allow = asyncio.Event()
    orig = MqttEntity.async_added_to_hass

    async def block(self):
        started.set()
        await allow.wait()
        await orig(self)

    with patch.object(MqttEntity, "async_added_to_hass", block):
        await send(t, doc)
        await wait(started.is_set)
        processing = hass.data[DATA_MQTT].discovery_pending_discovered
        assert len(processing) == 1
        pending = next(iter(processing.values()))["pending"]
        assert not pending
        doc["cmps"]["b"] = dict(cfg("second"), p="sensor")
        await send(t, doc)
        await wait(lambda: bool(pending))
        allow.set()
        await wait(
            lambda: all(
                lookup(k) and hass.states.get(lookup(k)) for k in ("first", "second")
            )
        )
    report("PASS #197663 queued while first component blocked")
    dev = {"identifiers": ["check3"], "name": "test3"}
    for k in ("enabled", "disabled"):
        await send(
            f"homeassistant/sensor/{k}/config", dict(cfg(k, k == "enabled"), device=dev)
        )
        await wait(lambda k=k: lookup(k))
    device = reg.async_get(lookup("disabled")).device_id
    assert reg.async_get(lookup("disabled")).disabled
    await send("homeassistant/sensor/enabled/config", "")
    await wait(lambda: not lookup("enabled"))
    await asyncio.sleep(0.5)
    assert lookup("disabled") and devices.async_get(device)
    await send("homeassistant/sensor/disabled/config", "")
    await wait(lambda: not lookup("disabled") and not devices.async_get(device))
    report("PASS #197676 disabled entity retains device")
    doc["cmps"]["c"] = dict(cfg("reuse", False), p="sensor")
    await send(t, doc)
    await wait(lambda: lookup("reuse"))
    assert reg.async_get(lookup("reuse")).disabled
    reg.async_remove(lookup("reuse"))
    await asyncio.sleep(0.5)
    assert (
        hass.data[DATA_MQTT].discovery_discovered_and_disabled.get_discovery_hash(
            ("sensor", "mqtt", "reuse")
        )
        is None
    )
    await send("homeassistant/sensor/replacement/config", cfg("reuse"))
    await wait(lambda: lookup("reuse") and hass.states.get(lookup("reuse")))
    replacement = lookup("reuse")
    doc["cmps"]["c"] = {"p": "sensor"}
    await send(t, doc)
    await asyncio.sleep(1)
    assert lookup("reuse") == replacement and hass.states.get(replacement)
    report("PASS #197678 deleted disabled component and replacement")


if __name__ == "__main__":
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("image")
    parser.add_argument(
        "--platform", required=True, choices=["linux/amd64", "linux/arm64"]
    )
    args = parser.parse_args()
    start = time.monotonic()
    verify(args.image, args.platform)
    print(f"elapsed {time.monotonic() - start:.2f}s")
