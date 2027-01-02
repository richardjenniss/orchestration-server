"""Talks with Home Assistant for the orchestration server. The input is JSON."""

import asyncio
import base64
import json
import os
from pathlib import Path
import sys
import time

import aiohttp

URL = "http://127.0.0.1:8123"
CLIENT = URL + "/"
MARK = Path("/config/.orchestration-mqtt")


class Failed(Exception):
    """Ends with a text for people."""


class Refused(Exception):
    """The local login has another password."""


class Home:
    """Home Assistant with the local login."""

    def __init__(self, web, data):
        self.web, self.data = web, data
        self.token = self.refresh = self.ws = None
        self.n = 0

    async def up(self, patience=420):
        """Wait until it answers."""
        end = time.monotonic() + patience
        while True:
            try:
                async with self.web.get(URL + "/auth/providers") as r:
                    if r.status < 500 and r.status != 404:
                        return
            except (aiohttp.ClientError, asyncio.TimeoutError, OSError):
                pass
            if time.monotonic() > end:
                raise Failed("Home Assistant does not answer")
            await asyncio.sleep(1)

    async def call(self, method, path, body=None, form=None, good=(200, 201)):
        head = {"Authorization": "Bearer " + self.token} if self.token else {}
        async with self.web.request(method, URL + path, json=body, data=form, headers=head) as r:
            text = await r.text()
            if r.status not in good:
                raise Failed(f"Home Assistant answers {path} with {r.status}: {text[:200]}")
            try:
                return json.loads(text) if text else None
            except ValueError:
                return text

    async def tokens(self, code):
        t = await self.call("POST", "/auth/token", form={"grant_type": "authorization_code", "code": code, "client_id": CLIENT})
        self.token, self.refresh = t["access_token"], t["refresh_token"]

    async def sign_in(self):
        """Use the local login, or make it in a new Home Assistant."""
        d = self.data
        steps = await self.call("GET", "/api/onboarding", good=(200, 404))
        todo = {s["step"] for s in steps if not s["done"]} if isinstance(steps, list) else set()
        if "user" in todo:
            r = await self.call("POST", "/api/onboarding/users", {"name": d["user"], "username": d["user"], "password": d["password"], "client_id": CLIENT, "language": "en"})
            await self.tokens(r["auth_code"])
        else:
            f = await self.call("POST", "/auth/login_flow", {"client_id": CLIENT, "handler": ["homeassistant", None], "redirect_uri": CLIENT})
            f = await self.call("POST", "/auth/login_flow/" + f["flow_id"], {"client_id": CLIENT, "username": d["user"], "password": d["password"]}, good=(200, 400, 401))
            if f.get("type") == "form" and f.get("step_id") == "mfa":
                raise Failed("the local login asks for a second factor. Turn that off for it in Home Assistant")
            if f.get("type") != "create_entry":
                raise Refused
            await self.tokens(f["result"])
        for s in ("core_config", "analytics"):
            if s in todo:
                await self.call("POST", "/api/onboarding/" + s, {})
        if "integration" in todo:
            await self.call("POST", "/api/onboarding/integration", {"client_id": CLIENT, "redirect_uri": CLIENT})

    async def connect(self):
        self.ws = await self.web.ws_connect(URL + "/api/websocket", max_msg_size=0)
        await self.ws.receive_json()
        await self.ws.send_json({"type": "auth", "access_token": self.token})
        if (await self.ws.receive_json())["type"] != "auth_ok":
            raise Failed("Home Assistant refuses the connection")

    async def ask(self, kind, **more):
        self.n += 1
        await self.ws.send_json({"id": self.n, "type": kind, **more})
        while True:
            m = await self.ws.receive_json(timeout=60)
            if m.get("id") == self.n and m["type"] == "result":
                if not m["success"]:
                    raise Failed(f"Home Assistant refuses {kind}: {m['error'].get('message')}")
                return m["result"]

    async def running(self, patience=420):
        """Connect, and wait until it has loaded everything."""
        end = time.monotonic() + patience
        while True:
            try:
                if self.ws is None or self.ws.closed:
                    await self.connect()
                c = await self.ask("get_config")
                if c["recovery_mode"]:
                    raise Failed("Home Assistant runs in its recovery mode, because something in its configuration is wrong")
                if c["state"] == "RUNNING":
                    return c
            except (aiohttp.ClientError, asyncio.TimeoutError, OSError, TypeError):
                self.ws = None
            if time.monotonic() > end:
                raise Failed("Home Assistant does not finish its start")
            await asyncio.sleep(1)

    async def proxy(self):
        """Listen only for the web server in front, and believe what it says about visitors."""
        want = {"server_host": ["127.0.0.1"], "server_port": 8123, "use_x_forwarded_for": True, "trusted_proxies": ["127.0.0.1/32"]}
        h = await self.ask("http/config")
        meta = ("created_at", "error", "error_message")
        now = {k: v for k, v in h["stable"].items() if k not in meta}
        if all(now.get(k) == v for k, v in want.items()):
            return
        await self.ask("http/config/configure", config={**now, **want})
        await asyncio.sleep(3)
        self.ws = None
        await self.up()
        await self.running()
        h = await self.ask("http/config")
        if h["pending"]:
            await self.ask("http/config/promote")

    async def setup(self):
        d = self.data
        await self.up()
        await self.sign_in()
        c = await self.running()
        want = {"time_zone": d["zone"], "internal_url": d["url"]}
        if c.get("time_zone") != want["time_zone"] or c.get("internal_url") != want["internal_url"]:
            await self.ask("config/core/update", **want)
        await self.proxy()
        await self.check()

    async def check(self):
        c = await self.running()
        if "orchestration_server" not in c["components"]:
            raise Failed("Home Assistant did not load the part of this server. See whether configuration.yaml still has the line orchestration_server:")

    async def mqtt(self):
        """Fill in the broker, unless somebody set up another one."""
        d = self.data
        fill = {"broker": d["mqttHost"], "port": d["mqttPort"], "username": d["mqttUser"], "password": d["mqttPassword"], "set_ca_cert": "auto", "set_client_cert": False}
        ours = MARK.read_text().strip() if MARK.exists() else ""
        entries = [e["entry_id"] for e in await self.call("GET", "/api/config/config_entries/entry?domain=mqtt")]
        if ours in entries:
            start = {"handler": "mqtt", "entry_id": ours}
        elif entries:
            print("NOTE Home Assistant has another MQTT broker already, so it was left alone")
            return
        elif ours:
            print("NOTE MQTT was removed from Home Assistant, so it was left alone")
            return
        else:
            start = {"handler": "mqtt"}
        f = await self.call("POST", "/api/config/config_entries/flow", start)
        for _ in range(4):
            if f["type"] != "form":
                break
            f = await self.call("POST", "/api/config/config_entries/flow/" + f["flow_id"], answers(f.get("data_schema") or [], fill))
            if f.get("errors"):
                await self.call("DELETE", "/api/config/config_entries/flow/" + f["flow_id"])
                raise Failed("Home Assistant can't connect with the MQTT broker: " + ", ".join(map(str, f["errors"].values())))
        if f["type"] == "create_entry":
            MARK.write_text(f["result"]["entry_id"] + "\n")
        elif f.get("reason") not in ("reconfigure_successful", "reauth_successful"):
            raise Failed(f"Home Assistant does not take the MQTT broker: {f.get('reason') or f['type']}")

    async def close(self):
        if self.ws is not None:
            await self.ws.close()
        if self.refresh:
            await self.call("POST", "/auth/revoke", form={"token": self.refresh})


def answers(schema, fill):
    """Answer a form: what we know by its name, else what the form suggests."""
    out = {}
    for f in schema:
        if f.get("type") == "expandable":
            out[f["name"]] = answers(f["schema"], fill)
        elif f["name"] in fill:
            out[f["name"]] = fill[f["name"]]
        elif "default" in f:
            out[f["name"]] = f["default"]
        elif f.get("required") and "suggested_value" in (f.get("description") or {}):
            out[f["name"]] = f["description"]["suggested_value"]
        elif f.get("required") and (f.get("type") == "boolean" or "boolean" in (f.get("selector") or {})):
            out[f["name"]] = False
    return out


def reset(data):
    """Give the local login the password that the server knows. Home Assistant must not run."""
    import bcrypt

    at = Path("/config/.storage/auth_provider.homeassistant")
    d = json.loads(at.read_text())
    hashed = base64.b64encode(bcrypt.hashpw(data["password"].encode()[:72], bcrypt.gensalt(rounds=12))).decode()
    found = [u for u in d["data"]["users"] if u["username"] == data["user"]]
    if not found:
        raise Failed(f"Home Assistant has no local user {data['user']} any more")
    found[0]["password"] = hashed
    new = at.with_suffix(".new")
    new.touch(0o600)
    new.write_text(json.dumps(d, indent=2))
    os.replace(new, at)


async def main(action, data):
    async with aiohttp.ClientSession(timeout=aiohttp.ClientTimeout(total=90)) as web:
        h = Home(web, data)
        try:
            if action == "setup":
                await h.setup()
            else:
                await h.up(120)
                await h.sign_in()
                await h.check()
                if action == "mqtt":
                    await h.mqtt()
        finally:
            try:
                await h.close()
            except (Failed, aiohttp.ClientError, asyncio.TimeoutError, OSError):
                pass


try:
    given = json.load(sys.stdin)
    if sys.argv[1] == "reset":
        reset(given)
    else:
        asyncio.run(main(sys.argv[1], given))
except Refused:
    if sys.argv[1] != "setup":
        print("FAILED Home Assistant refuses the local login")
    sys.exit(3)
except Failed as e:
    print("FAILED", e)
    sys.exit(1)
except (aiohttp.ClientError, asyncio.TimeoutError, OSError, KeyError) as e:
    print("FAILED the talk with Home Assistant broke off:", repr(e)[:300])
    sys.exit(1)
