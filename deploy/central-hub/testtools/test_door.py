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
import json
import os
import re
import shutil
import sys
import tempfile
import unittest

from aiohttp import ClientSession, web
from aiohttp.test_utils import TestServer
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
                            "keys": [{"api-key": SECRET_KEY}]}]},
}
# One RSA key for every door in this run: a 3072-bit key per case is slow.
RSA_KEY = rsa.generate_private_key(public_exponent=65537, key_size=3072)
rsa.generate_private_key = lambda **_: RSA_KEY
# The enrollment's host check resolves names; these tests use names that never resolve.
door.public_only = lambda host: host.endswith(".invalid") and not host.startswith("private.")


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


class DoorCase(unittest.IsolatedAsyncioTestCase):
    record = True

    async def asyncSetUp(self):
        self.data = tempfile.mkdtemp(prefix="door-test-")
        os.chmod(self.data, 0o700)
        with open(os.path.join(self.data, "config.yaml"), "w") as handle:
            json.dump(CONFIG, handle)
        if self.record:
            path = os.path.join(self.data, "outside.json")
            with open(path, "w") as handle:
                json.dump({"shape": "responses", "base-url": SECRET_BASE, "api-key": SECRET_KEY}, handle)
            os.chmod(path, 0o600)
        self.hub = FakeHub()
        hub_app = web.Application()
        hub_app.router.add_route("*", "/{path:.*}", self.hub.handle)
        self.hub_server = TestServer(hub_app, host="127.0.0.1")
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
        self.door_server = TestServer(app, host="127.0.0.1")
        await self.door_server.start_server()
        self.base = "http://127.0.0.1:%d" % self.door_server.port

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
        chunk = b'data: {"object":"chat.completion.chunk","choices":[]}\n\n'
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

    async def page_key(self):
        async with self.session.get(self.base + "/enter") as resp:
            self.assertEqual(resp.status, 200)
            self.assertIn("nonce-", resp.headers.get("Content-Security-Policy", ""))
            self.assertEqual(resp.headers.get("Referrer-Policy"), "no-referrer")
            page = await resp.text()
        return serialization.load_der_public_key(base64.b64decode(re.search(r"atob\('([^']+)'\)", page).group(1)))

    async def save(self, proof, base, key, shape, origin=PUBLIC, pub=None):
        pub = pub or await self.page_key()
        self.pub = pub
        aes, iv = os.urandom(32), os.urandom(12)
        payload = AESGCM(aes).encrypt(iv, json.dumps({"base": base, "key": key, "shape": shape}).encode(), None)
        wrapped = pub.encrypt(aes, padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(),
                                                label=None))
        b64 = lambda b: base64.b64encode(b).decode()  # noqa: E731
        headers = {"Authorization": "Bearer " + proof, "Content-Type": "application/json"}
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


if __name__ == "__main__":
    unittest.main(verbosity=2)
