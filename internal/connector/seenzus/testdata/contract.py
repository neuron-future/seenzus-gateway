"""Run reference serializers and dispatcher with a minimal read-only fixture. No HA install needed."""
import ast
import asyncio
import dataclasses
import datetime
import hashlib
import json
import logging
from pathlib import Path
import re
import runpy
import sys
import types
import uuid

ref = Path(sys.argv[1])
ns = types.SimpleNamespace
protocol = runpy.run_path(str(ref / "bridge_protocol.py"))
filters = runpy.run_path(str(ref / "entity_filters.py"))
env = dict(protocol, **{k: v for k, v in filters.items() if not k.startswith("_")})
env["__name__"] = __name__
env.update(dict(dataclass=dataclasses.dataclass, uuid=uuid, json=json, re=re, hashlib=hashlib,
                datetime=datetime.datetime, timezone=datetime.timezone, utc_now_iso=lambda: "time",
                BRIDGE_VERSION=sys.argv[2], HA_VERSION="2026.12.2", _LOGGER=logging.getLogger("contract")))

def definitions(file, names, cls=None):
    module = ast.parse((ref / file).read_text(encoding="utf-8"))
    nodes = module.body
    if cls:
        nodes = next(node.body for node in nodes if getattr(node, "name", None) == cls)
    selected = []
    for node in nodes:
        name = getattr(node, "name", None)
        if isinstance(node, ast.Assign):
            name = getattr(node.targets[0], "id", None)
        if name in names:
            selected.append(node)
    assert len(selected) == len(names), (file, names)
    exec("from __future__ import annotations\n" + ast.unparse(ast.Module(body=selected, type_ignores=[])), env)

definitions("catalog.py", ["build_catalog_device", "build_catalog_entity", "resolve_primary_domain", "build_device_catalog_payload"])
definitions("ha_dispatcher.py", ["DispatchPolicy", "DispatchResult", "DEFAULT_POLICY", "_DANGEROUS_SERVICE_DOMAINS",
            "_DANGEROUS_SERVICES", "_SENSITIVE_CONFIG_KEYS", "_is_dangerous_service", "_extract_entity_ids", "dispatch"])
definitions("coordinator.py", ["_publish_presence", "_build_state_payload", "_publish_result", "_handle_v2_command"], "BridgeCoordinator")

case = json.load(sys.stdin)
topic = protocol["build_topics"](case["root"], protocol["build_bridge_id"](case["bridge"], "fixture"))
fixture = ns(entity_id="sensor.temperature", attributes={"friendly_name": "temperature", "unit_of_measurement": "C"}, state="21")
entry = ns(device_id="d", id="stable", name=None, original_name=None, config_entry_id="account")
device = ns(name="Room")
hass = ns(states=ns(async_all=lambda: [fixture]), config_entries=ns(async_get_entry=lambda _: ns(domain="mqtt", title="Room account")))
env.update(er=ns(async_get=lambda _: ns(async_get=lambda _: entry)), dr=ns(async_get=lambda _: ns(async_get=lambda _: device)))
class Access:
    restricted = False
    def __init__(self,*_): pass
    def attributes(self, attrs): return attrs
    def fingerprint(self): return ""
    def allows(self, _): return True
    def catalog_access(self): return {"mode": "all"}
env.update(DeviceAccess=Access, sensor_display_attributes=lambda hass, eid, attrs: attrs)
catalog = env["build_device_catalog_payload"](hass, bridge_id=topic.bridge_id, source="test", correlation_id="msg", is_own_entity=lambda _:False, access=Access())
class Stub:
    def __init__(self):
        self._topics=topic
        self.hass=hass
        self.mqtt_connected=True
        self.pairing_status="bridge_ready"
        self.config_source="manual"
        self.source_id=self.source_type=self.source_name=self.pairing_session_id=self.pairing_last_error=None
        self.req_count=self.err_count=self.result_count=0
        self.last_error=None
        self.emitted=[]
    def _sync_source_metadata(self): pass
    def resolve_transport(self): return ("mqtt", None)
    def _conf(self): return {}
    def _fire(self): pass
    def _dispatch_policy(self): return env["DEFAULT_POLICY"]
    async def _publish(self, client, topic, payload, qos, retain=False):
        self.emitted.append(dict(topic=topic, body=json.loads(payload), qos=qos, retain=retain))
    async def _publish_states_for_entities(self, *args, **kw): pass
Stub._publish_result = env["_publish_result"]
s=Stub()
async def run():
    await env["_publish_presence"](s, "online", client=True)
    await s._publish_result(True, "msg", success=True, status=200, data=[])
    for msg in case["commands"]:
        await env["_handle_v2_command"](s, "topic-id", json.dumps(msg), True)
asyncio.run(run())
state=env["_build_state_payload"](s, fixture.entity_id, fixture, source="test", correlation_id="msg")
print(json.dumps(dict(topics=dataclasses.asdict(topic),catalog=catalog,state=state,emitted=s.emitted,
    defaults=dataclasses.asdict(env["DEFAULT_POLICY"]),
    internal=[filters["looks_like_internal_bridge_entity_id"](x) for x in case["entities"]])))
