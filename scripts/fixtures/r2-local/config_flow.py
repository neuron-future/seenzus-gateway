"""Exercise a public selection followed by a private form, without an upstream service."""
import probatio
from homeassistant import config_entries
from homeassistant.helpers import selector


class FixtureFlow(config_entries.ConfigFlow, domain="seenzus_gateway_fixture"):
    VERSION = 1

    async def async_step_user(self, user_input=None):
        if user_input is None:
            return self.async_show_form(step_id="user", data_schema=probatio.Schema({
                probatio.Required("port", default=12345): int,
            }))
        return await self.async_step_login()

    async def async_step_login(self, user_input=None):
        if user_input is None:
            return self.async_show_form(step_id="login", data_schema=probatio.Schema({
                probatio.Required("password"): selector.TextSelector(
                    selector.TextSelectorConfig(type=selector.TextSelectorType.PASSWORD)
                )
            }))
        return self.async_create_entry(title="seenzus-gateway local fixture", data={})
