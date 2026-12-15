"""A test-only progress.oauth flow ending in a real, local config entry."""
import asyncio
from html import escape
import json
from pathlib import Path
from urllib.parse import urlencode

from aiohttp import web
import probatio
from homeassistant import config_entries
from homeassistant.components import webhook
from homeassistant.helpers import config_validation as cv


class LocalCallbackFlow(config_entries.ConfigFlow, domain="xiaomi_home"):
    VERSION = 1

    async def async_step_user(self, user_input=None):
        # The verifier creates a fresh fixture and synthetic expected values per run.
        path = Path(self.hass.config.path(".seenzus-gateway-test-oauth.json"))
        expected = json.loads(await self.hass.async_add_executor_job(path.read_text, "utf-8"))
        self.next_step = expected.get("next_step", "confirm")
        self.expected = expected
        if expected.get("r2"):
            return await self.async_step_eula()
        return await self.start_provider()

    async def async_step_eula(self, user_input=None):
        if user_input is None or user_input.get("eula") is not True:
            return self.async_show_form(step_id="eula", data_schema=probatio.Schema({
                probatio.Required("eula", default=False): bool,
            }))
        return await self.async_step_auth_config()

    async def async_step_auth_config(self, user_input=None):
        expected = {
            "cloud_server": self.expected.get("region", "cn"),
            "integration_language": self.expected.get("language", "zh-Hans"),
            "oauth_redirect_url": "http://homeassistant.local:8123",
            "network_detect_config": False,
        }
        if user_input is None:
            return self.async_show_form(step_id="auth_config", data_schema=probatio.Schema({
                probatio.Required("cloud_server", default="cn"): probatio.In({"cn":"中国大陆","de":"Europe"}),
                probatio.Required("integration_language", default="en"): probatio.In(["en","zh-Hans"]),
                probatio.Required("oauth_redirect_url", default=expected["oauth_redirect_url"]): probatio.In([expected["oauth_redirect_url"]]),
                probatio.Optional("network_detect_config", default=False): bool,
            }))
        if user_input != expected:
            return self.async_abort(reason="wrong_fixture_defaults")
        return await self.start_provider()

    async def async_step_homes_select(self, user_input=None):
        if user_input is None:
            return self.async_show_form(step_id="homes_select", data_schema=probatio.Schema({
                probatio.Required("home_infos"): cv.multi_select({"fixture_home":"测试家庭（2 台设备）"}),
                probatio.Required("area_name_rule", default="room"): probatio.In(["room","home"]),
                probatio.Optional("advanced_options", default=False): bool,
            }))
        if user_input != {"home_infos":["fixture_home"],"area_name_rule":"room","advanced_options":False}:
            return self.async_abort(reason="wrong_fixture_selection")
        return self.async_create_entry(title="seenzus-gateway R2 fixture household", data={})

    async def start_provider(self):
        expected = self.expected
        received = asyncio.Event()
        self.task = self.hass.async_create_task(received.wait())
        hook = expected["webhook"]

        async def receive(hass, webhook_id, request):
            if (webhook_id != hook or request.method != "GET" or received.is_set()
                    or dict(request.query) != {"code": expected["code"], "state": expected["state"]}):
                return web.Response(status=400)
            webhook.async_unregister(hass, hook)
            received.set()
            return web.Response(status=200)

        webhook.async_register(self.hass, "xiaomi_home", "Synthetic seenzus-gateway callback", hook,
                               receive, allowed_methods=["GET"])
        # Only rendered as a link. The browser fixture forbids all off-origin traffic.
        self.link = "https://account.xiaomi.com/oauth2/authorize?" + urlencode({
            "response_type": "code", "state": expected["state"],
            "redirect_uri": "http://homeassistant.local:8123/api/webhook/" + hook,
        })
        return await self.async_step_oauth()

    async def async_step_oauth(self, user_input=None):
        if self.task.done():
            return self.async_show_progress_done(next_step_id=self.next_step)
        return self.async_show_progress(
            step_id="oauth", progress_action="local_callback", progress_task=self.task,
            description_placeholders={"link_left": '<a href="' + escape(self.link, quote=True) + '">'},
        )

    async def async_step_confirm(self, user_input=None):
        if user_input is None:
            return self.async_show_form(step_id="confirm")
        return self.async_create_entry(title="seenzus-gateway synthetic callback fixture", data={})

    async def async_step_finish(self, user_input=None):
        return self.async_create_entry(title="seenzus-gateway background callback fixture", data={})
