"""Local-only authorization boundary fixture for the real container verifier."""

async def async_setup_entry(hass, entry):
    return True

async def async_unload_entry(hass, entry):
    return True
