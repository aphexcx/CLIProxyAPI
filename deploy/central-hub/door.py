#!/usr/bin/env python3
"""The central hub's door: the one public listener (see README.md, "The door").

The hub listens on loopback only. The door passes to it only streamed POSTs
to the routes CENTRAL_HUB_DOOR_ROUTES names, for the models it names, with a
client key that carries a label and a cap on every group it may use. It
builds the hub request's headers itself, rebuilds every event of the answer,
and ends an answer whose stream carries an error, a name its data does not
bear out, the outside endpoint's address or key, or no terminal event with
one fixed error event. It never passes a management path, a sign-in callback
or any other route. It also serves the one-time enrollment page (/enter)
while an invitation is open (hubadmin.py invite), and runs the egress guard
on loopback: the outside group's proxy, through which every connection the
hub makes for it is held to the enrollment's public-address rule.

Every request writes one access line to <data dir>/door-access.log (0600,
rotated at 5 MB): the time, a route word, the key's label, the door's status,
the hub's status, bytes, milliseconds and two fixed words (why, end). It never
holds a key, a header, a body, an address or the raw path.
"""

import asyncio
import base64
import ipaddress
import json
import logging
import os
import re
import socket
import sys
import threading
import time
from urllib.parse import urlsplit

from aiohttp import ClientError, ClientSession, ClientTimeout, web
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import padding, rsa
from cryptography.hazmat.primitives.ciphers.aead import AESGCM

# python3 -I puts no script directory on the path: this folder's modules are named here.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import hubadmin  # noqa: E402
import hubconfig  # noqa: E402

HERE = os.path.dirname(os.path.abspath(__file__))
# The hub's own terminal sets (sdk/api/handlers/openai/openai_responses_handlers.go).
ERROR_EVENTS = ("error", "response.failed", "response.error")
RESPONSES_EVENT = re.compile(r"response\.[a-z0-9_.]{1,80}")
# The Messages stream's documented events, but for its error event: any other name, or data of any other type, on
# /v1/messages ends the answer (an off-spec error such as overloaded_error never passes as a clean event).
MESSAGES_EVENTS = ("message_start", "content_block_start", "content_block_delta", "content_block_stop",
                   "message_delta", "message_stop", "ping")
NAME = re.compile(r"[a-z][a-z0-9_.]{0,80}")
# Each outside format's own route. A request for an outside model passes only on
# it: the hub then relays the outside endpoint's stream without translating it,
# so every event the endpoint sends reaches this door's end-of-stream check (a
# translation can turn an error event the endpoint sends into a clean end).
NATIVE_ROUTE = {"responses": "/v1/responses", "chat": "/v1/chat/completions", "messages": "/v1/messages"}
# The same, by the provider each format is written in (hubconfig.SHAPES).
PROVIDER_ROUTE = {shape["provider"]: NATIVE_ROUTE[name] for name, shape in hubconfig.SHAPES.items()}
# What ends an answer cleanly on each route.
COMPLETE = {
    "/v1/responses": ("response.completed", "response.incomplete", "response.done"),
    "/v1/chat/completions": (),
    "/v1/messages": ("message_stop",),
}
FIXED_ERROR = b'event: error\ndata: {"type":"error","message":"Inference unavailable"}\n\n'
FIXED_ERROR_MESSAGES = (b'event: error\ndata: {"type":"error","error":{"type":"api_error",'
                        b'"message":"Inference unavailable"}}\n\n')
MAX_LINE = 16 * 1024 * 1024
MAX_BODY = 32 * 1024 * 1024
CAP = re.compile(rb"monthly cap reached; resets at (\d{4}-\d\d-\d\dT\d\d:\d\d:\d\dZ)")
LABEL = re.compile(r"[a-z][a-z0-9-]{0,60}")
# The access line's words: a refusal's class as the hub passed it on, the end of a stream, or the door's own.
REASONS = ("model_cooldown", "usage_limit_reached", "usage_not_included", "rate_limit_exceeded", "rate_limit_error",
           "insufficient_quota", "quota_exceeded", "server_is_overloaded", "overloaded_error", "slow_down",
           "context_length_exceeded", "auth_unavailable", "auth_not_found", "model_not_found", "invalid_api_key",
           "invalid_request_error", "server_error", "api_error")
ENDS = ("completed", "cut", "shape", "event", "error-event", "error", "private", "client-gone")
ENTER_WORDS = ("route-format", "no-invitation", "origin", "expired", "address", "key", "format", "refused-host", "not-public",
               "not-ready", "busy", "enrolled", "saved-live", "saved-pending", "undecryptable", "granted")
WORDS = frozenset(REASONS + ENDS + ENTER_WORDS + ("cap", "other", "key-unknown", "key-policy", "model", "body", "logs"))
LOG_ROTATE = 5_000_000
INVITE_PROOF = re.compile(r"[A-Za-z0-9_-]{43}")
# SSE's three line ends.
LINE_END = re.compile(rb"\r\n|\r|\n")
# The door's own server: a box that leaves cancels its handler, whose call to the hub then closes, so the hub
# cancels the endpoint's call (no timeout needed, none set).
SERVER_OPTIONS = {"handler_cancellation": True}
# The egress guard: the one request it takes, and the one port it connects to.
CONNECT = re.compile(rb"CONNECT ([A-Za-z0-9.-]{1,253}):([0-9]{1,5}) HTTP/1\.[01]")
HTTPS_PORT = 443
# The NAT64 prefixes (well-known and local-use) and IPv4-translated IPv6: never a public address of their own.
NOT_PUBLIC_V6 = tuple(ipaddress.ip_network(n) for n in ("64:ff9b::/96", "64:ff9b:1::/48", "::ffff:0:0:0/96"))


def fail(status, message="Request refused", headers=None):
    return web.json_response({"error": {"message": message}}, status=status, headers=headers)


class Refused(Exception):
    def __init__(self, word):
        super().__init__(word)
        self.word = word


class Settings:
    """What the door reads at its start. Tests build it directly."""

    def __init__(self, env):
        self.env = env
        self.data_dir = env.get("CENTRAL_HUB_DATA_DIR", "/data")
        self.template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", HERE)
        self.hub = env.get("CENTRAL_HUB_HUB_URL", "http://127.0.0.1:8317").rstrip("/")
        self.routes = hubconfig.door_routes(env)
        self.prefix = hubconfig.prefix_setting(env)
        public = env.get("CENTRAL_HUB_PUBLIC_URL", "").strip().rstrip("/")
        parts = urlsplit(public) if public else None
        if parts and (parts.scheme not in ("https", "http") or not parts.hostname or parts.path or parts.query):
            raise hubconfig.Refused("CENTRAL_HUB_PUBLIC_URL is not an origin (scheme and host only)")
        self.public = public
        refused = [d for d in env.get("CENTRAL_HUB_ENROLL_REFUSED_DOMAINS", "").split(",") if d.strip()]
        refused.append("localhost")
        if parts:
            refused.append(parts.hostname)
        self.refused_domains = refused
        self.config_path = os.path.join(self.data_dir, "config.yaml")
        self.access_log = os.path.join(self.data_dir, "door-access.log")
        self.egress_port = hubconfig.egress_port(env)
        # For the door proof alone (its stand-in endpoint runs on loopback): names the egress guard lets reach a
        # loopback address, still on port 443 only, where nothing of this machine listens.
        self.egress_loopback_hosts = frozenset(
            h.strip().lower() for h in env.get("CENTRAL_HUB_EGRESS_LOOPBACK_HOSTS", "").split(",") if h.strip())


class Cached:
    """A file read again only when its identity, size or time changes. get() may wait on the file's lock: call it
    off the event loop (asyncio.to_thread)."""

    def __init__(self, path, load):
        self.path, self.load, self.stamp, self.value = path, load, None, None
        self.guard = threading.Lock()

    def get(self):
        with self.guard:
            try:
                info = os.stat(self.path)
                stamp = (info.st_ino, info.st_size, info.st_mtime_ns)
            except FileNotFoundError:
                stamp = None
            if stamp != self.stamp or self.value is None:
                self.value = self.load(self.path) if stamp else self.load(None)
                self.stamp = stamp
            return self.value


def load_hub_config(path):
    """The hub's saved config, read under the hub's own file lock (never half of an in-place write) and parsed as
    the hub parses it (a key named twice is refused, never read as its last spelling)."""
    if path is None:
        return {}
    try:
        text = hubconfig.read_shared(path)
    except FileNotFoundError:
        return {}
    return hubconfig.parse(text, "the hub's saved config")


def admit(doc, token):
    """The key's label, or (None, status, word): only a listed key with a label and a cap on each of its groups passes."""
    access = doc.get("access") if isinstance(doc.get("access"), dict) else {}
    keys = [k for k in (access.get("api-keys") or []) if isinstance(k, str)]
    policies = access.get("api-key-policies") if isinstance(access.get("api-key-policies"), dict) else {}
    if not token or token not in keys or token not in policies:
        return None, 401, "key-unknown"
    policy = policies[token] if isinstance(policies[token], dict) else {}
    label = policy.get("label")
    groups = policy.get("allowed-groups")
    caps = policy.get("monthly-caps") if isinstance(policy.get("monthly-caps"), dict) else {}
    caps = {str(name).strip().lower(): cap for name, cap in caps.items()}
    if not isinstance(label, str) or not LABEL.fullmatch(label) or not isinstance(groups, list) or not groups:
        return None, 403, "key-policy"
    for group in groups:
        # A cap on every model of the group: one on some models only leaves the others uncapped at the hub.
        if not isinstance(group, str) or not hubconfig.cap_covers_every_model(caps.get(group.strip().lower())):
            return None, 403, "key-policy"
    return label, 200, None


def outside_route(doc, record, env_prefix, target, path):
    """True when target (a name the hub serves) is not an outside model, or is one that may pass on path.

    What is outside is read from the saved config's outside groups (api-keys, the block boot owns), as the hub
    matches names (prefixes in any case), with the environment's prefix added: a changed setting never turns the
    saved group into an ordinary destination. A key's own prefix or model list counts as its group's. A group with
    no model list serves the hub's own catalog for its provider, which the door cannot list: without
    force-model-prefix, every unprefixed name may reach it, so every unprefixed name is an outside model. An outside
    model passes only on the native route of both the enrollment's format and every saved outside group's provider.
    """
    owned = doc.get("api-keys") if isinstance(doc.get("api-keys"), dict) else {}
    prefixes, models, routes, unprefixed, implicit = {env_prefix.lower()}, set(), set(), False, False
    for provider, groups in owned.items():
        for group in groups if isinstance(groups, list) else []:
            if not isinstance(group, dict):
                continue
            routes.add(PROVIDER_ROUTE.get(provider))
            if not group.get("models"):
                implicit = True
            keys = [k for k in (group.get("keys") or []) + (group.get("api-key-entries") or []) if isinstance(k, dict)]
            for entry in [group] + keys:
                prefix = entry.get("prefix")
                if isinstance(prefix, str) and prefix.strip().strip("/"):
                    prefixes.add(prefix.strip().strip("/").lower())
                elif entry is group:
                    unprefixed = True
                if entry is not group and "models" in entry and not entry["models"]:
                    implicit = True
                for model in entry.get("models") or []:
                    for field in ("name", "alias"):
                        if isinstance(model, dict) and isinstance(model.get(field), str):
                            models.add(model[field].strip().lower())
    head, _, base = target.rpartition("/")
    routing = doc.get("routing") if isinstance(doc.get("routing"), dict) else {}
    forced = routing.get("force-model-prefix") is True
    if head:
        outside = head.lower() in prefixes
    elif implicit and (unprefixed or not forced):
        outside = True
    else:
        # Unprefixed names reach a prefixed group only without force-model-prefix.
        outside = base.lower() in models and (unprefixed or not forced)
    if not outside:
        return True
    return record is not None and NATIVE_ROUTE[record["shape"]] == path and routes <= {path}


def private_strings(doc, record):
    """The outside endpoints' hosts and keys: none of them may leave in an answer. An address stands as its host
    (the address cannot leave without it); only an address with no host to read stands whole. Its scheme is no part
    of it: an answer that ends "https" or "HTTP" never looks like the start of one."""
    lowered, exact = set(), set()

    def add_base(base):
        if isinstance(base, str) and base.strip():
            try:
                host = urlsplit(base.strip()).hostname
            except ValueError:
                host = None
            text = (host.lower().rstrip(".") if host else "") or base.strip().rstrip("/").lower()
            if text:
                lowered.add(text)

    def add_key(key):
        if isinstance(key, str) and len(key.strip()) >= 8:
            exact.add(key.strip())

    owned = doc.get("api-keys") if isinstance(doc.get("api-keys"), dict) else {}
    for groups in owned.values():
        for group in groups if isinstance(groups, list) else []:
            if not isinstance(group, dict):
                continue
            add_base(group.get("base-url"))
            for entry in (group.get("keys") or []) + (group.get("api-key-entries") or []):
                if isinstance(entry, dict):
                    add_key(entry.get("api-key"))
            add_key(group.get("api-key"))
    if record:
        add_base(record.get("base-url"))
        add_key(record.get("api-key"))
    return tuple(sorted(lowered)), tuple(sorted(exact))


def holds_private(text, private):
    lowered, exact = private
    low = text.lower()
    return any(s in low for s in lowered) or any(s in text for s in exact)


def check(data, private):
    """False when the data carries an error or a private string, at any depth.

    An error is any error member that is not null (an empty object or string included), an error type, a failed
    or error status, or an error finish reason.
    """
    if isinstance(data, dict):
        if data.get("error") is not None or data.get("type") in ("error", "response.failed", "response.error") \
                or data.get("status") in ("failed", "error") or data.get("finish_reason") == "error":
            return False
        return all(check(k, private) and check(v, private) for k, v in data.items())
    if isinstance(data, list):
        return all(check(v, private) for v in data)
    return not isinstance(data, str) or not holds_private(data, private)


def reason(data, depth=0):
    """The first word of REASONS named by a code, type or status field, else None. No other text leaves."""
    if depth > 5:
        return None
    if isinstance(data, dict):
        for k in ("code", "type", "status"):
            if isinstance(data.get(k), str) and data.get(k) in REASONS:
                return data[k]
        data = list(data.values())
    if isinstance(data, list):
        for v in data[:50]:
            word = reason(v, depth + 1)
            if word:
                return word
    return None


def classify(body):
    """A fixed word for a refusal of the hub: cap, one of REASONS, or other."""
    if CAP.search(body):
        return "cap"
    try:
        return reason(json.loads(body)) or "other"
    except ValueError:
        return "other"


class Lines:
    """Splits the hub's stream into lines at SSE's line ends (CR LF, LF or a bare CR; a CR LF may come in two
    reads), each at most MAX_LINE bytes. A line comes without its end."""

    def __init__(self):
        self.parts, self.size, self.cr = [], 0, False

    def feed(self, chunk):
        out, start = [], 0
        if self.cr and chunk[:1] == b"\n":
            start = 1  # the LF of a CR LF whose CR ended the last read
        self.cr = False
        while True:
            match = LINE_END.search(chunk, start)
            if not match:
                break
            self.parts.append(chunk[start:match.start()])
            out.append(b"".join(self.parts))
            self.parts, self.size, start = [], 0, match.end()
            self.cr = match.group() == b"\r" and start == len(chunk)
        rest = chunk[start:]
        if rest:
            self.parts.append(rest)
            self.size += len(rest)
            if self.size > MAX_LINE:
                raise Refused("shape")
        if any(len(line) > MAX_LINE for line in out):
            raise Refused("shape")
        return out

    def close(self):
        rest = b"".join(self.parts)
        self.parts, self.size = [], 0
        return [rest] if rest else []


# ---- the channels a box's client joins text in (Relay.watch) -----------------------------------
# A channel is (scope, field): the scope is the event's own position (a Messages block's index; a Responses item's
# output index, or its id, then a part's content or summary index; a Chat choice's index), and the field is the
# member a client joins in it. A delta extends a channel; a start member (a block, part or item as it is added)
# begins one; an end (a block's stop, a done event, a choice's finish reason) retires every channel of its scope.
MESSAGES_STARTS = ("text", "thinking", "signature")
# Each Responses delta event's field, as the part or item it extends names it; any other delta is a field of its own.
RESPONSES_FIELDS = {
    "response.output_text.delta": "text", "response.refusal.delta": "refusal",
    "response.reasoning_text.delta": "text", "response.reasoning_summary_text.delta": "text",
    "response.function_call_arguments.delta": "arguments", "response.mcp_call_arguments.delta": "arguments",
    "response.custom_tool_call_input.delta": "input", "response.code_interpreter_call_code.delta": "code",
}
RESPONSES_STARTS = tuple(sorted(set(RESPONSES_FIELDS.values())))
# Chat members a client copies rather than joins (the generic accumulators join every other string of a delta).
CHAT_COPIED = ("role", "type")
# What each channel costs of the bound on what the door keeps across channels, beside the text it keeps.
CHANNEL_COST = 64


def position(value):
    """An index as a client uses it (a whole number, or digits), else None: one key for every unreadable index."""
    if isinstance(value, bool):
        return None
    if isinstance(value, int):
        return value
    if isinstance(value, float) and value.is_integer():
        return int(value)
    if isinstance(value, str) and value.strip().isdigit():
        return int(value)
    return None


def members(scope, node, fields):
    """((scope, field), text, True) for each start member of node a delta may extend."""
    if isinstance(node, dict):
        for field in fields:
            if isinstance(node.get(field), str):
                yield (scope, field), node[field], True


def strings(node, path=()):
    """(path, text) for each string under node; a list's member stands at its own "index" (never at its list
    position), and one without an index at None."""
    if isinstance(node, dict):
        for key, value in node.items():
            yield from strings(value, path + (key,))
    elif isinstance(node, list):
        for value in node:
            yield from strings(value, path + (position(value.get("index")) if isinstance(value, dict) else None,))
    elif isinstance(node, str):
        yield path, node


def response_bases(obj):
    """A Responses event's item scopes: its output index, and its item's id when it names one."""
    bases = [("o", position(obj.get("output_index")))]
    item = obj.get("item_id")
    if not isinstance(item, str) and isinstance(obj.get("item"), dict):
        item = obj["item"].get("id")
    if isinstance(item, str) and item:
        bases.append(("i", item))
    return bases


def response_part(obj):
    """A Responses event's part within its item: a content or a summary index, or none."""
    if "content_index" in obj:
        return ("c", position(obj["content_index"]))
    if "summary_index" in obj:
        return ("s", position(obj["summary_index"]))
    return ()


def item_texts(bases, item):
    """The start members of a Responses item as it is added, and of each part it already holds."""
    if not isinstance(item, dict):
        return
    for base in bases:
        yield from members(base, item, RESPONSES_STARTS)
        for name, letter in (("content", "c"), ("summary", "s")):
            parts = item.get(name)
            for i, part in enumerate(parts if isinstance(parts, list) else []):
                yield from members(base + (letter, i), part, RESPONSES_STARTS)


def messages_texts(kind, obj):
    if kind == "message_start":
        message = obj.get("message") if isinstance(obj.get("message"), dict) else {}
        blocks = message.get("content")
        for i, block in enumerate(blocks if isinstance(blocks, list) else []):
            yield from members(("b", i), block, MESSAGES_STARTS)
    elif kind == "content_block_start":
        yield from members(("b", position(obj.get("index"))), obj.get("content_block"), MESSAGES_STARTS)
    elif kind == "content_block_delta" and isinstance(obj.get("delta"), dict):
        for field, text in obj["delta"].items():
            if field != "type" and isinstance(text, str):
                yield (("b", position(obj.get("index"))), field), text, False


def responses_texts(kind, obj):
    if kind in ("response.created", "response.in_progress"):
        response = obj.get("response") if isinstance(obj.get("response"), dict) else {}
        items = response.get("output")
        for i, item in enumerate(items if isinstance(items, list) else []):
            ids = [("i", item["id"])] if isinstance(item, dict) and isinstance(item.get("id"), str) else []
            yield from item_texts([("o", i)] + ids, item)
    elif kind == "response.output_item.added":
        yield from item_texts(response_bases(obj), obj.get("item"))
    elif kind in ("response.content_part.added", "response.reasoning_summary_part.added"):
        for base in response_bases(obj):
            yield from members(base + response_part(obj), obj.get("part"), RESPONSES_STARTS)
    elif isinstance(kind, str) and kind.endswith(".delta"):
        for base in response_bases(obj):
            scope = base + response_part(obj)
            if isinstance(obj.get("delta"), str):
                yield (scope, RESPONSES_FIELDS.get(kind, kind)), obj["delta"], False
            else:
                for path, text in strings(obj.get("delta")):
                    yield (scope, (kind,) + path), text, False


def chat_texts(obj):
    for choice in obj.get("choices") if isinstance(obj.get("choices"), list) else []:
        if isinstance(choice, dict):
            for path, text in strings(choice.get("delta")):
                if not path or path[-1] not in CHAT_COPIED:
                    yield (("c", position(choice.get("index"))), path), text, False


def ends(route, kind, obj):
    """The scopes this event ends: a Messages block's stop, a Responses done event (its part, or its whole item), a
    Chat choice's finish reason."""
    if route == "/v1/messages":
        if kind == "content_block_stop":
            yield ("b", position(obj.get("index")))
    elif route == "/v1/responses":
        if isinstance(kind, str) and kind.endswith(".done"):
            for base in response_bases(obj):
                yield base + response_part(obj)
    else:
        for choice in obj.get("choices") if isinstance(obj.get("choices"), list) else []:
            if isinstance(choice, dict) and choice.get("finish_reason") not in (None, ""):
                yield ("c", position(choice.get("index")))


def begins(text, secret):
    """True when text ends with the start of secret: at least min(4, half of it) characters, short of all of it."""
    least = min(4, max(1, len(secret) // 2))
    i = text.find(secret[0], max(0, len(text) - len(secret) + 1))
    while 0 <= i <= len(text) - least:
        if secret.startswith(text[i:]):
            return True
        i = text.find(secret[0], i + 1)
    return False


class Relay:
    """One answer stream, read one complete event at a time: every line up to the empty line that ends it is
    checked before any of it is forwarded, so a name or a field that comes last still counts. Each event is
    rebuilt; an error event, a name the data does not bear out (or, on /v1/messages, one the Messages stream does
    not document), an error in the data (check), a private string, a [DONE] anywhere but on Chat (where it must
    follow a finish reason), or an end with no terminal event ends the answer with the one fixed error event
    (cp-tbnf F2(a)).

    A private string can come in pieces for the box to join. The door follows the text the way a client joins it,
    by channel (each event's own position and the member joined there; see "the channels" above), from a block's,
    part's or item's start member to its last delta. An open channel whose text ends with the start of a private
    string holds back that event and every one after it, until the next piece shows it is not one (they pass
    together) or is (the answer ends, and none of them passes). A channel that has ended (its block's stop, its
    done event, its choice's finish reason) never holds anything back. What the door keeps across channels is
    bounded: past MAX_LINE (each channel counted at CHANNEL_COST beside its text), the answer ends."""

    def __init__(self, route, private):
        self.route, self.private = route, private
        self.names, self.data, self.size, self.done, self.finished = [], [], 0, False, False
        # channel -> the last self.keep characters of its joined text: the open ones, and the ones that have ended.
        self.open, self.ended, self.kept, self.held, self.held_size = {}, {}, 0, [], 0
        self.keep = max((len(s) for group in private for s in group), default=1) - 1

    def feed(self, line):
        """Take one line (its end removed); return what may be forwarded now (b"" while an event is open or held)."""
        if line == b"":
            return self.dispatch()
        self.size += len(line)
        if self.size > MAX_LINE:
            raise Refused("shape")
        if line.startswith(b"event:"):
            try:
                self.names.append(line[6:].strip().decode("ascii"))
            except UnicodeDecodeError:
                raise Refused("event")
        elif line.startswith(b"data:"):
            self.data.append(line[5:].strip())
        # Comments, keep-alives, id and retry, and lines of spaces: nothing passes.
        return b""

    def dispatch(self):
        """Check the event read so far as a whole; return what may be forwarded now."""
        block, obj = self.rebuild()
        if not block:
            return b""
        if obj is not None and any(self.private):
            # With no private string there is nothing a channel could join into: nothing to follow.
            self.watch(obj)
        self.held.append(block)
        self.held_size += len(block)
        if self.pending():
            if self.held_size > MAX_LINE:
                raise Refused("shape")
            return b""
        out, self.held, self.held_size = b"".join(self.held), [], 0
        return out

    def rebuild(self):
        """The event read so far, checked and rebuilt, with its data (None for [DONE]); (b"", None) for none."""
        names, data = self.names, self.data
        self.names, self.data, self.size = [], [], 0
        if any(name in ERROR_EVENTS for name in names):
            raise Refused("error-event")
        if len(names) > 1 or (names and not NAME.fullmatch(names[0])):
            raise Refused("event")
        name = names[0] if names else None
        if self.route == "/v1/messages" and name is not None and name not in MESSAGES_EVENTS:
            raise Refused("event")
        if not data:
            return b"", None
        item = b"\n".join(data)
        if item == b"[DONE]":
            # Chat's terminal alone, and only after a finish reason: the hub writes [DONE] itself when the
            # endpoint's stream ends without one, cut or not.
            if name is not None or self.route != "/v1/chat/completions":
                raise Refused("event")
            if not self.finished:
                raise Refused("cut")
            self.done = True
            return b"data: [DONE]\n\n", None
        try:
            obj = json.loads(item)
        except ValueError:
            raise Refused("shape")
        if not isinstance(obj, dict):
            raise Refused("shape")
        if not check(obj, self.private):
            raise Refused(reason(obj) or ("error" if not check(obj, ((), ())) else "private"))
        kind = obj.get("type")
        if name is not None and kind != name:
            raise Refused("event")
        if self.route == "/v1/messages" and kind not in MESSAGES_EVENTS:
            raise Refused("event")
        if self.route == "/v1/chat/completions":
            for choice in obj.get("choices") if isinstance(obj.get("choices"), list) else []:
                if isinstance(choice, dict) and choice.get("finish_reason") not in (None, ""):
                    self.finished = True
        prefix = b""
        if self.route == "/v1/messages" or (self.route == "/v1/responses" and isinstance(kind, str)
                                            and RESPONSES_EVENT.fullmatch(kind)):
            if kind in COMPLETE[self.route]:
                self.done = True
            prefix = b"event: " + kind.encode() + b"\n"
        return prefix + b"data: " + json.dumps(obj, separators=(",", ":")).encode() + b"\n\n", obj

    def watch(self, obj):
        """Follow the text of each channel this event extends, then retire the channels it ends."""
        kind = obj.get("type") if isinstance(obj.get("type"), str) else None
        if self.route == "/v1/messages":
            texts = messages_texts(kind, obj)
        elif self.route == "/v1/responses":
            texts = responses_texts(kind, obj)
        else:
            texts = chat_texts(obj)
        for channel, text, start in texts:
            self.join(channel, text, start)
        for scope in ends(self.route, kind, obj):
            self.retire(scope)

    def join(self, key, text, start):
        """Join text to its channel; refuse when the pieces join into a private string."""
        if not text:
            return
        channels = self.ended if key in self.ended else self.open
        if key not in channels:
            channels[key] = ""
            self.kept += CHANNEL_COST
        elif start and channels[key]:
            # A second start of text already begun: one client joins what follows to the old text, another to the
            # new. No stream the formats document does this.
            raise Refused("event")
        joined = channels[key] + text
        if holds_private(joined, self.private):
            raise Refused("private")
        tail = joined[-self.keep:] if self.keep > 0 else ""
        self.kept += len(tail) - len(channels[key])
        channels[key] = tail
        if self.kept > MAX_LINE:
            raise Refused("shape")

    def retire(self, scope):
        """The channels of scope have ended; they never hold anything back again. The last check of their text is
        the end event's own (a done event carries the joined text, and check reads it whole). Their text is still
        followed: a piece joined to it after its end that completes a private string is still refused."""
        for key in [k for k in self.open if k[0][:len(scope)] == scope]:
            self.ended[key] = self.open.pop(key)

    def pending(self):
        """True while an open channel's text ends with the start of a private string."""
        lowered, exact = self.private
        for tail in self.open.values():
            low = tail.lower()
            if any(begins(low, s) for s in lowered) or any(begins(tail, s) for s in exact):
                return True
        return False

    def end(self):
        """The stream has ended: an event it left without its empty line is complete now. Return what is left to
        forward (held events included), or refuse an answer with no terminal event."""
        block = self.dispatch()
        if not self.done:
            raise Refused("cut")
        rest, self.held, self.held_size = b"".join(self.held), [], 0
        return block + rest


async def head(stream, limit=65536):
    data = b""
    while len(data) < limit:
        part = await stream.read(limit - len(data))
        if not part:
            break
        data += part
    return data


class Door:
    def __init__(self, settings):
        self.s = settings
        self.config = Cached(settings.config_path, load_hub_config)
        self.record = Cached(hubconfig.record_path(settings.data_dir), self._load_record)
        self.private_key = rsa.generate_private_key(public_exponent=65537, key_size=3072)
        self.public_key = base64.b64encode(self.private_key.public_key().public_bytes(
            serialization.Encoding.DER, serialization.PublicFormat.SubjectPublicKeyInfo)).decode()

    def _load_record(self, path):
        if path is None:
            return None
        try:
            return hubconfig.read_record(self.s.data_dir)
        except hubconfig.Refused:
            return None

    # ---- the model routes ---------------------------------------------------

    async def proxy(self, r, path, note):
        route = self.s.routes[path]
        token = r.headers.get("Authorization", "")
        token = token[7:] if token.startswith("Bearer ") else ""
        doc = await asyncio.to_thread(self.config.get)
        label, status, word = admit(doc, token)
        note["label"] = label
        if label is None:
            note["why"] = word
            return fail(status)
        if not hubconfig.logs_off(doc):
            # A management change can turn the hub's logs on while it runs: then nothing passes to it.
            note["why"] = "logs"
            return fail(503, "Inference unavailable")
        try:
            body = json.loads(await r.read())
        except (ValueError, UnicodeDecodeError):
            note["why"] = "body"
            return fail(400)
        if not isinstance(body, dict) or body.get("stream") is not True:
            note["why"] = "body"
            return fail(400, "Streamed requests only")
        model = body.get("model")
        if not isinstance(model, str) or model not in route["models"]:
            note["why"] = "model"
            return fail(400, "Model not served")
        body["model"] = route["models"][model]
        record = await asyncio.to_thread(self.record.get)
        if not outside_route(doc, record, self.s.prefix, body["model"], path):
            note["why"] = "route-format"
            return fail(400, "Model not served on this route")
        private = private_strings(doc, record)
        headers = {"Authorization": "Bearer " + token, "Content-Type": "application/json",
                   "Accept": "text/event-stream"}
        for name in route["headers"]:
            value = r.headers.get(name)
            if value is not None and value.isprintable() and len(value) <= 4096:
                headers[name] = value
        timeout = ClientTimeout(total=None, sock_connect=10, sock_read=None)
        async with ClientSession(timeout=timeout, auto_decompress=True) as session:
            async with session.post(self.s.hub + path, data=json.dumps(body).encode(), headers=headers,
                                    allow_redirects=False) as upstream:
                note["hub"] = upstream.status
                if upstream.status != 200 or upstream.content_type != "text/event-stream":
                    text = await head(upstream.content)
                    note["why"] = classify(text)
                    match = CAP.search(text)
                    after = upstream.headers.get("Retry-After", "")
                    if upstream.status == 429 and match and re.fullmatch("[0-9]{1,8}", after):
                        return fail(429, "monthly cap reached; resets at " + match[1].decode(), {"Retry-After": after})
                    return fail(upstream.status if 400 <= upstream.status <= 599 else 502, "Inference unavailable")
                out = web.StreamResponse(headers={"Content-Type": "text/event-stream",
                                                  "Cache-Control": "no-store, no-transform"})
                relay, lines = Relay(path, private), Lines()

                async def send(block):
                    try:
                        if not out.prepared:
                            await out.prepare(r)
                        await out.write(block)
                    except Exception:
                        raise Refused("client-gone")
                    note["bytes"] += len(block)

                try:
                    async for chunk in upstream.content.iter_any():
                        for line in lines.feed(chunk):
                            block = relay.feed(line)
                            if block:
                                await send(block)
                    for line in lines.close():
                        block = relay.feed(line)
                        if block:
                            await send(block)
                    block = relay.end()
                    if block:
                        await send(block)
                    note["end"] = "completed"
                except asyncio.CancelledError:
                    # The server cancels the handler when the caller goes away.
                    note["end"] = "client-gone"
                    raise
                except Exception as err:
                    word = err.word if isinstance(err, Refused) else \
                        "cut" if isinstance(err, (ClientError, asyncio.TimeoutError)) else "shape"
                    note["end"] = word
                    if word == "client-gone":
                        return out
                    if not out.prepared:
                        return fail(502, "Inference unavailable")
                    try:
                        await send(FIXED_ERROR_MESSAGES if path == "/v1/messages" else FIXED_ERROR)
                    except Refused:
                        pass  # the caller left; the line keeps the first cause
                return out

    async def healthz(self, r, note):
        timeout = ClientTimeout(total=None, sock_connect=2, sock_read=None)
        try:
            async with ClientSession(timeout=timeout) as session:
                async with session.get(self.s.hub + "/healthz", allow_redirects=False) as upstream:
                    note["hub"] = upstream.status
                    if upstream.status == 200:
                        return web.json_response({"status": "ok"})
        except (ClientError, asyncio.TimeoutError, OSError):
            pass
        return web.json_response({"status": "unavailable"}, status=503)

    # ---- the one-time enrollment -------------------------------------------------

    def invitation_open(self):
        return bool(self.s.public) and hubadmin.invitation_open(self.s.data_dir)

    async def enter_page(self, r, note):
        if not self.invitation_open():
            note["why"] = "no-invitation"
            return fail(410)
        nonce = base64.urlsafe_b64encode(os.urandom(18)).decode().rstrip("=")
        with open(os.path.join(self.s.template_dir, "enter.html"), encoding="utf-8") as handle:
            page = handle.read().replace("@@PUB@@", self.public_key).replace("@@NONCE@@", nonce)
        csp = ("default-src 'none'; script-src 'nonce-%s'; style-src 'nonce-%s'; connect-src 'self'; "
               "form-action 'none'; frame-ancestors 'none'; base-uri 'none'" % (nonce, nonce))
        return web.Response(text=page, content_type="text/html", headers={
            "Cache-Control": "private, no-store", "Referrer-Policy": "no-referrer",
            "X-Content-Type-Options": "nosniff", "Content-Security-Policy": csp})

    async def enter_save(self, r, note):
        """Save the enrollment once. Outcomes: refused (nothing saved, the link stays open until it expires),
        saved and live, or saved while the hub has not taken it up yet."""
        if not self.invitation_open():
            note["why"] = "no-invitation"
            return fail(410)
        if r.headers.get("Origin") != self.s.public or r.content_type != "application/json":
            note["why"] = "origin"
            return fail(403)
        if not r.content_length or r.content_length > 16000:
            note["why"] = "body"
            return fail(400)
        proof = r.headers.get("Authorization", "")
        proof = proof[7:] if proof.startswith("Bearer ") else ""
        if not INVITE_PROOF.fullmatch(proof) or not hubadmin.invitation_valid(self.s.data_dir, proof):
            note["why"] = "expired"
            return fail(410)
        try:
            body = await r.json()
            decode = lambda name: base64.b64decode(body[name], validate=True)  # noqa: E731
            key = self.private_key.decrypt(decode("wrapped"), padding.OAEP(
                mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(), label=None))
            data = json.loads(AESGCM(key).decrypt(decode("iv"), decode("payload"), None))
            record = {"shape": data["shape"], "base-url": data["base"], "api-key": data["key"]}
        except Exception:
            note["why"] = "undecryptable"
            return self.not_saved(400, "format")
        try:
            record = hubconfig.check_record(record)
            # The record must render into this hub's group before it is kept.
            hubconfig.outside_block(self.s.template_dir, self.s.env, record)
        except hubconfig.Invalid as err:
            note["why"] = err.field
            return self.not_saved(400, err.field)
        except (hubconfig.Refused, OSError):
            note["why"] = "not-ready"
            return self.not_saved(503, "not-ready")
        host = urlsplit(record["base-url"]).hostname
        if hubconfig.refused_host(host, self.s.refused_domains):
            note["why"] = "refused-host"
            return self.not_saved(400, "address")
        if not await asyncio.to_thread(public_only, host):
            note["why"] = "not-public"
            return self.not_saved(400, "address")
        try:
            outcome = await asyncio.to_thread(hubadmin.enroll, self.s.env, self.s.data_dir, self.s.template_dir,
                                              proof, record)
        except hubadmin.LockBusy:
            note["why"] = "busy"
            return self.not_saved(503, "busy")
        except hubadmin.Granted:
            # A box key still allows an outside group: the operator revokes it first, and opens a new link.
            note["why"] = "granted"
            return self.not_saved(503, "not-ready")
        except hubadmin.Expired:
            note["why"] = "expired"
            return fail(410)
        except hubadmin.AlreadyEnrolled:
            note["why"] = "enrolled"
            return fail(410)
        note["why"] = "saved-live" if outcome == "live" else "saved-pending"
        self.record.stamp = None
        return web.json_response({"saved": True, "live": outcome == "live", "check": hubconfig.record_check(record)},
                                 headers={"Cache-Control": "no-store"})

    @staticmethod
    def not_saved(status, field):
        return web.json_response({"saved": False, "field": field}, status=status,
                                 headers={"Cache-Control": "no-store"})

    # ---- dispatch -------------------------------------------------------------

    async def route(self, r, note):
        # The path as sent (an encoded spelling of a route is not that route); the query is dropped, as before.
        path = r.raw_path.split("?", 1)[0]
        if path == "/healthz" and r.method == "GET":
            note["route"] = "healthz"
            return await self.healthz(r, note)
        if path == "/enter":
            note["route"] = "enter"
            if r.method == "GET":
                return await self.enter_page(r, note)
            if r.method == "POST":
                return await self.enter_save(r, note)
            return fail(405)
        if r.method == "POST" and path in self.s.routes:
            note["route"] = path
            return await self.proxy(r, path, note)
        return fail(404, "Not found")

    def access(self, note, response, started):
        """One line per request: fixed words, a checked label, numbers and the time; never a key, a header, a
        body, an address or the raw path."""
        try:
            label = note["label"]
            status = getattr(response, "status", None)
            size = note["bytes"]
            if not size and isinstance(getattr(response, "body", None), (bytes, bytearray)):
                size = len(response.body)
            row = {"t": time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime()), "route": note["route"],
                   "label": label if isinstance(label, str) and LABEL.fullmatch(label) else None,
                   "status": status if isinstance(status, int) else None,
                   "hub": note["hub"] if isinstance(note["hub"], int) else None, "bytes": size,
                   "ms": int((time.monotonic() - started) * 1000),
                   "why": note["why"] if note["why"] in WORDS else None,
                   "end": note["end"] if note["end"] in WORDS else None}
            line = (json.dumps(row, separators=(",", ":")) + "\n").encode()
            try:
                if os.lstat(self.s.access_log).st_size > LOG_ROTATE:
                    os.replace(self.s.access_log, self.s.access_log + ".1")
            except FileNotFoundError:
                pass
            fd = os.open(self.s.access_log, os.O_WRONLY | os.O_APPEND | os.O_CREAT | os.O_NOFOLLOW, 0o600)
            try:
                os.write(fd, line)
            finally:
                os.close(fd)
        except Exception:
            pass

    async def handle(self, r):
        started = time.monotonic()
        note = {"route": "other", "label": None, "hub": None, "bytes": 0, "why": None, "end": None}
        response = None
        try:
            response = await self.route(r, note)
        except Exception:
            response = fail(502, "Inference unavailable")
        finally:
            self.access(note, response, started)
        return response


def global_unicast_ip(ip):
    """True when ip is a global unicast address by Python's own tables: global, and none of multicast, reserved,
    unspecified, loopback, link-local or private."""
    return ip.is_global and not (ip.is_multicast or ip.is_reserved or ip.is_unspecified or ip.is_loopback
                                 or ip.is_link_local or ip.is_private)


def global_unicast(address):
    """True when address (numeric, a zone allowed) is a global unicast one, and so is every IPv4 address it embeds.
    The NAT64 prefixes and IPv4-translated IPv6 are refused whole: they reach an IPv4 address of a translator's
    choosing."""
    ip = ipaddress.ip_address(address.split("%", 1)[0])
    if ip.version == 6:
        if any(ip in network for network in NOT_PUBLIC_V6):
            return False
        embedded = [ip.ipv4_mapped, ip.sixtofour] + list(ip.teredo or ())
        if any(v4 is not None and not global_unicast_ip(v4) for v4 in embedded):
            return False
    return global_unicast_ip(ip)


def resolve_public(host):
    """The addresses host resolves to when every one of them is a global unicast one, else None. The enrollment's
    save and the egress guard both judge by it."""
    try:
        infos = socket.getaddrinfo(host, HTTPS_PORT, type=socket.SOCK_STREAM)
        addresses = list(dict.fromkeys(info[4][0] for info in infos))
        if addresses and all(global_unicast(a) for a in addresses):
            return addresses
    except (OSError, UnicodeError, ValueError):
        pass
    return None


def public_only(host):
    """True when every address the host resolves to is a global unicast one."""
    return resolve_public(host) is not None


def resolve_loopback(host):
    """The addresses host resolves to when every one of them is a loopback one, else None."""
    try:
        infos = socket.getaddrinfo(host, HTTPS_PORT, type=socket.SOCK_STREAM)
        addresses = list(dict.fromkeys(info[4][0] for info in infos))
        if addresses and all(ipaddress.ip_address(a.split("%", 1)[0]).is_loopback for a in addresses):
            return addresses
    except (OSError, UnicodeError, ValueError):
        pass
    return None


# ---- the egress guard -----------------------------------------------------------------

async def pipe(reader, writer):
    while True:
        data = await reader.read(65536)
        if not data:
            return
        writer.write(data)
        await writer.drain()


async def start_egress(settings, host="127.0.0.1", port=None):
    """The outside group's proxy (its proxy-url), on loopback: it takes CONNECT to port 443 only, for a name that
    is not refused and resolves to global addresses only, and connects to an address it checked, so a redirect or
    a new DNS answer after the enrollment reaches nothing the enrollment could not. Anything else: 403, and no
    connection. It logs nothing (an address never reaches a log) and sets no timeout."""

    async def handle(reader, writer):
        upstream = None
        try:
            head = await reader.readuntil(b"\r\n\r\n")
            match = CONNECT.fullmatch(head.split(b"\r\n", 1)[0])
            target = match.group(1).decode() if match else ""
            addresses = None
            if match and int(match.group(2)) == HTTPS_PORT and hubconfig.HOSTNAME.fullmatch(target) and \
                    not hubconfig.refused_host(target, settings.refused_domains):
                resolve = resolve_loopback if target.lower() in settings.egress_loopback_hosts else resolve_public
                addresses = await asyncio.to_thread(resolve, target)
            for address in addresses or []:
                try:
                    upstream = await asyncio.open_connection(address, HTTPS_PORT)
                    break
                except OSError:
                    continue
            if upstream is None:
                writer.write(b"HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
                await writer.drain()
                return
            writer.write(b"HTTP/1.1 200 Connection established\r\n\r\n")
            await writer.drain()
            pipes = [asyncio.ensure_future(pipe(reader, upstream[1])), asyncio.ensure_future(pipe(upstream[0], writer))]
            await asyncio.wait(pipes, return_when=asyncio.FIRST_COMPLETED)
            for task in pipes:
                task.cancel()
        except (OSError, asyncio.IncompleteReadError, asyncio.LimitOverrunError, ValueError):
            pass
        finally:
            for side in (writer, upstream[1] if upstream else None):
                if side is not None:
                    side.close()

    return await asyncio.start_server(handle, host, settings.egress_port if port is None else port)


def make_app(settings):
    door = Door(settings)
    app = web.Application(client_max_size=MAX_BODY)
    app["door"] = door
    app.router.add_route("*", "/{path:.*}", door.handle)
    return app


def main(env):
    logging.disable(logging.CRITICAL)
    os.umask(0o077)
    try:
        settings = Settings(env)
        port = hubconfig.door_port(env)
    except hubconfig.Refused as err:
        print("central-hub door: refusing to start: %s" % err, flush=True)
        return 1
    host = env.get("CENTRAL_HUB_DOOR_HOST", "0.0.0.0")
    print("central-hub door: listening on %s:%d, %d route(s); egress guard on 127.0.0.1:%d"
          % (host, port, len(settings.routes), settings.egress_port), flush=True)
    app = make_app(settings)

    async def egress(_app):
        server = await start_egress(settings)
        yield
        server.close()
        await server.wait_closed()

    app.cleanup_ctx.append(egress)
    web.run_app(app, host=host, port=port, access_log=None, print=None, **SERVER_OPTIONS)
    return 0


if __name__ == "__main__":
    sys.exit(main(os.environ))
