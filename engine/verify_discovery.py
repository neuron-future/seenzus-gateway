"""Run with local Core, no network or operator data. See docs/COMMUNITY.md."""

import asyncio
import importlib.util
import json
import os
from pathlib import Path
import shutil
import subprocess
import sys
import tempfile
from types import SimpleNamespace

from homeassistant import config_entries, core, loader
from homeassistant.components.network import async_get_network
from homeassistant.exceptions import Unauthorized
from homeassistant.helpers.translation import async_get_translations


async def check(root, publish=None, *, restarted=False):
    components = root / "custom_components"
    hass = core.HomeAssistant(str(root))
    loader.async_setup(hass)
    hass.config.skip_pip = not publish
    hass.config_entries = config_entries.ConfigEntries(hass, {})
    domain = "midea_auto_cloud" if publish else "fixture_light"
    if not restarted:
        # Start without a custom_components directory, then install the helper.
        assert not components.exists()
        assert domain not in await loader.async_get_config_flows(hass)
    if publish:
        shutil.copytree("/loader", components / "seenzus_loader")
        loader.async_mount_config_dir(hass)
        loader.async_clear_custom_components_cache(hass)
        integration = await loader.async_get_integration(hass, "seenzus_loader")
        component = await integration.async_get_component()
        network = await async_get_network(hass)
        # A network-none container has no default multicast route. Mark the
        # loopback adapter explicitly so the resolver skips default multicast.
        for adapter in network.adapters:
            adapter["enabled"] = adapter["name"] == "lo"
            adapter["default"] = False
    else:
        spec = importlib.util.spec_from_file_location("helper", "/loader/__init__.py")
        component = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(component)
    assert await component.async_setup(hass, {})

    async def discover(name, admin=True, verify=False):
        command = "seenzus_loader/verify_flow" if verify else "seenzus_loader/discover"
        handler, schema = hass.data["websocket_api"][command]
        response = asyncio.get_running_loop().create_future()
        conn = SimpleNamespace(
            user=SimpleNamespace(is_admin=admin),
            send_result=lambda _, result: response.set_result(result),
            async_handle_exception=lambda _, error: response.set_exception(error),
        )
        handler(hass, conn, schema({"id": 1, "type": command, "domain": name}))
        result = await asyncio.wait_for(response, 10)
        assert result["domain"] == name and result["flow_imported"] is result["ready"]
        return result["ready"]

    if restarted:
        assert await discover("fixture_broken", verify=True)
        result = await hass.config_entries.flow.async_init("fixture_broken", context={"source": "user"})
        assert result["type"] == "form" and result["step_id"] == "user"
        await hass.async_stop(force=True)
        print("PASS: fresh process verified the previously unavailable form")
        return

    for verify in (False, True):
        try:
            await discover(domain, False, verify)
        except Unauthorized:
            pass
        else:
            raise AssertionError("non-admin access")
    assert not await discover(domain)
    assert not await discover("../invalid")
    module = f"custom_components.{domain}"
    if not publish:
        components.mkdir()
        assert not await discover(domain)
    assert importlib.util.find_spec(module) is None
    stamp = components.stat()
    dest = root / "stage"
    if publish:
        publish(dest)
    else:
        fixture(dest)
    dest.rename(components / domain)
    # Model coarse directory timestamps. The stale finder must actually miss.
    os.utime(components, ns=(stamp.st_atime_ns, stamp.st_mtime_ns))
    assert importlib.util.find_spec(module) is None
    assert domain not in await loader.async_get_config_flows(hass)
    assert await discover(domain)
    assert f"{module}.config_flow" in sys.modules
    assert domain in await loader.async_get_config_flows(hass)
    assert not hass.config_entries.flow.async_progress()
    assert not await discover(domain)
    assert await discover(domain, verify=True)
    if not publish:
        texts = await async_get_translations(hass, "en", "config", {domain})
        assert "Fixture title" in texts.values()
        broken = components / "fixture_broken"
        fixture(broken, "fixture_broken")
        (broken / "__init__.py").write_text("import missing_fixture_dependency")
        assert not await discover("fixture_broken")
        assert not await discover("fixture_broken", verify=True)
    result = await hass.config_entries.flow.async_init(domain, context={"source": "user"})
    assert result["type"] == "form" and result["step_id"] == "user"
    if publish:
        assert "password" in {str(key) for key in result["data_schema"].schema}
    await hass.async_stop(force=True)
    print(f"PASS: {domain}, admin only, cold publication, config_flow import, user form")


def fixture(dest, domain="fixture_light"):
    (dest / "translations").mkdir(parents=True)
    (dest / "manifest.json").write_text(json.dumps({
        "domain": domain, "name": "Light", "version": "1.0.0", "config_flow": True,
    }))
    (dest / "__init__.py").touch()
    (dest / "translations/en.json").write_text(
        '{"config":{"step":{"user":{"title":"Fixture title"}}}}'
    )
    (dest / "config_flow.py").write_text(f"""
from homeassistant import config_entries

class Flow(config_entries.ConfigFlow, domain="{domain}"):
    async def async_step_user(self, user_input=None):
        return self.async_show_form(step_id="user")
""")


if __name__ == "__main__":
    if len(sys.argv) == 2:
        asyncio.run(check(Path(sys.argv[1]), restarted=True))
    else:
        with tempfile.TemporaryDirectory() as tmp:
            asyncio.run(check(Path(tmp)))
            # Supply the missing dependency only to a fresh interpreter,
            # keeping the published integration unchanged across the restart.
            (Path(tmp) / "missing_fixture_dependency.py").touch()
            subprocess.run([sys.executable, "-B", __file__, tmp], check=True,
                           env={**os.environ, "PYTHONPATH": tmp})
