"""Independently written local fixture used only by verify_m2.py."""


async def async_setup_entry(hass, entry):
    return True


async def async_unload_entry(hass, entry):
    return True
