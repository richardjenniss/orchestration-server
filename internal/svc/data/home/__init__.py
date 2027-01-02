"""Keeps people of the LDAP server and their rights in Home Assistant up to date.

Home Assistant asks the LDAP server only when somebody signs in, and gives the
rights only the first time. The orchestration server wrote this file and replaces it.
"""

import asyncio
from datetime import timedelta
import json
import logging
import os
import time

from homeassistant.helpers import config_validation as cv
from homeassistant.helpers.event import async_track_time_interval

DOMAIN = "orchestration_server"
CONFIG_SCHEMA = cv.empty_config_schema(DOMAIN)
FILE = "/etc/home-assistant/people.json"
GROUPS = {"Read only": "system-read-only", "User": "system-users", "Administrator": "system-admin"}

_LOGGER = logging.getLogger(__name__)


async def async_setup(hass, config):
    """Look right away, after each change of the rights, and every five minutes."""
    last = {"at": 0.0, "file": None}

    async def look(_now=None):
        file = await hass.async_add_executor_job(os.stat, FILE)
        if file.st_mtime_ns == last["file"] and time.monotonic() - last["at"] < 290:
            return
        process = await asyncio.create_subprocess_exec(
            "/usr/local/bin/orch-signin", FILE, "list", stdout=asyncio.subprocess.PIPE, stderr=asyncio.subprocess.PIPE
        )
        out, err = await process.communicate()
        if process.returncode != 0:
            _LOGGER.warning("The people of the LDAP server can't be read: %s", err.decode(errors="replace").strip())
            return
        last["at"], last["file"] = time.monotonic(), file.st_mtime_ns
        people = {p["user"]: p for p in json.loads(out)}
        for user in await hass.auth.async_get_users():
            names = [c.data.get("username") for c in user.credentials if c.auth_provider_type == "command_line"]
            if not names or user.is_owner or len(names) != len(user.credentials):
                continue
            person = people.get(names[0])
            change = {}
            if user.is_active != (person is not None):
                change["is_active"] = person is not None
            if person:
                group = GROUPS[person["profile"]]
                if [g.id for g in user.groups] != [group]:
                    change["group_ids"] = [group]
                if user.name != person["name"]:
                    change["name"] = person["name"]
            if change:
                _LOGGER.info("%s changes: %s", names[0], change)
                await hass.auth.async_update_user(user, **change)

    await look()
    async_track_time_interval(hass, look, timedelta(seconds=30))
    return True
