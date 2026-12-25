#!/usr/bin/env python3
"""Tests of the door (door.py), over HTTP on loopback, against a fake hub.

Every case talks to the door under test only through HTTP, so the same cases
run against a door that forwards blindly (testtools/blind_door.py): with
DOOR_UNDER_TEST=blind they must fail, and with the door (the default) pass.
No network beyond loopback, no real key, no real endpoint.

    python3 -I testtools/test_door.py                       # the door: green
    DOOR_UNDER_TEST=blind python3 -I testtools/test_door.py # blind: red

The cases of the earlier router's own edge tests are ported here (the access
line, event names, the end-of-stream check, refusals, the log), with the
cases this folder adds: the management paths and sign-in callbacks, model
"auto", the Messages route's off-spec error event (cp-tbnf F2(a)), a key
without a cap, a revoked key, and the one-time enrollment.
"""

import asyncio
import base64
import contextlib
import fcntl
import io
import json
import os
import re
import shutil
import socket
import stat
import sys
import tempfile
import threading
import unittest

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
from yarl import URL
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

HERE = os.path.dirname(os.path.abspath(__file__))
FOLDER = os.path.dirname(HERE)
sys.path.insert(0, FOLDER)
sys.path.insert(0, HERE)
import blind_door  # noqa: E402
import door  # noqa: E402
import hubadmin  # noqa: E402

UNDER_TEST = os.environ.get("DOOR_UNDER_TEST", "door")
SECRET_BASE = "https://Outside.Example.Invalid/v1"
SECRET_HOST = "outside.example.invalid"
SECRET_KEY = "sk-outside-" + "Q" * 40
BOX_KEY = "box-key-" + "Z" * 40
OTHER_KEY = "box-two-" + "Y" * 40
NOCAP_KEY = "box-nocap-" + "X" * 40
GUARD_KEY = "g" * 64
# The management secret as the hub stores it (a bcrypt hash; a dummy of that shape).
MANAGEMENT_HASH = "$2a$10$" + "h" * 53
PUBLIC = "https://door.example.invalid"
ROUTES = {
    "/v1/responses": {"models": {"test-model": "outside/test-model"}},
    "/v1/chat/completions": {"models": {"test-model": "seat-model", "outside-via-chat": "outside/test-model"}},
    "/v1/messages": {"models": {"claude-test": "claude-test", "outside-via-messages": "outside/test-model"},
                     "headers": ["anthropic-version"]},
}
CONFIG = {
    "config-version": 8,
    "server": {"host": "127.0.0.1", "port": 8317},
    "access": {
        "api-keys": [GUARD_KEY, BOX_KEY, OTHER_KEY, NOCAP_KEY],
        "api-key-policies": {
            BOX_KEY: {"label": "box-one", "allowed-groups": ["codex-api-key"],
                      "monthly-caps": {"codex-api-key": {"tokens": 1000}}},
            OTHER_KEY: {"label": "box-two", "allowed-groups": ["codex-api-key", "claude-oauth"],
                        "monthly-caps": {"codex-api-key": {"tokens": 5}, "claude-oauth": {"usd": 1}}},
            NOCAP_KEY: {"label": "box-nocap", "allowed-groups": ["codex-api-key", "claude-oauth"],
                        "monthly-caps": {"codex-api-key": {"tokens": 5}}},
        },
    },
    "api-keys": {"codex": [{"name": "outside", "base-url": SECRET_BASE, "prefix": "outside",
                            "models": [{"name": "test-model", "alias": "test-model"}],
                            "keys": [{"api-key": SECRET_KEY}]}]},
    # As the template writes them: unprefixed names never reach the outside group, and no log keeps a prompt.
    "routing": {"force-model-prefix": True},
    "observability": {"logs": {"disable-error-logs": True, "request-log": False}},
}
# The same hub before any key was allowed an outside group: an enrollment may be saved on it (C7).
NO_GRANTS = json.loads(json.dumps(CONFIG))
NO_GRANTS["access"]["api-key-policies"] = {
    BOX_KEY: {"label": "box-one", "allowed-groups": ["claude-oauth"], "monthly-caps": {"claude-oauth": {"tokens": 1000}}}}
NO_GRANTS["access"]["api-keys"] = [GUARD_KEY, BOX_KEY]
# The door's own server settings, once it has them (a door without them runs as before).
SERVER_OPTIONS = getattr(door, "SERVER_OPTIONS", {})
# One RSA key for every door in this run: a 3072-bit key per case is slow.
RSA_KEY = rsa.generate_private_key(public_exponent=65537, key_size=3072)
rsa.generate_private_key = lambda **_: RSA_KEY
# The enrollment's host check resolves names; these tests use names that never resolve.
REAL_PUBLIC_ONLY = door.public_only
door.public_only = lambda host: host.endswith(".invalid") and not host.startswith("private.")
# C12 and F1: answers the egress guard and the enrollment refuse. Each holds an address that is not a global unicast
# one, or embeds an IPv4 address that is not, alone or beside a public one.
NOT_PUBLIC_ANSWERS = {
    "loopback": ["127.0.0.1"], "loopback v6": ["::1"], "unspecified": ["0.0.0.0"], "unspecified v6": ["::"],
    "this network": ["0.1.2.3"], "private 10": ["10.0.0.1"], "private 172": ["172.16.0.1"],
    "private 192": ["192.168.1.1"], "shared": ["100.64.0.1"], "link-local": ["169.254.169.254"],
    "link-local v6": ["fe80::1"], "unique local": ["fd00::1"], "multicast": ["224.0.0.1"],
    "multicast site": ["239.255.255.250"], "multicast v6 link": ["ff02::1"], "multicast v6 site": ["ff05::1"],
    "multicast v6 global": ["ff0e::1"], "reserved": ["240.0.0.1"], "broadcast": ["255.255.255.255"],
    "benchmarking": ["198.18.0.1"], "documentation": ["192.0.2.1"], "documentation v6": ["2001:db8::1"],
    "nat64 of loopback": ["64:ff9b::7f00:1"], "nat64 of link-local": ["64:ff9b::a9fe:a9fe"],
    "nat64 of a public address": ["64:ff9b::808:808"], "local-use nat64": ["64:ff9b:1::808:808"],
    "translated loopback": ["::ffff:0:7f00:1"], "translated public": ["::ffff:0:808:808"],
    "mapped loopback": ["::ffff:127.0.0.1"], "mapped private": ["::ffff:10.0.0.1"],
    "mapped link-local": ["::ffff:169.254.169.254"], "mapped multicast": ["::ffff:224.0.0.1"],
    "ipv4-compatible": ["::8.8.8.8"], "6to4 of loopback": ["2002:7f00:1::1"],
    "teredo of loopback": ["2001:0:4136:e378:8000:63bf:80ff:fffe"],
    "public beside loopback": ["8.8.8.8", "127.0.0.1"], "public beside multicast v6": ["2606:4700:4700::1111", "ff02::1"],
}
PUBLIC_ANSWERS = {"public": ["8.8.8.8"], "public v6": ["2606:4700:4700::1111"], "mapped public": ["::ffff:8.8.8.8"]}


@contextlib.contextmanager
def answers(table):
    """Names <case>.answer.invalid resolve as the table says (no other name changes)."""
    real = socket.getaddrinfo
    names = {re.sub(r"[^a-z0-9]+", "-", case) + ".answer.invalid": addresses for case, addresses in table.items()}

    def getaddrinfo(host, port, *args, **kwargs):
        if host not in names:
            return real(host, port, *args, **kwargs)
        return [(socket.AF_INET6 if ":" in a else socket.AF_INET, socket.SOCK_STREAM, 6, "",
                 (a, port, 0, 0) if ":" in a else (a, port)) for a in names[host]]

    socket.getaddrinfo = getaddrinfo
    try:
        yield {case: re.sub(r"[^a-z0-9]+", "-", case) + ".answer.invalid" for case in table}
    finally:
        socket.getaddrinfo = real


def ev(kind, **extra):
    return ("event: %s\ndata: %s\n\n" % (kind, json.dumps(dict(type=kind, **extra)))).encode()


def done_stream():
    return [ev("response.created", response={"id": "r1"}), b": keep-alive\n\n",
            ev("response.output_text.delta", delta="ready"), ev("response.completed", response={"status": "completed"})]


class FakeHub:
    """The hub behind the door: answers a model route as scripted, and management as a small fake."""

    def __init__(self):
        self.answer = None
        self.calls = []        # model routes, (method, path, headers, body)
        self.management = []   # management and model-list calls, (method, path)
        self.owned = {}
        self.put_status = 200
        self.left = asyncio.Event()  # set when the door leaves a call the hub holds ("HANG")
        self.gate = asyncio.Event()  # a scripted answer waits here ("GATE") until the test sets it

    async def hang(self):
        """Hold the call until the caller (the door) goes away."""
        try:
            await asyncio.Event().wait()
        except asyncio.CancelledError:
            self.left.set()
            raise

    async def handle(self, r):
        body = await r.read()
        path = r.rel_url.path
        if path.startswith("/v8/management") or path.startswith("/v0/management") or path == "/v1/models":
            self.management.append((r.method, r.path_qs))
            return await self.manage(r, path, body)
        if path == "/healthz":
            return web.json_response({"status": "ok"})
        self.calls.append((r.method, r.path_qs, dict(r.headers), body))
        if self.answer is None:
            return web.json_response({"error": {"message": "no answer at " + SECRET_BASE}}, status=500)
        if self.answer == "HANG":
            await self.hang()
        status, ctype, chunks, headers = self.answer
        if status != 200 or ctype != "text/event-stream":
            return web.Response(status=status, body=b"".join(c for c in chunks if isinstance(c, bytes)),
                                headers=dict(headers or {}, **{"Content-Type": ctype}))
        out = web.StreamResponse(status=200, headers={"Content-Type": ctype})
        await out.prepare(r)
        for chunk in chunks:
            if chunk == "RESET":
                r.transport.abort()
                return out
            if chunk == "HANG":
                await self.hang()
            if chunk == "GATE":
                await self.gate.wait()
                continue
            if isinstance(chunk, float):
                await asyncio.sleep(chunk)
                continue
            try:
                await out.write(chunk)
            except Exception:
                return out
        await out.write_eof()
        return out

    async def manage(self, r, path, body):
        etag = '"%064d"' % len(self.owned)
        if path == "/v1/models":
            ids = ["outside/test-model"] if self.owned else []
            return web.json_response({"object": "list", "data": [{"id": i} for i in ids]})
        if path == "/v8/management/config" and r.method == "GET":
            return web.json_response(dict(CONFIG, **{"api-keys": self.owned}), headers={"ETag": etag})
        if path == "/v8/management/config/access" and r.method == "GET":
            return web.json_response(CONFIG["access"], headers={"ETag": etag})
        if path == "/v8/management/config/api-keys" and r.method == "PUT":
            if self.put_status == 200:
                self.owned = json.loads(body)
            return web.json_response({"status": "ok"}, status=self.put_status)
        return web.json_response({"status": "ok", "config": "fake management " + SECRET_BASE})


class DoorServer:
    """The door on loopback with the server settings its main uses."""

    def __init__(self, app):
        # A short shutdown: a handler still held by a hung hub must not hold up the next test.
        self.runner = web.AppRunner(app, access_log=None, shutdown_timeout=2, **SERVER_OPTIONS)
        self.port = None

    async def start(self):
        await self.runner.setup()
        site = web.TCPSite(self.runner, "127.0.0.1", 0)
        await site.start()
        self.port = site._server.sockets[0].getsockname()[1]

    async def close(self):
        await self.runner.cleanup()


class DoorCase(unittest.IsolatedAsyncioTestCase):
    record = True
    config = CONFIG

    async def asyncSetUp(self):
        self.data = tempfile.mkdtemp(prefix="door-test-")
        os.chmod(self.data, 0o700)
        self.write_config(self.config)
        if self.record:
            path = os.path.join(self.data, "outside.json")
            with open(path, "w") as handle:
                json.dump({"shape": "responses", "base-url": SECRET_BASE, "api-key": SECRET_KEY}, handle)
            os.chmod(path, 0o600)
        self.hub = FakeHub()
        hub_app = web.Application()
        hub_app.router.add_route("*", "/{path:.*}", self.hub.handle)
        # The fake hub sees its caller (the door) leave, as the real hub's server does.
        self.hub_server = TestServer(hub_app, host="127.0.0.1", handler_cancellation=True)
        await self.hub_server.start_server()
        self.env = {
            "CENTRAL_HUB_DATA_DIR": self.data, "CENTRAL_HUB_TEMPLATE_DIR": FOLDER,
            "CENTRAL_HUB_HUB_URL": "http://127.0.0.1:%d" % self.hub_server.port,
            "CENTRAL_HUB_DOOR_ROUTES": json.dumps(ROUTES), "CENTRAL_HUB_PUBLIC_URL": PUBLIC,
            "CENTRAL_HUB_MANAGEMENT_SECRET": "test-management-secret",
            "CENTRAL_HUB_OUTSIDE_MODELS": "test-model", "CENTRAL_HUB_ENROLL_REFUSED_DOMAINS": "refused.invalid",
        }
        await self.start_door()
        self.session = ClientSession(auto_decompress=True)

    async def start_door(self):
        settings = door.Settings(self.env)
        app = blind_door.make_app(settings) if UNDER_TEST == "blind" else door.make_app(settings)
        # The door's own server settings, as main runs it (aiohttp's TestServer would turn cancellation on itself).
        self.door_server = DoorServer(app)
        await self.door_server.start()
        self.base = "http://127.0.0.1:%d" % self.door_server.port

    def write_config(self, doc):
        """Save the hub's config as the hub does: a whole new file."""
        path = os.path.join(self.data, "config.yaml")
        with open(path + ".new", "w") as handle:
            json.dump(doc, handle)
        os.replace(path + ".new", path)

    async def restart_door(self, **env):
        """Start the door again with these settings changed, as a redeploy would."""
        await self.door_server.close()
        self.env.update(env)
        await self.start_door()

    async def asyncTearDown(self):
        await self.session.close()
        await self.door_server.close()
        await self.hub_server.close()
        shutil.rmtree(self.data, ignore_errors=True)

    # ---- helpers ----------------------------------------------------------------

    async def post(self, path="/v1/responses", key=BOX_KEY, body=None, headers=None, model="test-model"):
        headers = dict(headers or {})
        if key:
            headers["Authorization"] = "Bearer " + key
        if body is None:
            body = {"model": model, "stream": True, "input": "hi"}
        async with self.session.post(self.base + path, data=json.dumps(body).encode(),
                                     headers=dict(headers, **{"Content-Type": "application/json"})) as resp:
            return resp.status, await resp.read(), dict(resp.headers)

    async def run_stream(self, chunks, path="/v1/responses", key=BOX_KEY, model="test-model", status=200,
                         ctype="text/event-stream", headers=None):
        self.hub.answer = (status, ctype, chunks, headers)
        return await self.post(path, key=key, model=model)

    def rows(self):
        with open(os.path.join(self.data, "door-access.log")) as handle:
            return [json.loads(line) for line in handle]

    def last(self):
        return self.rows()[-1]

    def assertClean(self, data):
        data = data if isinstance(data, bytes) else data.encode()
        for s in (SECRET_BASE, SECRET_HOST, SECRET_KEY, BOX_KEY, "boom", "hidden text"):
            self.assertNotIn(s.lower().encode(), data.lower())

    def assertFixedEnd(self, text, messages=False):
        fixed = door.FIXED_ERROR_MESSAGES if messages else door.FIXED_ERROR
        self.assertTrue(text.endswith(fixed), text[-200:])


class StreamTests(DoorCase):
    async def test_completed_stream_and_its_access_line(self):
        status, text, _ = await self.run_stream(done_stream())
        self.assertEqual(status, 200)
        self.assertIn(b"event: response.completed\ndata: ", text)
        self.assertNotIn(door.FIXED_ERROR, text)
        self.assertNotIn(b"keep-alive", text)
        row = self.last()
        self.assertEqual(sorted(row), ["bytes", "end", "hub", "label", "ms", "route", "status", "t", "why"])
        self.assertEqual((row["route"], row["label"], row["status"], row["hub"], row["end"], row["why"]),
                         ("/v1/responses", "box-one", 200, 200, "completed", None))
        self.assertEqual(row["bytes"], len(text))
        with open(os.path.join(self.data, "door-access.log"), "rb") as handle:
            self.assertClean(handle.read())

    async def test_chunks_split_inside_lines(self):
        whole = b"".join(done_stream())
        status, text, _ = await self.run_stream([whole[i:i + 7] for i in range(0, len(whole), 7)])
        self.assertIn(b"response.completed", text)
        self.assertNotIn(b"keep-alive", text)
        self.assertEqual(self.last()["end"], "completed")

    async def test_named_error_event_without_type_is_the_fixed_error(self):
        bad = b'event: error\ndata: {"message":"hidden text"}\n\n'
        _, text, _ = await self.run_stream([ev("response.created"), bad, ev("response.completed")])
        self.assertNotIn(b"response.completed", text)
        self.assertFixedEnd(text)
        self.assertClean(text)
        self.assertEqual(self.last()["end"], "error-event")

    async def test_named_failed_event_and_failed_type(self):
        for chunk in (b'event: response.failed\ndata: {"type":"response.created"}\n\n',
                      ev("response.failed", response={"status": "failed", "error": {"code": "server_error",
                                                                                    "message": "boom"}})):
            _, text, _ = await self.run_stream([ev("response.created"), chunk])
            self.assertFixedEnd(text)
            self.assertClean(text)
            self.assertIn(self.last()["end"], ("error-event", "server_error"))

    async def test_stream_cut_short_is_the_fixed_error(self):
        _, text, _ = await self.run_stream([ev("response.created"), ev("response.output_text.delta", delta="x")])
        self.assertFixedEnd(text)
        self.assertEqual(self.last()["end"], "cut")

    async def test_stream_broken_by_the_hub_is_the_fixed_error(self):
        _, text, _ = await self.run_stream([ev("response.created"), 0.05, "RESET"])
        self.assertFixedEnd(text)
        self.assertEqual(self.last()["end"], "cut")

    async def test_empty_stream_is_502(self):
        status, _, _ = await self.run_stream([b": keep-alive\n\n"])
        self.assertEqual(status, 502)
        self.assertEqual((self.last()["status"], self.last()["end"]), (502, "cut"))

    async def test_name_the_data_does_not_bear_out(self):
        bad = b'event: response.output_text.delta\ndata: {"type":"response.completed"}\n\n'
        _, text, _ = await self.run_stream([ev("response.created"), bad])
        self.assertNotIn(b"response.completed", text)
        self.assertFixedEnd(text)
        self.assertEqual(self.last()["end"], "event")

    async def test_unknown_or_untyped_data_passes_unnamed_and_never_completes(self):
        extra = [b'data: {"note":"plain"}\n\n', b'data: {"type":"codex.rate_limits","n":1}\n\n']
        _, text, _ = await self.run_stream([ev("response.created")] + extra)
        self.assertFixedEnd(text)
        self.assertEqual(self.last()["end"], "cut")
        _, text, _ = await self.run_stream([ev("response.created")] + extra + [ev("response.completed")])
        self.assertIn(b'\n\ndata: {"note":"plain"}\n\n', text)
        self.assertIn(b'\n\ndata: {"type":"codex.rate_limits","n":1}\n\n', text)
        self.assertNotIn(b"event: codex", text)
        self.assertEqual(self.last()["end"], "completed")

    async def test_named_event_whose_data_has_no_type(self):
        bad = b'event: response.output_text.delta\ndata: {"delta":"hidden text"}\n\n'
        _, text, _ = await self.run_stream([ev("response.created"), bad, ev("response.completed")])
        self.assertFixedEnd(text)
        self.assertClean(text)
        self.assertEqual(self.last()["end"], "event")

    async def test_upstream_address_in_the_stream(self):
        for leak in (ev("response.output_text.delta", delta="see " + SECRET_HOST),
                     ev("response.output_text.delta", delta="see " + SECRET_HOST.upper()),
                     ev("response.output_text.delta", delta="key " + SECRET_KEY),
                     ev("response.output_text.delta", delta="x", **{SECRET_HOST: 1})):
            _, text, _ = await self.run_stream([ev("response.created"), leak, ev("response.completed")])
            self.assertFixedEnd(text)
            self.assertClean(text)
            self.assertEqual(self.last()["end"], "private")

    async def test_cap_refusal_keeps_its_words(self):
        body = b'{"error":{"message":"monthly cap reached; resets at 2027-01-01T00:00:00Z"}}'
        status, text, headers = await self.run_stream([body], status=429, ctype="application/json",
                                                      headers={"Retry-After": "1123200", "X-Upstream": SECRET_HOST})
        self.assertEqual(status, 429)
        self.assertIn(b"monthly cap reached; resets at 2027-01-01T00:00:00Z", text)
        self.assertEqual(headers.get("Retry-After"), "1123200")
        self.assertNotIn("X-Upstream", headers)
        self.assertEqual((self.last()["hub"], self.last()["why"]), (429, "cap"))

    async def test_other_429_names_its_class_and_nothing_else(self):
        for word in ("usage_limit_reached", "model_cooldown", "rate_limit_exceeded"):
            body = json.dumps({"error": {"code": word, "message": "boom at " + SECRET_BASE}}).encode()
            status, text, headers = await self.run_stream([body], status=429, ctype="application/json",
                                                          headers={"Retry-After": "30"})
            self.assertEqual(status, 429)
            self.assertEqual(json.loads(text), {"error": {"message": "Inference unavailable"}})
            self.assertNotIn("Retry-After", headers)
            self.assertEqual(self.last()["why"], word)
        status, _, _ = await self.run_stream([b"<html>hidden text</html>"], status=429, ctype="text/html")
        self.assertEqual((status, self.last()["why"]), (429, "other"))

    async def test_non_stream_answer_is_502(self):
        status, text, _ = await self.run_stream([b'{"output":"hidden text"}'], ctype="application/json")
        self.assertEqual(status, 502)
        self.assertClean(text)
        self.assertEqual((self.last()["hub"], self.last()["why"]), (200, "other"))

    async def test_chat_stream_needs_done(self):
        chunk = b'data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'
        _, cut, _ = await self.run_stream([chunk], path="/v1/chat/completions")
        self.assertFixedEnd(cut)
        self.assertEqual(self.last()["end"], "cut")
        _, text, _ = await self.run_stream([chunk, b"data: [DONE]\n\n"], path="/v1/chat/completions")
        self.assertTrue(text.endswith(b"data: [DONE]\n\n"))
        self.assertEqual(self.last()["end"], "completed")
        named = b'event: response.created\ndata: {"object":"chat.completion.chunk","choices":[]}\n\n'
        status, text, _ = await self.run_stream([named, b"data: [DONE]\n\n"], path="/v1/chat/completions")
        self.assertEqual((status, self.last()["end"]), (502, "event"))
        self.assertNotIn(b"[DONE]", text)
        status, _, _ = await self.run_stream([b'event: error\ndata: {"x":1}\n\n'], path="/v1/chat/completions")
        self.assertEqual((status, self.last()["end"]), (502, "error-event"))

    async def test_messages_stream_needs_message_stop(self):
        start = ev("message_start", message={"id": "m1", "role": "assistant"})
        delta = ev("content_block_delta", index=0, delta={"type": "text_delta", "text": "ready"})
        _, text, _ = await self.run_stream([start, delta], path="/v1/messages", model="claude-test")
        self.assertFixedEnd(text, messages=True)
        self.assertEqual(self.last()["end"], "cut")
        _, text, _ = await self.run_stream([start, delta, ev("message_stop")], path="/v1/messages",
                                           model="claude-test")
        self.assertIn(b"event: message_stop\ndata: ", text)
        self.assertEqual(self.last()["end"], "completed")

    async def test_messages_off_spec_error_event_then_message_stop(self):
        # cp-tbnf F2(a): an error event whose data lacks "type":"error", then message_stop. The hub's own
        # observer would take message_stop as a clean end; the door ends with its fixed error instead.
        start = ev("message_start", message={"id": "m1", "role": "assistant"})
        delta = ev("content_block_delta", index=0, delta={"type": "text_delta", "text": "half an ans"})
        bad = b'event: error\ndata: {"message":"hidden text"}\n\n'
        _, text, _ = await self.run_stream([start, delta, bad, ev("message_stop")], path="/v1/messages",
                                           model="claude-test")
        self.assertNotIn(b"message_stop", text)
        self.assertFixedEnd(text, messages=True)
        self.assertClean(text)
        self.assertEqual(self.last()["end"], "error-event")

    async def test_every_error_shape_ends_with_the_fixed_error(self):
        # One table over the three routes: each answer starts well, then carries an error in one of its shapes, then
        # its route's clean terminal. Each must end with the fixed error, and its terminal must never be forwarded.
        chunk = b'data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{"content":"ok"}}]}\n\n'
        start = ev("message_start", message={"id": "m1", "role": "assistant"})
        routes = {
            "/v1/responses": ("test-model", [ev("response.created")], [ev("response.completed")],
                              (b"response.completed",)),
            "/v1/chat/completions": ("test-model", [chunk], [b"data: [DONE]\n\n"], (b"[DONE]",)),
            "/v1/messages": ("claude-test", [start], [ev("message_stop")], (b"message_stop",)),
        }
        cases = {
            "/v1/responses": {
                "status error": [ev("response.completed", response={"status": "error"})],
                "status failed on a non-error event": [ev("response.in_progress", response={"status": "failed"})],
                "empty error object": [ev("response.output_text.delta", delta="x", error={})],
                "empty error string": [ev("response.output_text.delta", delta="x", error="")],
                "error name after the data": [b'data: {"type":"response.completed","response":{"status":"completed"}}'
                                              b'\nevent: error\n\n'],
            },
            "/v1/chat/completions": {
                "finish reason error": [b'data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},'
                                        b'"finish_reason":"error"}]}\n\n'],
                "empty error object": [b'data: {"object":"chat.completion.chunk","choices":[],"error":{}}\n\n'],
                "status error": [b'data: {"object":"chat.completion.chunk","choices":[],"status":"error"}\n\n'],
                "error name after done": [b"data: [DONE]\nevent: error\n\n"],
            },
            "/v1/messages": {
                "overloaded_error event": [ev("overloaded_error", message="busy")],
                "api_error event": [ev("api_error", message="boom")],
                "an undocumented event": [ev("content_block_note", index=0)],
                "an untyped event": [b'data: {"note":"plain"}\n\n'],
                "empty error object": [ev("message_delta", delta={"stop_reason": None}, error={})],
                "status error": [ev("message_delta", delta={"stop_reason": None}, status="error")],
                "error name after the data": [b'data: {"type":"message_stop"}\nevent: error\n\n'],
            },
        }
        for path, shapes in cases.items():
            model, head, terminal, terminal_marks = routes[path]
            for name, bad in shapes.items():
                with self.subTest(route=path, shape=name):
                    _, text, _ = await self.run_stream(head + bad + terminal, path=path, model=model)
                    self.assertFixedEnd(text, messages=path == "/v1/messages")
                    for mark in terminal_marks:
                        self.assertNotIn(mark, text)
                    self.assertNotEqual(self.last()["end"], "completed")

    async def test_caller_gone(self):
        self.hub.answer = (200, "text/event-stream", [ev("response.created")] + [0.2] +
                           [ev("response.output_text.delta", delta="x" * 1000)] * 50 + [ev("response.completed")],
                           None)
        reader, writer = await asyncio.open_connection("127.0.0.1", self.door_server.port)
        body = json.dumps({"model": "test-model", "stream": True, "input": "hi"}).encode()
        writer.write(b"POST /v1/responses HTTP/1.1\r\nHost: door\r\nAuthorization: Bearer " + BOX_KEY.encode() +
                     b"\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n" % len(body) + body)
        await writer.drain()
        await reader.readuntil(b"response.created")
        writer.transport.abort()
        for _ in range(100):
            await asyncio.sleep(0.05)
            try:
                if self.rows():
                    break
            except FileNotFoundError:
                pass
        self.assertEqual(self.last()["end"], "client-gone")

    async def test_line_limit(self):
        saved = door.MAX_LINE
        door.MAX_LINE = 64
        try:
            big = ev("response.output_text.delta", delta="x" * 200)
            _, text, _ = await self.run_stream([ev("response.created")[:40], 0.05, ev("response.created")[40:], 0.05,
                                                big])
            self.assertFixedEnd(text)
            self.assertEqual(self.last()["end"], "shape")
        finally:
            door.MAX_LINE = saved

    async def test_hub_gets_only_the_bearer_the_type_and_the_named_headers(self):
        await self.post("/v1/responses", headers={"X-Forwarded-For": "127.0.0.1", "Cookie": "c=1",
                                                  "User-Agent": "box", "anthropic-version": "2023-06-01"})
        self.hub.answer = (200, "text/event-stream", [ev("message_stop")], None)
        await self.post("/v1/messages", model="claude-test", headers={"anthropic-version": "2023-06-01",
                                                                      "anthropic-beta": "x", "Cookie": "c=1"})
        sent = [(path, {k.lower(): v for k, v in headers.items()
                        if k.lower() not in ("host", "content-length", "accept-encoding", "user-agent")})
                for _, path, headers, _ in self.hub.calls]
        self.assertEqual(sent, [
            ("/v1/responses", {"authorization": "Bearer " + BOX_KEY, "content-type": "application/json",
                               "accept": "text/event-stream"}),
            ("/v1/messages", {"authorization": "Bearer " + BOX_KEY, "content-type": "application/json",
                              "accept": "text/event-stream", "anthropic-version": "2023-06-01"})])
        self.assertNotIn("box", [h.get("User-Agent") for _, _, h, _ in self.hub.calls])

    async def test_the_hub_gets_the_model_the_route_names(self):
        await self.run_stream(done_stream())
        body = json.loads(self.hub.calls[-1][3])
        self.assertEqual(body["model"], "outside/test-model")
        self.assertEqual(self.hub.calls[-1][1], "/v1/responses")

    # The deltas of each format: a box joins the text of one channel across events.
    @staticmethod
    def chat_chunk(delta, finish=None):
        return b"data: " + json.dumps({"object": "chat.completion.chunk", "choices": [
            {"index": 0, "delta": delta, "finish_reason": finish}]}).encode() + b"\n\n"

    def delta_formats(self):
        start = ev("message_start", message={"id": "m1", "role": "assistant"})
        return {
            "responses text": ("/v1/responses", "test-model", [ev("response.created")], [ev("response.completed")],
                               lambda s: ev("response.output_text.delta", item_id="i1", output_index=0,
                                            content_index=0, delta=s)),
            "responses arguments": ("/v1/responses", "test-model", [ev("response.created")],
                                    [ev("response.completed")],
                                    lambda s: ev("response.function_call_arguments.delta", item_id="f1",
                                                 output_index=1, delta=s)),
            "chat content": ("/v1/chat/completions", "test-model", [self.chat_chunk({"role": "assistant"})], [
                self.chat_chunk({}, "stop"), b"data: [DONE]\n\n"], lambda s: self.chat_chunk({"content": s})),
            "chat tool arguments": ("/v1/chat/completions", "test-model", [self.chat_chunk({"role": "assistant"})], [
                self.chat_chunk({}, "tool_calls"), b"data: [DONE]\n\n"],
                lambda s: self.chat_chunk({"tool_calls": [{"index": 0, "function": {"arguments": s}}]})),
            "messages text": ("/v1/messages", "claude-test", [start], [ev("message_stop")],
                              lambda s: ev("content_block_delta", index=0, delta={"type": "text_delta", "text": s})),
            "messages json": ("/v1/messages", "claude-test", [start], [ev("message_stop")],
                              lambda s: ev("content_block_delta", index=1,
                                           delta={"type": "input_json_delta", "partial_json": s})),
        }

    async def test_a_private_string_split_across_events_never_reaches_the_box(self):
        # C1: each part passes the one-event check; joined, they are the endpoint's host or key. At every split
        # position and in every format the answer ends with the fixed error, and no more than the first three
        # characters of the string reach the box: the door holds back a delta that could begin one.
        for name, (path, model, head, tail, delta) in self.delta_formats().items():
            for secret in (SECRET_HOST, SECRET_HOST.upper(), SECRET_KEY):
                for i in range(1, len(secret)):
                    with self.subTest(format=name, secret=secret[:8], split=i):
                        _, text, _ = await self.run_stream(
                            head + [delta("see " + secret[:i]), delta(secret[i:] + " now")] + tail, path=path,
                            model=model)
                        self.assertFixedEnd(text, messages=path == "/v1/messages")
                        self.assertNotIn(secret[:4].lower().encode(), text.lower())
                        self.assertEqual(self.last()["end"], "private")
        # One character an event.
        for secret in (SECRET_HOST, SECRET_KEY):
            path, model, head, tail, delta = self.delta_formats()["responses text"]
            _, text, _ = await self.run_stream(head + [delta(c) for c in secret] + tail, path=path, model=model)
            self.assertFixedEnd(text)
            self.assertNotIn(secret[:4].lower().encode(), text.lower())

    async def test_text_that_only_begins_like_a_private_string_passes_whole(self):
        # The control: what is held back while it could begin a private string passes once it cannot.
        for name, (path, model, head, tail, delta) in self.delta_formats().items():
            with self.subTest(format=name):
                _, text, _ = await self.run_stream(head + [delta("see outsi"), delta("ders here"), delta(" and sk-o"),
                                                           delta("k then")] + tail, path=path, model=model)
                self.assertEqual(self.last()["end"], "completed", text[-300:])
                for part in (b"see outsi", b"ders here", b" and sk-o", b"k then"):
                    self.assertIn(part, text)

    @staticmethod
    def chat_choices(*choices):
        return b"data: " + json.dumps({"object": "chat.completion.chunk", "choices": list(choices)}).encode() + b"\n\n"

    def joined_splits(self):
        """F2: the read's split probes and their kin, by route: (path, model, chunks for a first and a second
        part). A box's client joins the two parts in each (a text member outside a delta, then a delta; or a
        channel keyed by the event's own position, past another channel or a shifted list position)."""
        start = ev("message_start", message={"id": "m1", "role": "assistant", "content": []})
        stop = [ev("message_stop")]
        created, completed = [ev("response.created", response={"id": "r1", "output": []})], [ev("response.completed")]
        chat_end = [self.chat_choices({"index": 0, "delta": {}, "finish_reason": "stop"}), b"data: [DONE]\n\n"]
        # Each answer starts with an event that passes, so the refusal comes as the fixed error event.
        chat_start = [self.chat_choices({"index": 0, "delta": {"role": "assistant"}})]

        def text(i, s):
            return ev("content_block_delta", index=i, delta={"type": "text_delta", "text": s})

        def out(s, oi=0, ci=0, item="i1"):
            return ev("response.output_text.delta", item_id=item, output_index=oi, content_index=ci, delta=s)

        def tool(*calls):
            return self.chat_choices({"index": 0, "delta": {"tool_calls": list(calls)}})

        return {
            "messages block start's text": lambda a, b: ("/v1/messages", "claude-test", [
                start, ev("content_block_start", index=0, content_block={"type": "text", "text": a}),
                text(0, b)] + stop),
            "messages block start's thinking": lambda a, b: ("/v1/messages", "claude-test", [
                start, ev("content_block_start", index=0, content_block={"type": "thinking", "thinking": a}),
                ev("content_block_delta", index=0, delta={"type": "thinking_delta", "thinking": b})] + stop),
            "messages message start's content": lambda a, b: ("/v1/messages", "claude-test", [
                ev("ping"), ev("message_start", message={"id": "m1", "role": "assistant",
                                             "content": [{"type": "text", "text": a}]}), text(0, b)] + stop),
            "messages interleaved blocks": lambda a, b: ("/v1/messages", "claude-test", [
                start, ev("content_block_start", index=0, content_block={"type": "text", "text": ""}),
                ev("content_block_start", index=1, content_block={"type": "text", "text": ""}),
                text(0, a), text(1, "another block"), text(0, b)] + stop),
            "responses content part's text": lambda a, b: ("/v1/responses", "test-model", created + [
                ev("response.output_item.added", output_index=0, item={"id": "i1", "type": "message", "content": []}),
                ev("response.content_part.added", item_id="i1", output_index=0, content_index=0,
                   part={"type": "output_text", "text": a}), out(b)] + completed),
            "responses output item's text": lambda a, b: ("/v1/responses", "test-model", created + [
                ev("response.output_item.added", output_index=0, item={
                    "id": "i1", "type": "message", "content": [{"type": "output_text", "text": a}]}),
                out(b)] + completed),
            "responses interleaved items": lambda a, b: ("/v1/responses", "test-model", created + [
                out(a), out("another item", oi=1, item="i2"), out(b)] + completed),
            "responses interleaved parts": lambda a, b: ("/v1/responses", "test-model", created + [
                out(a), out("another part", ci=1), out(b)] + completed),
            "responses one item id at two positions": lambda a, b: ("/v1/responses", "test-model", created + [
                out(a, oi=0), out("another item", oi=1, item="i2"), out(b, oi=2)] + completed),
            "responses interleaved arguments": lambda a, b: ("/v1/responses", "test-model", created + [
                ev("response.function_call_arguments.delta", item_id="f1", output_index=0, delta=a),
                ev("response.function_call_arguments.delta", item_id="f2", output_index=1, delta="{}"),
                ev("response.function_call_arguments.delta", item_id="f1", output_index=0, delta=b)] + completed),
            "chat shifted tool call positions": lambda a, b: ("/v1/chat/completions", "test-model", chat_start + [
                tool({"index": 0, "id": "c1", "type": "function", "function": {"name": "f", "arguments": a}}),
                tool({"index": 1, "id": "c2", "type": "function", "function": {"name": "g", "arguments": ""}}),
                tool({"index": 1, "function": {"arguments": "{}"}}, {"index": 0, "function": {"arguments": b}})]
                + chat_end),
            "chat interleaved choices": lambda a, b: ("/v1/chat/completions", "test-model", chat_start + [
                self.chat_choices({"index": 0, "delta": {"content": a}}),
                self.chat_choices({"index": 1, "delta": {"content": "another choice"}}),
                self.chat_choices({"index": 0, "delta": {"content": b}})] + chat_end),
            "chat shifted choice positions": lambda a, b: ("/v1/chat/completions", "test-model", chat_start + [
                self.chat_choices({"index": 0, "delta": {"content": a}}, {"index": 1, "delta": {"content": "x"}}),
                self.chat_choices({"index": 1, "delta": {"content": "y"}}, {"index": 0, "delta": {"content": b}})]
                + chat_end),
        }

    async def test_a_private_string_a_box_joins_from_its_channels_never_reaches_it(self):
        # F2: the hold-back follows the text the way a client joins it: by each event's own position (a block's
        # index; an item's output index or id and a part's content index; a choice's and a tool call's index, read
        # from the object), and from text members outside a delta too. Each answer ends with the fixed error, and
        # neither the string nor its first four characters reach the box.
        for name, build in self.joined_splits().items():
            for secret in (SECRET_HOST, SECRET_KEY):
                for i in (1, 4, len(secret) // 2, len(secret) - 1):
                    with self.subTest(case=name, secret=secret[:8], split=i):
                        path, model, chunks = build("see " + secret[:i], secret[i:] + " now")
                        _, text, _ = await self.run_stream(chunks, path=path, model=model)
                        self.assertFixedEnd(text, messages=path == "/v1/messages")
                        self.assertNotIn(secret.lower().encode(), text.lower())
                        self.assertNotIn(secret[:4].lower().encode(), text.lower())
                        self.assertEqual(self.last()["end"], "private")

    async def flows_before_the_end(self, chunks, path, model, marker):
        """(True when marker reaches the box while the hub still holds the rest of its answer back, the whole
        answer). The hub's script waits at "GATE" until this sets the gate."""
        self.hub.gate.clear()
        self.hub.answer = (200, "text/event-stream", chunks, None)
        body = json.dumps({"model": model, "stream": True, "input": "hi"}).encode()
        headers = {"Authorization": "Bearer " + BOX_KEY, "Content-Type": "application/json"}
        seen, arrived = [], asyncio.Event()

        async def read():
            # The door sends its headers with the first block it passes: the wait below covers them too.
            async with self.session.post(self.base + path, data=body, headers=headers) as resp:
                while True:
                    part = await resp.content.readany()
                    if not part:
                        return
                    seen.append(part)
                    if marker in b"".join(seen):
                        arrived.set()

        reader = asyncio.ensure_future(read())
        try:
            await asyncio.wait_for(arrived.wait(), 5)
            flowed = True
        except asyncio.TimeoutError:
            flowed = False
        self.hub.gate.set()
        await reader
        return flowed, b"".join(seen)

    async def test_a_channel_that_has_ended_holds_nothing_back(self):
        # F3 and X9: a channel whose text ends like the start of a private string holds back only while it is
        # open. Once its block, part, item or choice ends, what follows flows as it comes. "HTTP" and "https" are
        # no start of one: the endpoint's host already stands for its address.
        start = ev("message_start", message={"id": "m1", "role": "assistant", "content": []})
        flowing = "FLOWING-" + "f" * 8

        def messages(ending):
            return ("/v1/messages", "claude-test", [
                start, ev("content_block_start", index=0, content_block={"type": "thinking", "thinking": ""}),
                ev("content_block_delta", index=0, delta={"type": "thinking_delta", "thinking": "uses " + ending}),
                ev("content_block_stop", index=0),
                ev("content_block_start", index=1, content_block={"type": "text", "text": ""}),
                ev("content_block_delta", index=1, delta={"type": "text_delta", "text": flowing}), "GATE",
                ev("content_block_stop", index=1), ev("message_stop")])

        def responses(ending):
            return ("/v1/responses", "test-model", [
                ev("response.created", response={"id": "r1", "output": []}),
                ev("response.reasoning_summary_text.delta", item_id="rs1", output_index=0, summary_index=0,
                   delta="uses " + ending),
                ev("response.reasoning_summary_text.done", item_id="rs1", output_index=0, summary_index=0,
                   text="uses " + ending),
                ev("response.output_text.delta", item_id="i1", output_index=1, content_index=0, delta=flowing),
                "GATE", ev("response.completed")])

        def chat_choice(ending):
            return ("/v1/chat/completions", "test-model", [
                self.chat_choices({"index": 0, "delta": {"content": "uses " + ending}, "finish_reason": "stop"},
                                  {"index": 1, "delta": {"content": flowing}}), "GATE",
                self.chat_choices({"index": 1, "delta": {}, "finish_reason": "stop"}), b"data: [DONE]\n\n"])

        def chat_tool(ending):
            return ("/v1/chat/completions", "test-model", [
                self.chat_choices({"index": 0, "delta": {"tool_calls": [
                    {"index": 0, "id": "c1", "type": "function", "function": {"name": "fetch_" + ending}}]}}),
                self.chat_choices({"index": 0, "delta": {"tool_calls": [
                    {"index": 0, "function": {"arguments": flowing}}]}}), "GATE",
                self.chat_choices({"index": 0, "delta": {}, "finish_reason": "tool_calls"}), b"data: [DONE]\n\n"])

        cases = [("messages thinking", messages, ("HTTP", "HTTPS", "https", SECRET_HOST[:5], SECRET_KEY[:6])),
                 ("responses reasoning summary", responses, ("HTTP", SECRET_HOST[:5], SECRET_KEY[:6])),
                 ("chat finished choice", chat_choice, ("HTTP", SECRET_HOST[:5], SECRET_KEY[:6])),
                 ("chat tool name", chat_tool, ("http", "HTTPS"))]
        for name, build, endings in cases:
            for ending in endings:
                with self.subTest(case=name, ending=ending):
                    path, model, chunks = build(ending)
                    flowed, text = await self.flows_before_the_end(chunks, path, model, flowing.encode())
                    self.assertTrue(flowed, "held back until the end: " + repr(text[-300:]))
                    self.assertEqual(self.last()["end"], "completed")

    async def test_a_clean_answer_past_the_hold_limit_after_an_ended_block_completes(self):
        # F3: a clean answer over 16 MiB after a block that ended like the start of a private string completes;
        # nothing of it is held back.
        start = ev("message_start", message={"id": "m1", "role": "assistant", "content": []})
        big = ev("content_block_delta", index=1, delta={"type": "text_delta", "text": "a" * (512 * 1024)})
        for ending in ("HTTPS", SECRET_HOST[:5]):
            with self.subTest(ending=ending):
                chunks = [start, ev("content_block_start", index=0, content_block={"type": "thinking", "thinking": ""}),
                          ev("content_block_delta", index=0,
                             delta={"type": "thinking_delta", "thinking": "the answer uses " + ending}),
                          ev("content_block_stop", index=0),
                          ev("content_block_start", index=1, content_block={"type": "text", "text": ""})] + \
                    [big] * 34 + [ev("content_block_stop", index=1), ev("message_stop")]
                status, text, _ = await self.run_stream(chunks, path="/v1/messages", model="claude-test")
                self.assertEqual((status, self.last()["end"]), (200, "completed"))
                self.assertGreater(len(text), 17 * 1024 * 1024)

    async def test_the_text_kept_across_channels_is_bounded(self):
        # What the door keeps of every channel an answer opens (its text, and the channel itself) has one bound:
        # past it, the answer ends with the fixed error. Below it, the same answer completes.
        saved = door.MAX_LINE
        door.MAX_LINE = 4096
        try:
            for blocks, end in ((8, "completed"), (200, "shape")):
                with self.subTest(blocks=blocks):
                    chunks = [ev("message_start", message={"id": "m1", "role": "assistant", "content": []})]
                    for i in range(blocks):
                        chunks += [ev("content_block_start", index=i, content_block={"type": "text", "text": ""}),
                                   ev("content_block_delta", index=i, delta={"type": "text_delta", "text": "ok"}),
                                   ev("content_block_stop", index=i)]
                    _, text, _ = await self.run_stream(chunks + [ev("message_stop")], path="/v1/messages",
                                                       model="claude-test")
                    self.assertEqual(self.last()["end"], end)
        finally:
            door.MAX_LINE = saved

    async def test_chat_needs_a_finish_reason_before_done(self):
        # C3: the hub writes [DONE] itself when the endpoint's stream ends without one, so [DONE] after an answer
        # cut before its finish reason is not a clean end.
        chunk = self.chat_chunk({"content": "half an ans"})
        _, text, _ = await self.run_stream([chunk, b"data: [DONE]\n\n"], path="/v1/chat/completions")
        self.assertFixedEnd(text)
        self.assertNotIn(b"[DONE]", text)
        self.assertEqual(self.last()["end"], "cut")
        usage = b'data: {"object":"chat.completion.chunk","choices":[],"usage":{"prompt_tokens":1}}\n\n'
        _, text, _ = await self.run_stream([chunk, self.chat_chunk({}, "length"), usage, b"data: [DONE]\n\n"],
                                           path="/v1/chat/completions")
        self.assertTrue(text.endswith(b"data: [DONE]\n\n"))
        self.assertEqual(self.last()["end"], "completed")

    async def test_done_passes_only_on_chat(self):
        # G4 and N12: [DONE] is Chat's terminal alone; on Responses or Messages it is an off-spec event.
        start = ev("message_start", message={"id": "m1", "role": "assistant"})
        for path, model, head, terminal in (("/v1/responses", "test-model", [ev("response.created")],
                                             [ev("response.completed")]),
                                            ("/v1/messages", "claude-test", [start], [ev("message_stop")])):
            with self.subTest(route=path):
                _, text, _ = await self.run_stream(head + [b"data: [DONE]\n\n"] + terminal, path=path, model=model)
                self.assertNotIn(b"[DONE]", text)
                self.assertFixedEnd(text, messages=path == "/v1/messages")
                self.assertEqual(self.last()["end"], "event")

    async def test_only_an_empty_line_ends_an_event(self):
        # G5: a line of spaces is not the blank line that ends an event; the error name after it still counts.
        bad = b'data: {"type":"response.completed","response":{"status":"completed"}}\n \t \nevent: error\n\n'
        _, text, _ = await self.run_stream([ev("response.created"), bad])
        self.assertNotIn(b"response.completed", text)
        self.assertFixedEnd(text)
        self.assertEqual(self.last()["end"], "error-event")

    async def test_every_sse_line_ending_counts(self):
        # G5: SSE lines end with CR LF, LF or a bare CR, and a CR LF may be split across two reads.
        crs = [c.replace(b"\n", b"\r") for c in done_stream()]
        _, text, _ = await self.run_stream(crs)
        self.assertIn(b"event: response.completed\ndata: ", text)
        self.assertEqual(self.last()["end"], "completed")
        whole = b"".join(c.replace(b"\n", b"\r\n") for c in done_stream())
        cut = [whole[:i] for i in range(len(whole)) if whole[i - 1:i] == b"\r"][:3]
        for head in cut:
            _, text, _ = await self.run_stream([head, 0.02, whole[len(head):]])
            self.assertEqual(self.last()["end"], "completed")
        bad = b'data: {"type":"response.completed","response":{"status":"completed"}}\revent: error\r\r'
        _, text, _ = await self.run_stream([ev("response.created"), bad])
        self.assertNotIn(b"response.completed", text)
        self.assertFixedEnd(text)


class RefusalTests(DoorCase):
    async def assertNothingReachedTheHub(self):
        self.assertEqual(self.hub.calls, [])
        self.assertEqual(self.hub.management, [])

    async def test_refusals_before_the_hub(self):
        status, _, _ = await self.post(key="not-a-key")
        self.assertEqual((status, self.last()["label"], self.last()["hub"], self.last()["route"]),
                         (401, None, None, "/v1/responses"))
        status, _, _ = await self.post(model="other")
        self.assertEqual((status, self.last()["label"]), (400, "box-one"))
        status, _, _ = await self.post(body={"model": "test-model", "input": "hi"})
        self.assertEqual(status, 400)
        async with self.session.get(self.base + "/v1/x?key=" + BOX_KEY) as resp:
            self.assertEqual(resp.status, 404)
        self.assertEqual(self.last()["route"], "other")
        with open(os.path.join(self.data, "door-access.log"), "rb") as handle:
            self.assertClean(handle.read())
        await self.assertNothingReachedTheHub()

    async def test_model_auto_never_passes(self):
        # cp-ai6x R3: the hub resolves "auto" across every group, the outside one included.
        for path in ("/v1/responses", "/v1/chat/completions", "/v1/messages"):
            for model in ("auto", "auto(high)", "AUTO", "outside/auto", "Auto"):
                status, _, _ = await self.post(path, model=model)
                self.assertEqual(status, 400, (path, model))
        await self.assertNothingReachedTheHub()

    async def test_management_and_sign_in_callbacks_never_pass(self):
        secret = {"Authorization": "Bearer test-management-secret"}
        for method, path in (("GET", "/v0/management/config"), ("GET", "/v8/management/config"),
                             ("PUT", "/v8/management/config/access"), ("GET", "/v0/management/api-keys"),
                             ("GET", "/v0/management/oauth-callback?state=x&code=y"),
                             ("POST", "/v8/management/oauth/callback"), ("GET", "/anthropic/callback?state=x"),
                             ("GET", "/codex/callback?state=x"), ("GET", "/antigravity/callback"),
                             ("GET", "/callback?state=x"), ("GET", "/devin/callback"), ("GET", "/management.html"),
                             ("GET", "/v1/models"), ("POST", "/v1/responses/../../v0/management/config"),
                             ("POST", "/v1/messages/count_tokens"), ("GET", "/v1/responses"),
                             ("POST", "/v1beta/models/x:streamGenerateContent")):
            async with self.session.request(method, self.base + path, headers=secret, data=b"{}") as resp:
                self.assertEqual(resp.status, 404, (method, path))
        await self.assertNothingReachedTheHub()

    async def test_an_outside_model_passes_only_on_its_own_format(self):
        # The enrollment is in the Responses format: the hub would translate a Chat or Messages request for the
        # outside model, and a translation can turn the endpoint's error event into a clean end (cp-tbnf F2(a)).
        status, _, _ = await self.post("/v1/chat/completions", model="outside-via-chat")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        status, _, _ = await self.post("/v1/messages", model="outside-via-messages")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        await self.assertNothingReachedTheHub()
        path = os.path.join(self.data, "outside.json")
        with open(path, "w") as handle:
            json.dump({"shape": "chat", "base-url": SECRET_BASE, "api-key": SECRET_KEY}, handle)
        os.chmod(path, 0o600)
        # Saved, the hub not serving it yet: the hub's saved group is still the Responses one.
        status, _, _ = await self.post("/v1/chat/completions", model="outside-via-chat")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        await self.assertNothingReachedTheHub()
        chat = dict(CONFIG, **{"api-keys": {"openai-compatibility": [
            {"name": "outside", "base-url": SECRET_BASE, "prefix": "outside",
             "api-key-entries": [{"api-key": SECRET_KEY}]}]}})
        with open(os.path.join(self.data, "config.yaml"), "w") as handle:
            json.dump(chat, handle)
        self.hub.answer = (200, "text/event-stream", [b'data: {"choices":[]}\n\n', b"data: [DONE]\n\n"], None)
        status, _, _ = await self.post("/v1/chat/completions", model="outside-via-chat")
        self.assertEqual(status, 200)
        status, _, _ = await self.post("/v1/responses", model="test-model")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        os.unlink(path)
        status, _, _ = await self.post("/v1/chat/completions", model="outside-via-chat")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))

    async def test_the_saved_group_decides_what_is_an_outside_model(self):
        # A redeploy changed the outside prefix while the saved config still holds the group under its old one (boot
        # refuses to start on that, and the door holds the line on its own too): the group's models stay outside
        # models, in any spelling of the prefix, and pass only on the enrollment's own route.
        routes = dict(ROUTES, **{"/v1/chat/completions": {"models": {
            "outside-via-chat": "outside/test-model", "upper-via-chat": "OUTSIDE/test-model"}}})
        await self.restart_door(CENTRAL_HUB_OUTSIDE_PREFIX="partner", CENTRAL_HUB_DOOR_ROUTES=json.dumps(routes))
        self.hub.answer = (200, "text/event-stream", [b'data: {"choices":[]}\n\n', b"data: [DONE]\n\n"], None)
        for model in ("outside-via-chat", "upper-via-chat"):
            status, _, _ = await self.post("/v1/chat/completions", model=model)
            self.assertEqual((status, self.last()["why"]), (400, "route-format"), model)
        await self.assertNothingReachedTheHub()
        # Without the prefix's guard (force-model-prefix off), a name the group serves is outside unprefixed too.
        config = dict(CONFIG, routing={"force-model-prefix": False})
        config["api-keys"] = {"codex": [dict(CONFIG["api-keys"]["codex"][0],
                                             models=[{"name": "test-model", "alias": "Test-Model"}])]}
        with open(os.path.join(self.data, "config.yaml"), "w") as handle:
            json.dump(config, handle)
        routes["/v1/chat/completions"]["models"]["bare-via-chat"] = "test-model"
        await self.restart_door(CENTRAL_HUB_DOOR_ROUTES=json.dumps(routes))
        status, _, _ = await self.post("/v1/chat/completions", model="bare-via-chat")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        await self.assertNothingReachedTheHub()

    async def test_routes_match_the_raw_path_and_ignore_the_query(self):
        # N4: an encoded spelling of a route is not that route. The query is dropped as before (a box's Claude
        # client sends /v1/messages?beta=true), and never reaches the hub.
        for path in ("/v1%2fresponses", "/v1/%72esponses", "/%761/responses", "/v1/responses%2F"):
            async with self.session.post(URL(self.base + path, encoded=True), data=b"{}", headers={
                    "Authorization": "Bearer " + BOX_KEY, "Content-Type": "application/json"}) as resp:
                self.assertEqual(resp.status, 404, path)
        await self.assertNothingReachedTheHub()
        self.hub.answer = (200, "text/event-stream", done_stream(), None)
        status, _, _ = await self.post("/v1/responses?beta=true")
        self.assertEqual(status, 200)
        self.assertEqual(self.hub.calls[-1][1], "/v1/responses")

    async def test_a_policy_must_name_a_label_and_cap_every_model_of_every_group(self):
        # The policy rules one at a time (round one's mutant on the label check stayed green), and C16: a cap on
        # one model only leaves every other model of the group uncapped at the hub.
        edge = "box-edge-" + "W" * 40
        cases = {
            "no label": {"allowed-groups": ["codex-api-key"], "monthly-caps": {"codex-api-key": {"tokens": 5}}},
            "a label the line cannot hold": {"label": "Box One", "allowed-groups": ["codex-api-key"],
                                             "monthly-caps": {"codex-api-key": {"tokens": 5}}},
            "no group": {"label": "box-edge", "allowed-groups": [], "monthly-caps": {"codex-api-key": {"tokens": 5}}},
            "a zero cap": {"label": "box-edge", "allowed-groups": ["codex-api-key"],
                           "monthly-caps": {"codex-api-key": {"tokens": 0}}},
            "a negative cap": {"label": "box-edge", "allowed-groups": ["codex-api-key"],
                               "monthly-caps": {"codex-api-key": {"tokens": -1}}},
            "a true cap": {"label": "box-edge", "allowed-groups": ["codex-api-key"],
                           "monthly-caps": {"codex-api-key": {"tokens": True}}},
            "a cap on one model only": {"label": "box-edge", "allowed-groups": ["codex-api-key"],
                                        "monthly-caps": {"codex-api-key": {"model-tokens": {"other-model": 5}}}},
            "a cap on the requested model only": {"label": "box-edge", "allowed-groups": ["codex-api-key"],
                                                  "monthly-caps": {"codex-api-key": {
                                                      "model-tokens": {"outside/test-model": 5}}}},
        }
        for name, policy in cases.items():
            with self.subTest(policy=name):
                config = json.loads(json.dumps(CONFIG))
                config["access"]["api-keys"].append(edge)
                config["access"]["api-key-policies"][edge] = policy
                self.write_config(config)
                status, _, _ = await self.post(key=edge)
                self.assertEqual((status, self.last()["why"]), (403, "key-policy"))
        await self.assertNothingReachedTheHub()

    async def test_an_implicit_catalog_without_forced_prefixes_is_outside_unprefixed(self):
        # G8: a Messages enrollment with no model list serves the hub's own Claude names; without forced prefixes an
        # unprefixed Claude name reaches the group too, and the door cannot list those names: while both hold,
        # every unprefixed name is an outside model, which passes only on the native route.
        path = os.path.join(self.data, "outside.json")
        with open(path, "w") as handle:
            json.dump({"shape": "messages", "base-url": SECRET_BASE, "api-key": SECRET_KEY}, handle)
        os.chmod(path, 0o600)
        config = json.loads(json.dumps(CONFIG))
        config["api-keys"] = {"claude": [{"name": "outside", "base-url": SECRET_BASE, "prefix": "outside",
                                          "models": [], "keys": [{"api-key": SECRET_KEY}]}]}
        config["access"]["api-key-policies"][BOX_KEY]["allowed-groups"] = ["outside"]
        config["access"]["api-key-policies"][BOX_KEY]["monthly-caps"] = {"outside": {"tokens": 1000}}
        config["routing"] = {"force-model-prefix": False}
        self.write_config(config)
        routes = dict(ROUTES, **{"/v1/chat/completions": {"models": {"bare-claude": "claude-sonnet-4-5"}}})
        await self.restart_door(CENTRAL_HUB_DOOR_ROUTES=json.dumps(routes))
        status, _, _ = await self.post("/v1/chat/completions", model="bare-claude")
        self.assertEqual((status, self.last()["why"]), (400, "route-format"))
        await self.assertNothingReachedTheHub()
        # The control: with forced prefixes, an unprefixed name never reaches the group, and passes.
        config["routing"] = {"force-model-prefix": True}
        self.write_config(config)
        self.hub.answer = (200, "text/event-stream", [self.finish_chunk(), b"data: [DONE]\n\n"], None)
        status, _, _ = await self.post("/v1/chat/completions", model="bare-claude")
        self.assertEqual(status, 200)

    @staticmethod
    def finish_chunk():
        return b'data: {"object":"chat.completion.chunk","choices":[{"index":0,"delta":{},"finish_reason":"stop"}]}\n\n'

    async def test_no_answer_while_the_saved_config_keeps_logs(self):
        # G1: a management change can turn request logging (or error logs) on while the hub runs; the door reads
        # the saved config, and passes nothing to a hub that would keep the prompt and the upstream address.
        for logs in ({"disable-error-logs": True, "request-log": True}, {"disable-error-logs": False},
                     {"request-log": False}, None):
            with self.subTest(logs=logs):
                config = json.loads(json.dumps(CONFIG))
                if logs is None:
                    del config["observability"]
                else:
                    config["observability"] = {"logs": logs}
                self.write_config(config)
                status, _, _ = await self.post()
                self.assertEqual((status, self.last()["why"]), (503, "logs"))
        await self.assertNothingReachedTheHub()

    async def test_the_door_never_reads_a_config_the_hub_is_writing(self):
        # N8: the hub rewrites config.yaml in place under an exclusive flock. Hold one, as the hub does, over a
        # half-written file whose old tail names the revoked key again: the door waits, and reads the finished file.
        self.hub.answer = (200, "text/event-stream", done_stream(), None)
        revoked = json.loads(json.dumps(CONFIG))
        revoked["access"]["api-keys"].remove(OTHER_KEY)
        del revoked["access"]["api-key-policies"][OTHER_KEY]
        final = yaml_text(revoked)
        torn = final + yaml_text({"access": CONFIG["access"]})
        path = os.path.join(self.data, "config.yaml")
        fd = os.open(path, os.O_RDWR)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            os.ftruncate(fd, 0)
            os.pwrite(fd, torn.encode(), 0)
            request = asyncio.ensure_future(self.post(key=OTHER_KEY))
            await asyncio.sleep(0.3)
            os.ftruncate(fd, 0)
            os.pwrite(fd, final.encode(), 0)
        finally:
            fcntl.flock(fd, fcntl.LOCK_UN)
            os.close(fd)
        status, _, _ = await request
        self.assertEqual(status, 401)
        # A file that names a key twice is refused whole, never read as its last spelling.
        with open(path, "w") as handle:
            handle.write(torn)
        status, _, _ = await self.post(key=OTHER_KEY)
        self.assertNotEqual(status, 200)

    async def test_keys_without_a_label_and_a_cap_never_pass(self):
        status, _, _ = await self.post(key=GUARD_KEY)
        self.assertEqual((status, self.last()["why"]), (401, "key-unknown"))
        status, _, _ = await self.post(key=NOCAP_KEY)
        self.assertEqual((status, self.last()["why"]), (403, "key-policy"))
        status, _, _ = await self.post(key=None)
        self.assertEqual(status, 401)
        await self.assertNothingReachedTheHub()

    async def test_a_revoked_key_is_refused_at_once(self):
        self.hub.answer = (200, "text/event-stream", done_stream(), None)
        status, _, _ = await self.post(key=OTHER_KEY)
        self.assertEqual(status, 200)
        revoked = json.loads(json.dumps(CONFIG))
        revoked["access"]["api-keys"].remove(OTHER_KEY)
        del revoked["access"]["api-key-policies"][OTHER_KEY]
        path = os.path.join(self.data, "config.yaml")
        with open(path + ".new", "w") as handle:
            json.dump(revoked, handle)
        os.replace(path + ".new", path)
        calls = len(self.hub.calls)
        status, _, _ = await self.post(key=OTHER_KEY)
        self.assertEqual(status, 401)
        self.assertEqual(len(self.hub.calls), calls)
        status, _, _ = await self.post(key=BOX_KEY)
        self.assertEqual(status, 200)


class CancelTests(DoorCase):
    async def leave_during(self, answer, wait_for=None):
        """A box sends a request and leaves; True when the hub's call was cancelled within ten seconds."""
        self.hub.left.clear()
        self.hub.answer = answer
        reader, writer = await asyncio.open_connection("127.0.0.1", self.door_server.port)
        body = json.dumps({"model": "test-model", "stream": True, "input": "hi"}).encode()
        writer.write(b"POST /v1/responses HTTP/1.1\r\nHost: door\r\nAuthorization: Bearer " + BOX_KEY.encode() +
                     b"\r\nContent-Type: application/json\r\nContent-Length: %d\r\n\r\n" % len(body) + body)
        await writer.drain()
        if wait_for:
            await reader.readuntil(wait_for)
        else:
            for _ in range(200):
                if self.hub.calls:
                    break
                await asyncio.sleep(0.01)
        writer.transport.abort()
        try:
            await asyncio.wait_for(self.hub.left.wait(), 10)
            return True
        except asyncio.TimeoutError:
            return False

    async def test_a_box_that_leaves_cancels_the_hub_call(self):
        # C11: a silent endpoint holds the hub's call; when the box leaves, the door's call to the hub ends too, so
        # the hub cancels the endpoint's call. Before the hub's headers, and mid-stream.
        self.assertTrue(await self.leave_during("HANG"), "the hub's call outlived the box before any answer")
        self.assertTrue(await self.leave_during((200, "text/event-stream", [ev("response.created"), "HANG"], None),
                                                wait_for=b"response.created"),
                        "the hub's call outlived the box mid-stream")

    def test_the_door_serves_with_cancellation(self):
        # The same setting on the door's own server (main), not only on this test's.
        captured = {}
        saved = door.web.run_app
        door.web.run_app = lambda app, **kw: captured.update(kw)
        try:
            door.main(dict(self.env, CENTRAL_HUB_DOOR_PORT="18080"))
        finally:
            door.web.run_app = saved
        self.assertIs(captured.get("handler_cancellation"), True)


class EgressTests(unittest.IsolatedAsyncioTestCase):
    """C12: the egress guard the outside group's calls go through (its proxy-url): CONNECT on port 443 only, to a
    name that is not refused and resolves to public addresses only, connected to the very address it checked."""

    async def asyncSetUp(self):
        self.received = []

        async def endpoint(reader, writer):
            data = await reader.read(100)
            self.received.append(data)
            writer.write(b"pong:" + data)
            await writer.drain()
            writer.close()

        self.endpoint = await asyncio.start_server(endpoint, "127.0.0.1", 0)
        port = self.endpoint.sockets[0].getsockname()[1]
        self.saved = (door.resolve_public, door.HTTPS_PORT)
        # The test's "public" names all resolve to the loopback endpoint; any name starting "private." to none.
        door.resolve_public = lambda host: None if host.startswith("private.") or host[0].isdigit() else ["127.0.0.1"]
        door.HTTPS_PORT = port
        self.port = port
        settings = door.Settings({"CENTRAL_HUB_DOOR_ROUTES": "{}", "CENTRAL_HUB_PUBLIC_URL": PUBLIC,
                                  "CENTRAL_HUB_ENROLL_REFUSED_DOMAINS": "refused.invalid"})
        self.guard = await door.start_egress(settings, host="127.0.0.1", port=0)
        self.guard_port = self.guard.sockets[0].getsockname()[1]

    async def asyncTearDown(self):
        door.resolve_public, door.HTTPS_PORT = self.saved
        self.guard.close()
        self.endpoint.close()

    async def connect(self, line):
        reader, writer = await asyncio.open_connection("127.0.0.1", self.guard_port)
        writer.write(line + b"\r\nHost: x\r\n\r\n")
        await writer.drain()
        head = await reader.readuntil(b"\r\n\r\n")
        return head, reader, writer

    async def test_a_public_name_on_443_is_piped(self):
        head, reader, writer = await self.connect(b"CONNECT api.example.invalid:%d HTTP/1.1" % self.port)
        self.assertTrue(head.startswith(b"HTTP/1.1 200"), head)
        writer.write(b"ping")
        await writer.drain()
        self.assertEqual(await reader.read(100), b"pong:ping")
        writer.close()

    async def test_everything_else_is_refused_before_any_connection(self):
        for line in (b"CONNECT private.example.invalid:%d HTTP/1.1" % self.port,  # resolves to a private address
                     b"CONNECT refused.invalid:%d HTTP/1.1" % self.port,  # a refused domain
                     b"CONNECT door.example.invalid:%d HTTP/1.1" % self.port,  # this hub's own name
                     b"CONNECT localhost:%d HTTP/1.1" % self.port,
                     b"CONNECT api.example.invalid:%d HTTP/1.1" % (self.port + 1),  # another port
                     b"GET http://api.example.invalid/ HTTP/1.1",  # a plain proxy request
                     b"CONNECT api.example.invalid HTTP/1.1"):
            with self.subTest(line=line):
                head, _, writer = await self.connect(line)
                self.assertTrue(head.startswith(b"HTTP/1.1 403"), head)
                writer.close()
        self.assertEqual(self.received, [])

    async def test_a_loopback_name_passes_only_when_the_proof_names_it(self):
        # The door proof's stand-in runs on loopback: only a name the setting lists may reach it, on 443 only.
        head, _, writer = await self.connect(b"CONNECT 127.0.0.1:%d HTTP/1.1" % self.port)
        self.assertTrue(head.startswith(b"HTTP/1.1 403"), head)
        writer.close()
        settings = door.Settings({"CENTRAL_HUB_DOOR_ROUTES": "{}", "CENTRAL_HUB_EGRESS_LOOPBACK_HOSTS": "127.0.0.1"})
        guard = await door.start_egress(settings, host="127.0.0.1", port=0)
        try:
            self.guard_port, saved = guard.sockets[0].getsockname()[1], self.guard_port
            head, reader, writer = await self.connect(b"CONNECT 127.0.0.1:%d HTTP/1.1" % self.port)
            self.assertTrue(head.startswith(b"HTTP/1.1 200"), head)
            writer.write(b"ping")
            await writer.drain()
            self.assertEqual(await reader.read(100), b"pong:ping")
            writer.close()
            head, _, writer = await self.connect(b"CONNECT 127.0.0.1:%d HTTP/1.1" % (self.port + 1))
            self.assertTrue(head.startswith(b"HTTP/1.1 403"), head)
            writer.close()
            self.guard_port = saved
        finally:
            guard.close()

    def test_only_global_addresses_pass(self):
        for host in ("127.0.0.1", "10.1.2.3", "169.254.169.254", "::1", "fd00::1", "100.64.0.1", "0.0.0.0"):
            self.assertIsNone(self.saved[0](host), host)
        self.assertEqual(self.saved[0]("8.8.8.8"), ["8.8.8.8"])

    async def test_no_address_but_a_global_unicast_one_is_ever_dialed(self):
        # F1: the guard dials an address only when every address of the answer is a global unicast one, and so is
        # each IPv4 address it embeds. A public address beside a loopback one refuses the answer whole (F8's first
        # mutant: all() turned into any()). What passes is dialed, and only that.
        door.resolve_public = self.saved[0]
        real_open, dialed = asyncio.open_connection, []

        async def open_connection(host, port, *args, **kwargs):
            if (host, port) == ("127.0.0.1", self.guard_port):
                return await real_open(host, port, *args, **kwargs)
            dialed.append(host)
            raise OSError("this test connects nowhere")

        asyncio.open_connection = open_connection
        try:
            with answers(dict(NOT_PUBLIC_ANSWERS, **PUBLIC_ANSWERS)) as names:
                for case, addresses in list(NOT_PUBLIC_ANSWERS.items()) + list(PUBLIC_ANSWERS.items()):
                    with self.subTest(answer=case):
                        dialed.clear()
                        head, _, writer = await self.connect(b"CONNECT %s:%d HTTP/1.1" % (names[case].encode(),
                                                                                          self.port))
                        writer.close()
                        # Nothing listens on the public addresses here: every answer ends 403.
                        self.assertTrue(head.startswith(b"HTTP/1.1 403"), head)
                        self.assertEqual(dialed, [] if case in NOT_PUBLIC_ANSWERS else addresses)
        finally:
            asyncio.open_connection = real_open


class LogTests(DoorCase):
    async def test_log_rotates_and_never_follows_a_link(self):
        log = os.path.join(self.data, "door-access.log")
        with open(log, "wb") as handle:
            handle.write(b"x" * 5_000_001)
        async with self.session.get(self.base + "/nothing"):
            pass
        self.assertEqual(os.stat(log + ".1").st_size, 5_000_001)
        self.assertEqual(len(self.rows()), 1)
        self.assertEqual(os.stat(log).st_mode & 0o777, 0o600)
        os.unlink(log)
        target = os.path.join(self.data, "elsewhere")
        os.symlink(target, log)
        async with self.session.get(self.base + "/nothing") as resp:
            self.assertEqual(resp.status, 404)
        self.assertFalse(os.path.exists(target))

    async def test_access_line_drops_anything_but_fixed_words(self):
        # A request whose every field carries text: nothing but fixed words may be written.
        await self.post("/v1/responses?x=" + SECRET_KEY, key="Bad Label " + BOX_KEY,
                        headers={"X-Note": "hidden text"}, model="boom " + SECRET_BASE)
        row = self.last()
        self.assertIn(row["why"], door.WORDS)
        with open(os.path.join(self.data, "door-access.log"), "rb") as handle:
            self.assertClean(handle.read())

    async def test_reason_only_returns_fixed_words(self):
        body = json.dumps({"error": {"code": "sk-" + SECRET_KEY, "message": "boom"}}).encode()
        await self.run_stream([body], status=503, ctype="application/json")
        self.assertEqual(self.last()["why"], "other")
        self.assertEqual(door.reason({"error": {"code": "usage_limit_reached"}}), "usage_limit_reached")
        self.assertEqual(door.classify(b"not json at all"), "other")


class EnrollmentTests(DoorCase):
    record = False
    config = NO_GRANTS

    async def page_key(self):
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 200)
            self.assertIn("nonce-", resp.headers.get("Content-Security-Policy", ""))
            self.assertEqual(resp.headers.get("Referrer-Policy"), "no-referrer")
            page = await resp.text()
        return serialization.load_der_public_key(base64.b64decode(re.search(r"atob\('([^']+)'\)", page).group(1)))

    async def save(self, proof, base, key, shape, origin=PUBLIC, pub=None, scheme="Bearer "):
        pub = pub or await self.page_key()
        self.pub = pub
        aes, iv = os.urandom(32), os.urandom(12)
        payload = AESGCM(aes).encrypt(iv, json.dumps({"base": base, "key": key, "shape": shape}).encode(), None)
        wrapped = pub.encrypt(aes, padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(),
                                                label=None))
        b64 = lambda b: base64.b64encode(b).decode()  # noqa: E731
        headers = {"Authorization": scheme + proof, "Content-Type": "application/json"}
        if origin:
            headers["Origin"] = origin
        async with self.session.post(self.base + "/enter", headers=headers, data=json.dumps(
                {"wrapped": b64(wrapped), "iv": b64(iv), "payload": b64(payload)}).encode()) as resp:
            return resp.status, await resp.json(content_type=None)

    def invite(self):
        return hubadmin.invite(self.env, self.data).split("#", 1)[1]

    def saved(self):
        return os.path.exists(os.path.join(self.data, "outside.json"))

    async def test_no_page_without_an_open_invitation(self):
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 410)
        self.assertEqual(self.last()["why"], "no-invitation")

    async def test_a_save_that_goes_live_closes_the_link(self):
        proof = self.invite()
        status, answer = await self.save(proof, "https://api.example.invalid/v1/", "sk-test-" + "k" * 30, "responses")
        check = answer.pop("check", None)
        self.assertEqual((status, answer), (200, {"saved": True, "live": True}))
        self.assertRegex(check or "", r"^[0-9a-f]{4}-[0-9a-f]{4}$")
        status_line = await asyncio.to_thread(hubadmin.outside_status, self.env, self.data)
        self.assertIn("check " + check, status_line)
        self.assertTrue(status_line.endswith("), live"), status_line)
        self.assertEqual(self.last()["why"], "saved-live")
        with open(os.path.join(self.data, "outside.json")) as handle:
            record = json.load(handle)
        self.assertEqual(record, {"shape": "responses", "base-url": "https://api.example.invalid/v1",
                                  "api-key": "sk-test-" + "k" * 30})
        self.assertEqual(os.stat(os.path.join(self.data, "outside.json")).st_mode & 0o777, 0o600)
        self.assertEqual(list(self.hub.owned), ["codex"])
        self.assertFalse(os.path.exists(os.path.join(self.data, "invitation.json")))
        status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses",
                                    pub=self.pub)
        self.assertEqual(status, 410, "a replay after the save must find the link closed")
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 410)
        with open(os.path.join(self.data, "door-access.log"), "rb") as handle:
            log = handle.read()
        self.assertNotIn(b"sk-test-", log)
        self.assertNotIn(b"api.example.invalid", log)
        self.assertNotIn(proof.encode(), log)

    async def test_a_save_the_hub_has_not_taken_up_is_told_apart(self):
        # dy-601j7, first point: saved but not live is not a refusal; the link still closes.
        self.hub.put_status = 500
        proof = self.invite()
        status, answer = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "chat")
        answer.pop("check", None)
        self.assertEqual((status, answer), (200, {"saved": True, "live": False}))
        status_line = await asyncio.to_thread(hubadmin.outside_status, self.env, self.data)
        self.assertIn("not live: run outside-apply", status_line)
        self.assertEqual(self.last()["why"], "saved-pending")
        self.assertTrue(self.saved())
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 410)

    async def test_refusals_save_nothing_and_leave_the_link_open(self):
        proof = self.invite()
        for base, key, shape, field in (
                ("http://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://user@api.example.invalid/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://api.example.invalid:8443/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://api.example.invalid/v1?x=1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://refused.invalid/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://door.example.invalid/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://private.example.invalid/v1", "sk-test-" + "k" * 30, "responses", "address"),
                ("https://api.example.invalid/v1", "short", "responses", "key"),
                ("https://api.example.invalid/v1", "has a space in it", "responses", "key"),
                ("https://api.example.invalid/v1", "sk-test-" + "k" * 30, "gemini", "format")):
            status, answer = await self.save(proof, base, key, shape)
            self.assertEqual((status, answer), (400, {"saved": False, "field": field}), base)
            self.assertFalse(self.saved())
            self.assertEqual(self.hub.owned, {})
        status, answer = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "messages")
        self.assertEqual(status, 200)

    async def test_an_address_that_is_not_global_unicast_is_never_saved(self):
        # F1: the enrollment holds its address to the egress guard's rule, by the same function: every address the
        # name resolves to must be a global unicast one, and so must each IPv4 address it embeds.
        proof, stand_in = self.invite(), door.public_only
        door.public_only = REAL_PUBLIC_ONLY
        try:
            with answers(dict(NOT_PUBLIC_ANSWERS, **PUBLIC_ANSWERS)) as names:
                pub = await self.page_key()
                for case in NOT_PUBLIC_ANSWERS:
                    with self.subTest(answer=case):
                        status, answer = await self.save(proof, "https://%s/v1" % names[case], "sk-test-" + "k" * 30,
                                                         "responses", pub=pub)
                        self.assertEqual((status, answer), (400, {"saved": False, "field": "address"}))
                        self.assertFalse(self.saved())
                        self.assertEqual(self.hub.owned, {})
                status, _ = await self.save(proof, "https://%s/v1" % names["public"], "sk-test-" + "k" * 30,
                                            "responses", pub=pub)
                self.assertEqual(status, 200)
        finally:
            door.public_only = stand_in

    async def test_a_save_needs_the_origin_and_the_invitation(self):
        proof = self.invite()
        status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses",
                                    origin="https://elsewhere.invalid")
        self.assertEqual(status, 403)
        status, _ = await self.save("A" * 43, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        self.assertEqual(status, 410)
        newer = self.invite()
        status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        self.assertEqual(status, 410, "a new invitation must supersede the old one")
        self.assertFalse(self.saved())
        status, _ = await self.save(newer, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        self.assertEqual(status, 200)

    async def test_an_expired_invitation_is_closed(self):
        proof = self.invite()
        pub = await self.page_key()
        path = os.path.join(self.data, "invitation.json")
        with open(path) as handle:
            invitation = json.load(handle)
        invitation["expires"] = 1
        with open(path, "w") as handle:
            json.dump(invitation, handle)
        status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses",
                                    pub=pub)
        self.assertEqual(status, 410)
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 410)
        self.assertFalse(self.saved())

    async def test_the_proof_must_come_as_a_bearer(self):
        # N12: the link's proof is accepted only in the form the page sends, "Bearer <proof>".
        proof = self.invite()
        for scheme in ("", "bearer ", "Basic "):
            status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses",
                                        scheme=scheme)
            self.assertEqual(status, 410, scheme)
            self.assertFalse(self.saved())
        status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        self.assertEqual(status, 200)

    async def test_no_enrollment_while_a_box_key_allows_an_outside_group(self):
        # C7: a key issued for an earlier enrollment would reach a new endpoint at once, before anyone compared
        # the check. Neither an invitation nor a save goes ahead while any key allows an outside group.
        granted = json.loads(json.dumps(NO_GRANTS))
        granted["access"]["api-key-policies"][BOX_KEY]["allowed-groups"] = ["claude-oauth", "codex-api-key"]
        granted["access"]["api-key-policies"][BOX_KEY]["monthly-caps"]["codex-api-key"] = {"tokens": 5}
        proof = self.invite()
        self.write_config(granted)
        status, answer = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        self.assertEqual((status, answer), (503, {"saved": False, "field": "not-ready"}))
        self.assertEqual(self.last()["why"], "granted")
        self.assertFalse(self.saved())
        self.assertEqual(self.hub.owned, {})
        with self.assertRaises(Exception) as caught:
            self.invite()
        self.assertIn("box-one", str(caught.exception))
        self.write_config(NO_GRANTS)
        status, _ = await self.save(self.invite(), "https://api.example.invalid/v1", "sk-test-" + "k" * 30,
                                    "responses")
        self.assertEqual(status, 200)

    def test_an_invitation_is_read_once_to_check_it(self):
        # N7: a check that reads the invitation twice can find it gone the second time (a save in between).
        proof = self.invite()
        real, reads = hubadmin.read_invitation, []

        def once(data_dir):
            reads.append(data_dir)
            return real(data_dir) if len(reads) == 1 else None

        hubadmin.read_invitation = once
        try:
            self.assertTrue(hubadmin.invitation_valid(self.data, proof))
        finally:
            hubadmin.read_invitation = real

    async def test_a_saved_enrollment_and_its_closed_link_reach_the_disk(self):
        # C18: the enrollment's new name and the invitation's removal are directory changes: the directory is
        # synced after each, so a power cut cannot bring back the link or lose the save.
        proof = self.invite()
        real, synced = os.fsync, []

        def fsync(fd):
            if stat.S_ISDIR(os.fstat(fd).st_mode):
                synced.append(fd)
            return real(fd)

        os.fsync = fsync
        try:
            status, _ = await self.save(proof, "https://api.example.invalid/v1", "sk-test-" + "k" * 30, "responses")
        finally:
            os.fsync = real
        self.assertEqual(status, 200)
        self.assertGreaterEqual(len(synced), 2)


class FakeAdminHub:
    """The hub's management API as hubadmin.py uses it: access under an ETag, the outside group, the model list by
    the running state (which a test can hold back, as a slow reload would), the usage read and any other path.
    Every change is saved to config.yaml on the volume, as the hub saves it."""

    def __init__(self, data):
        self.data = data
        self.access = {"api-keys": [GUARD_KEY], "api-key-policies": {}}
        self.owned = {}
        self.revision = 0
        self.hold = False
        # "before" drops an access PATCH unsaved, "after" saves it and then drops the answer.
        self.drop_patch = None
        self.running_keys, self.running_owned = [], {}
        self.save()

    def etag(self):
        return '"r%d"' % self.revision

    def change(self):
        self.revision += 1
        self.save()

    def save(self):
        doc = self.doc()
        path = os.path.join(self.data, "config.yaml")
        with open(path + ".new", "w") as handle:
            json.dump(doc, handle)
        os.replace(path + ".new", path)
        if not self.hold:
            self.reload()

    def doc(self):
        doc = {"config-version": 8, "server": {"host": "127.0.0.1", "port": 8317}, "access": self.access,
               "management": {"secret-key": MANAGEMENT_HASH},
               "observability": {"logs": {"disable-error-logs": True, "request-log": False}}}
        if self.owned:
            doc["api-keys"] = self.owned
        return doc

    def reload(self):
        self.running_keys = list(self.access["api-keys"])
        self.running_owned = json.loads(json.dumps(self.owned))

    def running_entries(self):
        return {(provider, group.get("base-url"), key.get("api-key")) for provider, groups in self.running_owned.items()
                for group in groups for key in group.get("keys") or []}

    async def handle(self, r):
        body, path, method = await r.read(), r.rel_url.path, r.method
        ok = web.json_response({"status": "ok"})
        if path == "/v1/models":
            if r.headers.get("Authorization", "")[7:] not in self.running_keys:
                return web.json_response({"error": "unauthorized"}, status=401)
            ids = ["%s/%s" % (group["prefix"], model["alias"]) for groups in self.running_owned.values()
                   for group in groups for model in group.get("models") or []]
            return web.json_response({"data": [{"id": i} for i in ids]})
        if method != "GET" and r.headers.get("If-Match") not in (None, self.etag()):
            return web.json_response({"error": "changed"}, status=412)
        # The v8 tree's other shapes of the same values: YAML, a bare list, a bare object, a bare string.
        if path == "/v8/management/config.yaml" and method == "GET":
            return web.Response(text=yaml_text(self.doc()), content_type="application/yaml")
        if path == "/v8/management/config/access/api-keys" and method == "GET":
            return web.json_response(self.access["api-keys"])
        if path == "/v8/management/config/access/api-key-policies" and method == "GET":
            return web.json_response(self.access["api-key-policies"])
        if path == "/v8/management/config/management/secret-key" and method == "GET":
            return web.json_response(MANAGEMENT_HASH)
        if path == "/v8/management/config/access":
            if method == "GET":
                return web.json_response(self.access, headers={"ETag": self.etag()})
            if method == "PATCH" and self.drop_patch == "before":
                r.transport.abort()
                return ok
            change = json.loads(body)
            if method == "PATCH":
                for name, value in change.items():
                    if isinstance(value, dict) and isinstance(self.access.get(name), dict):
                        self.access[name] = dict(self.access[name], **value)
                    else:
                        self.access[name] = value
            else:
                self.access = change
            self.change()
            if method == "PATCH" and self.drop_patch == "after":
                r.transport.abort()
            return ok
        if path == "/v8/management/config" and method == "GET":
            owned, running = json.loads(json.dumps(self.owned)), self.running_entries()
            for provider, groups in owned.items():
                for group in groups:
                    for key in group.get("keys") or []:
                        if (provider, group.get("base-url"), key.get("api-key")) in running:
                            key["auth-index"] = "live-1"
            return web.json_response({"config-version": 8, "access": self.access, "api-keys": owned},
                                     headers={"ETag": self.etag()})
        if path == "/v8/management/config/api-keys":
            self.owned = json.loads(body) if method == "PUT" else {}
            self.change()
            return ok
        if path == "/v8/management/observability/usage/client-keys":
            return web.json_response({"rows": [], "resets_at": "2027-01-01T00:00:00Z"})
        if path == "/v0/management/codex-api-key":
            return web.json_response({"codex-api-key": [{"api-key": SECRET_KEY, "base-url": SECRET_BASE,
                                                         "prefix": "outside"}]})
        if path == "/v0/management/anthropic-auth-url":
            return web.json_response({"status": "ok", "url": "https://claude.example.invalid/oauth?state=abc"})
        return ok


class AdminTests(unittest.IsolatedAsyncioTestCase):
    """The admin road (hubadmin.py, as admin.sh runs it) against a fake management API."""

    async def asyncSetUp(self):
        self.data = tempfile.mkdtemp(prefix="admin-test-")
        os.chmod(self.data, 0o700)
        self.hub = FakeAdminHub(self.data)
        app = web.Application()
        app.router.add_route("*", "/{path:.*}", self.hub.handle)
        self.server = TestServer(app, host="127.0.0.1")
        await self.server.start_server()
        self.env = {"CENTRAL_HUB_DATA_DIR": self.data, "CENTRAL_HUB_TEMPLATE_DIR": FOLDER,
                    "CENTRAL_HUB_HUB_URL": "http://127.0.0.1:%d" % self.server.port,
                    "CENTRAL_HUB_MANAGEMENT_SECRET": "test-management-secret",
                    "CENTRAL_HUB_OUTSIDE_MODELS": "test-model", "CENTRAL_HUB_PUBLIC_URL": PUBLIC}
        self.saved_wait = hubadmin.LIVE_WAIT_SECONDS
        hubadmin.LIVE_WAIT_SECONDS = 1

    async def asyncTearDown(self):
        hubadmin.LIVE_WAIT_SECONDS = self.saved_wait
        await self.server.close()
        shutil.rmtree(self.data, ignore_errors=True)

    async def admin(self, *argv, stdin=""):
        """Run one admin command as admin.sh runs it: (exit code, stdout, stderr)."""
        def run():
            out, err, saved = io.StringIO(), io.StringIO(), sys.stdin
            sys.stdin = io.StringIO(stdin)
            try:
                with contextlib.redirect_stdout(out), contextlib.redirect_stderr(err):
                    code = hubadmin.main(list(argv), self.env)
            finally:
                sys.stdin = saved
            return code, out.getvalue(), err.getvalue()
        return await asyncio.to_thread(run)

    async def issue(self, label, *groups):
        code, out, err = await self.admin("key-issue", label, "1000", *(groups or ("claude-oauth",)))
        self.assertEqual(code, 0, err)
        return out.strip()

    def enroll(self, key=SECRET_KEY):
        hubadmin.hubconfig.write_record(self.data, {"shape": "responses", "base-url": SECRET_BASE, "api-key": key})

    async def test_key_delete_refuses_a_labelled_key_and_the_last_usable_one(self):
        # C8: key-delete removed a key and left its policy, which then blocked every later revoke. It now takes
        # only a key with no label (one an earlier build issued), in one guarded change, never the last usable one.
        key = await self.issue("box-one")
        code, _, err = await self.admin("key-delete", stdin=key + "\n")
        self.assertNotEqual(code, 0)
        self.assertIn("key-revoke", err)
        self.assertIn(key, self.hub.access["api-keys"])
        self.assertIn(key, self.hub.access["api-key-policies"])
        legacy = "legacy-" + "L" * 40
        self.hub.access["api-keys"].append(legacy)
        self.hub.change()
        code, _, err = await self.admin("key-delete", stdin=legacy)  # no newline at the end
        self.assertEqual(code, 0, err)
        self.assertNotIn(legacy, self.hub.access["api-keys"])
        for keys in (["K", "K"], [" K ", "K"], ["K", "  "], ["K"]):
            with self.subTest(keys=keys):
                self.hub.access = {"api-keys": list(keys), "api-key-policies": {}}
                self.hub.change()
                code, _, _ = await self.admin("key-delete", stdin="K\n")
                self.assertNotEqual(code, 0)
                self.assertEqual(self.hub.access["api-keys"], keys)
        self.hub.access = {"api-keys": ["G", "K", "K"], "api-key-policies": {}}
        self.hub.change()
        code, _, err = await self.admin("key-delete", stdin="K\n")
        self.assertEqual((code, self.hub.access["api-keys"]), (0, ["G"]), err)

    async def test_an_orphan_policy_never_blocks_revoke_issue_or_status(self):
        # C8: a policy whose key an older road deleted. Revoke, issue and status go on, and revoke clears it.
        a = await self.issue("box-a")
        b = await self.issue("box-b")
        self.hub.access["api-keys"].remove(a)
        self.hub.change()
        code, out, err = await self.admin("key-revoke", "box-b")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)
        self.assertNotIn(b, self.hub.access["api-keys"])
        code, out, err = await self.admin("key-status", "box-a")
        self.assertEqual((code, out.split()[0]), (0, "revoked"), err)
        code, out, err = await self.admin("key-revoke", "box-a")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)
        self.assertNotIn(a, self.hub.access["api-key-policies"])
        await self.issue("box-c")

    async def test_status_never_says_revoked_while_the_key_still_serves(self):
        # C9: a policy removed by a management write leaves its key serving; a label changed in place leaves the
        # old label's key serving. Neither is a revocation, and neither is a label never issued here.
        key = await self.issue("box-one")
        del self.hub.access["api-key-policies"][key]
        self.hub.change()
        code, out, _ = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)
        self.assertNotIn(key, self.hub.access["api-keys"])
        code, out, _ = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (0, "revoked"))
        two = await self.issue("box-two")
        self.hub.access["api-key-policies"][two]["label"] = "box-three"
        self.hub.change()
        code, out, _ = await self.admin("key-status", "box-two")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))
        code, out, _ = await self.admin("key-status", "box-never")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))

    async def test_revoke_is_certified_only_once_the_running_hub_refuses_the_key(self):
        # C15, F6 and X7: the saved file can change before the running hub reloads it. A revoke that ended
        # unavailable stays pending: status and a second revoke finish its check against the running hub, and say
        # revoked only once it refuses the key.
        key = await self.issue("box-one")
        self.hub.hold = True
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual(code, 3, (out, err))
        self.assertNotIn("revoked", out)
        code, out, _ = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"), "status certified a revoke the hub still serves")
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual(code, 3, (out, err))
        self.assertNotIn("absent", out)
        self.assertNotIn("revoked", out)
        self.hub.hold = False
        self.hub.reload()
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)
        with open(os.path.join(self.data, "box-keys.json")) as handle:
            self.assertNotIn(key, handle.read(), "the record keeps a key the running hub already refuses")
        code, out, err = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (0, "revoked"), err)
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual((code, out.strip()), (0, "absent"), err)
        # Status alone finishes a pending revoke too.
        await self.issue("box-three")
        self.hub.hold = True
        code, _, _ = await self.admin("key-revoke", "box-three")
        self.assertEqual(code, 3)
        self.hub.hold = False
        self.hub.reload()
        code, out, err = await self.admin("key-status", "box-three")
        self.assertEqual((code, out.split()[0]), (0, "revoked"), err)
        code, out, err = await self.admin("key-revoke", "box-three")
        self.assertEqual((code, out.strip()), (0, "absent"), err)
        await self.issue("box-two")
        code, out, err = await self.admin("key-revoke", "box-two")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)

    async def test_revoke_refuses_a_label_more_than_one_key_answers_to(self):
        # X5 and F8: two policies carrying one label (a management write or a restore), or a policy whose key is not
        # the one key-issue recorded for its label, are two keys answering to it. Revoke deletes neither and says
        # how many; status certifies nothing.
        one = await self.issue("box-one")
        two = await self.issue("box-two")
        self.hub.access["api-key-policies"][two]["label"] = "box-one"
        self.hub.change()
        code, out, err = await self.admin("key-revoke", "box-one")
        self.assertEqual(code, 1, (out, err))
        self.assertIn("box-one", err)
        self.assertIn("2", err)
        self.assertNotIn(one, err + out)
        self.assertNotIn(two, err + out)
        self.assertIn(one, self.hub.access["api-keys"])
        self.assertIn(two, self.hub.access["api-keys"])
        code, out, _ = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))
        # A record that disagrees with the label's holder: the policy of the key issued as box-three is gone, and
        # another listed key's policy carries the label.
        three = await self.issue("box-three")
        legacy = "legacy-" + "L" * 40
        del self.hub.access["api-key-policies"][three]
        self.hub.access["api-keys"].append(legacy)
        self.hub.access["api-key-policies"][legacy] = {"label": "box-three", "allowed-groups": ["claude-oauth"],
                                                       "monthly-caps": {"claude-oauth": {"tokens": 5}}}
        self.hub.change()
        code, out, err = await self.admin("key-revoke", "box-three")
        self.assertEqual(code, 1, (out, err))
        self.assertIn("box-three", err)
        self.assertNotIn(legacy, err + out)
        self.assertIn(three, self.hub.access["api-keys"])
        self.assertIn(legacy, self.hub.access["api-keys"])
        code, out, _ = await self.admin("key-status", "box-three")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))
        # The key issued as box-four now carries another label: revoking box-four would take box-five's key.
        four = await self.issue("box-four")
        self.hub.access["api-key-policies"][four]["label"] = "box-five"
        self.hub.change()
        code, out, err = await self.admin("key-revoke", "box-four")
        self.assertEqual(code, 1, (out, err))
        self.assertIn("box-four", err)
        self.assertNotIn(four, err + out)
        self.assertIn(four, self.hub.access["api-keys"])
        self.assertIn(four, self.hub.access["api-key-policies"])

    async def test_an_issue_the_hub_did_not_save_leaves_no_record(self):
        # F6: a key-issue whose change did not reach a 200 save leaves no issue record, so status never calls a key
        # nobody holds revoked. When the hub saved it and only the answer was lost, the key stands as issued:
        # status says active, and revoke takes it.
        self.hub.drop_patch = "before"
        code, out, err = await self.admin("key-issue", "box-one", "1000", "claude-oauth")
        self.assertEqual(code, 3, (out, err))
        self.assertEqual(out.strip(), "")
        self.assertIn("key-status box-one", err)
        record = os.path.join(self.data, "box-keys.json")
        if os.path.exists(record):
            with open(record) as handle:
                self.assertNotIn("box-one", json.load(handle))
        code, out, _ = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (3, "unavailable"))
        self.hub.drop_patch = "after"
        code, out, err = await self.admin("key-issue", "box-two", "1000", "claude-oauth")
        self.assertEqual(code, 3, (out, err))
        self.hub.drop_patch = None
        code, out, err = await self.admin("key-status", "box-two")
        self.assertEqual((code, out.split()[0]), (0, "active"), err)
        code, out, err = await self.admin("key-revoke", "box-two")
        self.assertEqual((code, out.strip()), (0, "revoked"), err)

    async def test_the_issue_record_must_be_a_private_file_of_this_user(self):
        # F6: the record is read as the other volume files are: a regular file of this user, mode 0600 exactly.
        await self.issue("box-one")
        record = os.path.join(self.data, "box-keys.json")
        for mode in (0o644, 0o640, 0o400):
            with self.subTest(mode=oct(mode)):
                os.chmod(record, mode)
                code, out, _ = await self.admin("key-status", "box-one")
                self.assertEqual((code, out.split()[0]), (3, "unavailable"))
                code, out, _ = await self.admin("key-issue", "box-two", "1000", "claude-oauth")
                self.assertNotEqual(code, 0)
        os.chmod(record, 0o600)
        code, out, err = await self.admin("key-status", "box-one")
        self.assertEqual((code, out.split()[0]), (0, "active"), err)

    async def test_a_generic_read_never_prints_a_key_the_secret_or_its_hash_whatever_its_shape(self):
        # F4: without reveal, no box key, guard key, management secret or its stored hash is printed, whatever the
        # answer's shape: a bare list, a bare object keyed by keys, a bare string, or YAML (refused, with a pointer
        # to reveal).
        key = await self.issue("box-one")
        secrets_ = (key, GUARD_KEY, MANAGEMENT_HASH, "test-management-secret")
        for path in ("/v8/management/config.yaml", "/v8/management/config/access/api-keys",
                     "/v8/management/config/access/api-key-policies",
                     "/v8/management/config/management/secret-key", "/v8/management/config"):
            with self.subTest(path=path):
                code, out, err = await self.admin("get", path)
                for value in secrets_:
                    self.assertNotIn(value, out)
                if path.endswith(".yaml"):
                    self.assertEqual(code, 1)
                    self.assertIn("reveal", err)
                else:
                    self.assertEqual(code, 0, err)
                    self.assertRegex(out, r"<redacted>|<key 1>")
        code, out, err = await self.admin("reveal", "/v8/management/config/access/api-keys")
        self.assertEqual(code, 0, err)
        self.assertIn(key, out)
        code, out, err = await self.admin("reveal", "/v8/management/config.yaml")
        self.assertEqual(code, 0, err)
        self.assertIn(MANAGEMENT_HASH, out)

    async def test_apply_reads_the_enrollment_under_the_lock(self):
        # C13 and N7: an apply that read the enrollment before it took the lock could write back a group that an
        # outside-remove had just taken out.
        self.enroll()
        entered, real_lock = threading.Event(), hubadmin.lock

        @contextlib.contextmanager
        def watched(data_dir, timeout=hubadmin.LOCK_WAIT_SECONDS):
            entered.set()
            with real_lock(data_dir, timeout):
                yield

        fd = os.open(os.path.join(self.data, "admin.lock"), os.O_RDWR | os.O_CREAT, 0o600)
        hubadmin.lock = watched
        try:
            fcntl.flock(fd, fcntl.LOCK_EX)
            task = asyncio.ensure_future(asyncio.to_thread(hubadmin.apply_outside, self.env, self.data, FOLDER, 0))
            self.assertTrue(await asyncio.to_thread(entered.wait, 10))
            hubadmin.hubconfig.remove_record(self.data)
            fcntl.flock(fd, fcntl.LOCK_UN)
            await task
        finally:
            hubadmin.lock = real_lock
            os.close(fd)
        self.assertEqual(self.hub.owned, {})

    async def test_apply_says_live_only_once_the_running_hub_serves_the_new_group(self):
        # C14: the old group's models stay listed until the running hub reloads; the same names prove nothing.
        self.enroll()
        code, out, err = await self.admin("outside-apply")
        self.assertEqual((code, out.strip()), (0, "live"), err)
        self.hub.hold = True
        self.enroll("sk-replacement-" + "R" * 30)
        code, out, err = await self.admin("outside-apply")
        self.assertEqual((code, out.strip()), (0, "pending"), err)
        code, out, _ = await self.admin("outside-status")
        self.assertIn("not live", out)
        self.hub.hold = False
        self.hub.reload()
        code, out, err = await self.admin("outside-apply")
        self.assertEqual((code, out.strip()), (0, "live"), err)

    async def test_issue_prints_the_groups_it_issued(self):
        # N7: the groups were resolved again after the lock, so an outside-remove in between left an issued key
        # unprinted. They are resolved once, under the lock.
        self.enroll()
        real, calls = hubadmin.hubconfig.read_record, []

        def first_only(data_dir):
            calls.append(data_dir)
            return real(data_dir) if len(calls) == 1 else None

        hubadmin.hubconfig.read_record = first_only
        try:
            code, out, err = await self.admin("key-issue", "box-one", "1000", "outside")
        finally:
            hubadmin.hubconfig.read_record = real
        self.assertEqual(code, 0, err)
        self.assertRegex(out.strip(), r"^[A-Za-z0-9_-]{48}$")
        self.assertIn("codex-api-key", err)

    async def test_no_invitation_while_a_key_allows_an_outside_group(self):
        # C7, the admin road's side: the refusal names each label to revoke first.
        self.enroll()
        await self.issue("box-one", "outside")
        code, _, err = await self.admin("outside-remove")
        self.assertEqual(code, 0, err)
        code, out, err = await self.admin("invite")
        self.assertEqual(code, 1)
        self.assertIn("key-revoke box-one", err)
        self.assertNotIn("/enter#", out)
        code, _, err = await self.admin("key-revoke", "box-one")
        self.assertEqual(code, 0, err)
        code, out, err = await self.admin("invite")
        self.assertEqual(code, 0, err)
        self.assertIn("/enter#", out)

    async def test_management_reads_print_no_credential(self):
        # C19: a generic read prints every credential value as <redacted> (keys, client keys, addresses); what a
        # sign-in needs stays. A credential is shown only by asking for it by name (reveal).
        code, out, err = await self.admin("get", "/v0/management/codex-api-key")
        self.assertEqual(code, 0, err)
        self.assertNotIn(SECRET_KEY, out)
        self.assertNotIn(SECRET_HOST, out.lower())
        self.assertIn("redacted", out)
        key = await self.issue("box-one")
        code, out, _ = await self.admin("get", "/v8/management/config/access")
        self.assertNotIn(key, out)
        self.assertNotIn(GUARD_KEY, out)
        self.assertIn("box-one", out)
        code, out, _ = await self.admin("get", "/v0/management/anthropic-auth-url")
        self.assertIn("https://claude.example.invalid/oauth?state=abc", out)
        code, out, err = await self.admin("reveal", "/v0/management/codex-api-key")
        self.assertEqual(code, 0, err)
        self.assertIn(SECRET_KEY, out)
        self.assertIn("credential", err)
        code, out, err = await self.admin("patch", "/v8/management/config/routing", stdin='{"x":1}')
        self.assertEqual(code, 0, err)


class ProofFixtureTests(unittest.TestCase):
    def test_the_proof_writes_its_enrollment_as_the_hub_user_through_no_planted_name(self):
        # C21: the proof ran as root and wrote a fixed name in the folder the hub's user holds; a link planted
        # there would have redirected root's write.
        import door_proof
        work = tempfile.mkdtemp(prefix="proof-fixture-")
        try:
            data = os.path.join(work, "central")
            os.makedirs(data, 0o700)
            elsewhere = os.path.join(work, "elsewhere")
            os.symlink(elsewhere, os.path.join(data, "outside.json.tmp"))
            os.symlink(elsewhere + "-2", os.path.join(data, "outside.json"))
            proof = door_proof.Proof.__new__(door_proof.Proof)
            proof.data, proof.hub_uid, proof.hub_gid = data, os.getuid(), os.getgid()
            proof.enroll("responses")
            self.assertFalse(os.path.lexists(elsewhere))
            self.assertFalse(os.path.lexists(elsewhere + "-2"))
            self.assertTrue(os.path.islink(os.path.join(data, "outside.json.tmp")))
            self.assertEqual(hubadmin.hubconfig.read_record(data)["shape"], "responses")
        finally:
            shutil.rmtree(work, ignore_errors=True)


def yaml_text(doc):
    return hubadmin.hubconfig.yaml.safe_dump(doc, sort_keys=False)


if __name__ == "__main__":
    unittest.main(verbosity=2)
