"""Admin-only discovery of newly published gateway integrations."""

import re
import sys

import probatio

from homeassistant import loader
from homeassistant.components import websocket_api
from homeassistant.helpers import config_validation as cv, translation

DOMAIN = "seenzus_loader"
CONFIG_SCHEMA = cv.empty_config_schema(DOMAIN)


async def async_setup(hass, config):
    websocket_api.async_register_command(hass, discover)
    return True


def _known(hass, domain):
    if f"custom_components.{domain}" in sys.modules:
        return True
    try:
        loader.async_get_loaded_integration(hass, domain)
    except loader.IntegrationNotLoaded:
        return False
    return True


async def _discover(hass, domain):
    if not re.fullmatch("[a-z][a-z0-9_]{0,63}", domain) or _known(hass, domain):
        return False
    if hass.config_entries.async_entries(domain):
        return False
    # Same cache boundaries as Core 2026.12 Marketplace. No module reload,
    # arbitrary service dispatch, filesystem path or URL supplied by clients.
    if loader.PACKAGE_CUSTOM_COMPONENTS not in sys.modules:
        loader.async_mount_config_dir(hass)
    loader.async_clear_custom_components_cache(hass)
    try:
        translation.async_invalidate_translations(hass, {domain})
        found = await loader.async_get_custom_components(hass)
    finally:
        translation.async_invalidate_translations(hass, {domain})
    item = found.get(domain)
    return bool(item and item.config_flow and not _known(hass, domain))


@websocket_api.websocket_command(
    {
        probatio.Required("type"): "seenzus_loader/discover",
        probatio.Required("domain"): str,
    }
)
@websocket_api.require_admin
@websocket_api.async_response
async def discover(hass, connection, msg):
    domain = msg["domain"]
    ready = await _discover(hass, domain)
    connection.send_result(msg["id"], {"domain": domain, "ready": ready})
