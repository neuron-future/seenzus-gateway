"""Run with local Core, no network or operator data. See docs/COMMUNITY.md."""

import asyncio
import json
from pathlib import Path
import shutil
import tempfile
from types import SimpleNamespace

from homeassistant import config_entries, core, loader
from homeassistant.exceptions import Unauthorized
from homeassistant.helpers.translation import async_get_translations


async def check(root):
    components = root / "custom_components"
    shutil.copytree("/loader", components / "seenzus_loader")
    hass = core.HomeAssistant(str(root))
    loader.async_setup(hass)
    hass.config.skip_pip = True
    hass.config_entries = config_entries.ConfigEntries(hass, {})
    domain = "fixture_light"
    assert domain not in await loader.async_get_config_flows(hass)
    integration = await loader.async_get_integration(hass, "seenzus_loader")
    component = await integration.async_get_component()
    assert await component.async_setup(hass, {})
    command = "seenzus_loader/discover"
    handler, schema = hass.data["websocket_api"][command]

    async def discover(name, admin=True):
        response = asyncio.get_running_loop().create_future()
        conn = SimpleNamespace(
            user=SimpleNamespace(is_admin=admin),
            send_result=lambda _, result: response.set_result(result),
            async_handle_exception=lambda _, error: response.set_exception(error),
        )
        handler(hass, conn, schema({"id": 1, "type": command, "domain": name}))
        result = await asyncio.wait_for(response, 10)
        assert result["domain"] == name
        return result["ready"]

    try:
        await discover(domain, False)
    except Unauthorized:
        pass
    else:
        raise AssertionError("non-admin access")
    assert not await discover(domain)
    dest = components / domain
    (dest / "translations").mkdir(parents=True)
    (dest / "manifest.json").write_text(json.dumps({
        "domain": domain, "name": "Light", "version": "1.0.0", "config_flow": True,
    }))
    (dest / "__init__.py").touch()
    (dest / "translations/en.json").write_text(
        '{"config":{"step":{"user":{"title":"Fixture title"}}}}'
    )
    (dest / "config_flow.py").write_text("""
from homeassistant import config_entries

class Flow(config_entries.ConfigFlow, domain="fixture_light"):
    async def async_step_user(self, user_input=None):
        return self.async_show_form(step_id="user")
""")
    assert domain not in await loader.async_get_config_flows(hass)
    assert await discover(domain)
    assert domain in await loader.async_get_config_flows(hass)
    texts = await async_get_translations(hass, "en", "config", {domain})
    assert "Fixture title" in texts.values()
    result = await hass.config_entries.flow.async_init(domain, context={"source": "user"})
    assert result["type"] == "form" and result["step_id"] == "user"
    assert not await discover(domain)
    print("PASS: admin only, absent -> discovered, translations, user form, known domain rejected")


with tempfile.TemporaryDirectory() as tmp:
    asyncio.run(check(Path(tmp)))
