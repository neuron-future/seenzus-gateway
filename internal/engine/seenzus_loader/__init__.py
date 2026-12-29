"""Admin-only discovery of newly published gateway integrations."""

import importlib.util
from pathlib import Path
import re
import sys

import probatio

from homeassistant import loader, config_entries, setup
from homeassistant.components import websocket_api
from homeassistant.helpers import config_validation as cv, translation

DOMAIN = "seenzus_loader"
CONFIG_SCHEMA = cv.empty_config_schema(DOMAIN)


async def async_setup(hass, config):
    websocket_api.async_register_command(hass, discover)
    websocket_api.async_register_command(hass, verify_flow)
    return True


def _known(hass, domain):
    if f"custom_components.{domain}" in sys.modules:
        return True
    try:
        loader.async_get_loaded_integration(hass, domain)
    except loader.IntegrationNotLoaded:
        return False
    return True


def _published_package(directory, package):
    spec = importlib.util.find_spec(package)
    return spec is not None and list(spec.submodule_search_locations or ()) == [str(directory)]


async def _discover(hass, domain, *, after_restart=False):
    if not re.fullmatch("[a-z][a-z0-9_]{0,63}", domain):
        return False
    if not after_restart and (_known(hass, domain) or hass.config_entries.async_entries(domain)):
        return False
    # The manifest scan uses iterdir, but the import finder may still have a
    # negative directory cache after atomic publication on a bind mount.
    importlib.invalidate_caches()
    if loader.PACKAGE_CUSTOM_COMPONENTS not in sys.modules:
        loader.async_mount_config_dir(hass)
    directory = Path(hass.config.config_dir) / loader.PACKAGE_CUSTOM_COMPONENTS / domain
    package = f"{loader.PACKAGE_CUSTOM_COMPONENTS}.{domain}"
    if not await hass.async_add_executor_job(_published_package, directory, package):
        return False
    loader.async_clear_custom_components_cache(hass)
    try:
        translation.async_invalidate_translations(hass, {domain})
        found = await loader.async_get_custom_components(hass)
    finally:
        translation.async_invalidate_translations(hass, {domain})
    item = found.get(domain)
    if not item or not item.config_flow or item.file_path != directory or item.pkg_path != package:
        return False
    if not after_restart and _known(hass, domain):
        return False
    # Follow the same dependency and import path as a real user flow, without
    # starting a session, reloading a module or submitting a form.
    integration = await loader.async_get_integration(hass, domain)
    if integration.file_path != directory or integration.pkg_path != package:
        return False
    await setup.async_process_deps_reqs(hass, {}, integration)
    flow = await integration.async_get_platform("config_flow")
    return (
        flow.__name__ == f"{package}.config_flow"
        and flow.__file__ in (str(directory / "config_flow.py"), str(directory / "config_flow/__init__.py"))
        and config_entries.HANDLERS.get(domain) is not None
    )


async def _respond(hass, connection, msg, *, after_restart):
    domain = msg["domain"]
    try:
        ready = await _discover(hass, domain, after_restart=after_restart)
    except Exception:
        # Import and dependency failures can include private third-party data.
        ready = False
    connection.send_result(msg["id"], {"domain": domain, "ready": ready, "flow_imported": ready})


@websocket_api.websocket_command(
    {
        probatio.Required("type"): "seenzus_loader/discover",
        probatio.Required("domain"): str,
    }
)
@websocket_api.require_admin
@websocket_api.async_response
async def discover(hass, connection, msg):
    await _respond(hass, connection, msg, after_restart=False)


@websocket_api.websocket_command(
    {
        probatio.Required("type"): "seenzus_loader/verify_flow",
        probatio.Required("domain"): str,
    }
)
@websocket_api.require_admin
@websocket_api.async_response
async def verify_flow(hass, connection, msg):
    await _respond(hass, connection, msg, after_restart=True)
