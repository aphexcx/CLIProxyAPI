#!/usr/bin/env python3
"""Prepare the central hub's config on the volume before the hub starts.

entrypoint.sh runs this at every boot. It:

1. refuses to go on when anything but <data dir>/config.yaml could configure
   the hub: MANAGEMENT_PASSWORD, a store or control-plane selector in the
   environment, or a <data dir>/.env (the hub loads ./.env at its start); and
   when one of the retired outside secrets is set, or the door's routes
   (CENTRAL_HUB_DOOR_ROUTES) do not pass their check;
2. renders <data dir>/config.yaml from config.template.yaml at the FIRST boot
   only (mode 0600), from CENTRAL_HUB_MANAGEMENT_SECRET, with the outside
   group already in it when the volume holds an enrollment: one write,
   checked in full before it is made, and no previous file;
3. at every later boot, manages the one top-level block it owns, `api-keys`
   (the outside group), from the enrollment on the volume (<data
   dir>/outside.json, written by the door's one-time enrollment page): written
   in the enrollment's shape when it is there, removed when it is not, and
   removed too when the enrollment cannot be applied (the hub never starts on
   a previous outside group). It refuses to start, before it writes anything,
   when `api-keys` holds anything but the one group it writes (one group, one
   key: the prefix alone proves nothing): it may neither remove that nor serve
   it. Every candidate is parsed and checked against the saved file before it
   replaces it (an unchanged one too: a removal the line-based cut cannot make
   never passes for one), and the saved file, without its outside group, is
   kept beside it as config.yaml.prev (never while it still holds the
   management secret unhashed); a previous copy an earlier build left is cut
   free of its outside group at every boot. The outside group calls out
   through the door's egress guard (its proxy-url);
4. refuses to let the hub start on a config that would open management to
   remote callers, serve every caller, listen anywhere but loopback, write
   error logs or request logs (they keep prompts and the upstream address on
   the volume), or hold a top-level field outside the v8 layout (the hub still
   reads the old spellings, past what this boot owns and checks);
5. refuses to let the hub start when a client key carries a monthly cap and
   the hub's usage ledger is missing, unreadable or of an unknown version, as
   the hub's own decoder reads it (the hub would count every cap from zero),
   and starts an empty ledger while no key carries a cap, so a missing ledger
   always means a lost one.

Every file it writes goes through a temporary file of its own, created
exclusively, and the folder is synced after the rename; no open of a file on
the volume ever waits (a FIFO in a file's place is refused).

It never touches client keys or seats, and it never prints a secret. The door
(door.py) and the admin road (hubadmin.py) import it, so the enrollment's
checks and the outside group's shape have one source.
"""

import argparse
import fcntl
import hashlib
import json
import math
import os
import re
import secrets
import stat
import sys
import tempfile
from urllib.parse import urlsplit

import yaml

OWNED_KEY = "api-keys"
BEGIN = "# BEGIN central-hub outside group"
END = "# END central-hub outside group"
BEGIN_LINE = BEGIN + " (entrypoint.sh rewrites this block at every boot from the enrollment on the volume)\n"
END_LINE = END + "\n"
OWNED_LINE = re.compile(r"""^(api-keys|"api-keys"|'api-keys')\s*:""")
PLACEHOLDER = re.compile(r"@[A-Z_]+@")
# The hub drops a prefix that holds a slash (its models are then published
# unprefixed), so the prefix is one segment.
PREFIX = re.compile(r"[A-Za-z0-9._-]+")
# The hub reads a priority into a 64-bit int.
PRIORITY = re.compile(r"-?[0-9]{1,19}")
PRIORITY_MIN, PRIORITY_MAX = -(2 ** 63), 2 ** 63 - 1
# bcrypt hashes at most 72 bytes; the hub refuses a longer plaintext secret.
SECRET_MAX_BYTES = 72
# The hub's own test for a secret it has already hashed.
BCRYPT = re.compile(r"\$2[aby]\$..\$[./A-Za-z0-9]{53}")
# Environment names that make the hub load its config from somewhere else
# (cmd/server/main.go reads each in upper and lower case).
OTHER_SOURCE = re.compile(r"(?i)HOME_JWT|(PGSTORE|GITSTORE|OBJECTSTORE)_.+")

# The enrollment: the outside endpoint's address, key and API format, saved
# by the door on the volume. It is the outside group's one source.
RECORD_NAME = "outside.json"
# The admin road's issue record (hubadmin.py): for each label key-issue used, the SHA-256 of its key, and the key
# itself only while a revoke of it waits for the running hub.
ISSUED_NAME = "box-keys.json"
# The two secrets that carried the outside group before the enrollment page.
# They are retired: with them set, the outside key would pass through an
# operator's hands, and there would be two sources that can disagree.
RETIRED_SECRETS = ("CENTRAL_HUB_OUTSIDE_BASE_URL", "CENTRAL_HUB_OUTSIDE_API_KEY")
# Each API format is written as its own provider's group (the hub's own
# map): the template it is rendered from, and the credential group name the
# hub gives it, which client-key policies and the meter use.
SHAPES = {
    "messages": {"provider": "claude", "template": "outside-group.template.yaml", "group": "outside"},
    "responses": {"provider": "codex", "template": "outside-group.responses.template.yaml",
                  "group": "codex-api-key"},
    "chat": {"provider": "openai-compatibility", "template": "outside-group.chat.template.yaml",
             "group": "openai-compatible-outside-api-key"},
}
PROVIDERS = sorted(shape["provider"] for shape in SHAPES.values())
HOSTNAME = re.compile(r"[A-Za-z0-9.-]{1,253}")
API_KEY = re.compile(r"[!-~]{8,4096}")
BASE_URL_MAX = 1024
# One model name, as the outside endpoint knows it and as the hub publishes it
# (behind the prefix). No slash (it would read as a prefix) and no "(" (a
# thinking suffix belongs to a request, not to a name).
MODEL = re.compile(r"[A-Za-z0-9][A-Za-z0-9._:-]{0,127}")
# A name the hub publishes: a model, behind at most one prefix.
HUB_MODEL = re.compile(r"(%s/)?%s" % (PREFIX.pattern, MODEL.pattern))
LEVEL = re.compile(r"[a-z]{1,16}")
# The routes the door can pass, each with its own end-of-stream rules.
DOOR_ROUTES = ("/v1/responses", "/v1/chat/completions", "/v1/messages")
HEADER = re.compile(r"[a-z0-9-]{1,64}")
# Headers the door builds itself, or that would let a caller speak for the
# door or the network: a route can never pass these on.
HEADER_REFUSED = re.compile(r"(?i)(authorization|host|content-length|content-type|accept|accept-encoding|"
                            r"transfer-encoding|connection|keep-alive|te|trailer|upgrade|cookie|forwarded|"
                            r"via|x-real-ip|x-management-key|x-forwarded-.*|proxy-.*|x-api-key)")
LOOPBACK = ("127.0.0.1", "::1", "localhost")
DOOR_PORT_DEFAULT = 8080
# The door's egress guard on loopback (door.py): the outside group's proxy, through which every connection the hub
# makes for it (each redirect, each new DNS answer) is checked against the enrollment's public-address rule.
EGRESS_PORT_DEFAULT = 8318
EGRESS_URL = re.compile(r"http://127\.0\.0\.1:([1-9][0-9]{0,4})")
HUB_PORT = 8317
# The top-level sections of the v8 layout (internal/config/config_v8.go, v8AllowedRoots). The hub's loader still
# reads the pre-v8 fields too (codex-api-key, request-log, api-key-policies, ...), which this boot never sees: a
# config holding one is refused, as the hub's own v8 check refuses it.
V8_ROOTS = frozenset(("access", "api-keys", "client", "config-version", "credentials", "management", "models",
                      "multimedia", "oauth", "observability", "plugins", "quota-exceeded", "requests", "routing",
                      "server", "upstream"))
# The fields of the one group boot writes (the outside group templates), and of its one key.
GROUP_FIELDS = frozenset(("name", "base-url", "prefix", "priority", "request-retry", "models", "keys"))
KEY_FIELDS = frozenset(("api-key", "proxy-url"))
# The hub's usage ledger beside its config (sdk/cliproxy/service_lifecycle.go), in the one version it reads
# (sdk/cliproxy/auth/client_key_meter.go). The hub sets aside a ledger it cannot read and counts from zero.
METER_NAME = "config.yaml.client-key-usage"
METER_VERSION = 1
METER_EMPTY = '{"version":%d,"rows":[]}\n' % METER_VERSION
METER_TEXT_FIELDS = ("key", "label", "group", "model", "day")
METER_COUNT_FIELDS = ("requests", "input_tokens", "output_tokens", "cache_read_tokens", "cache_write_tokens",
                      "cost_reports")
METER_REFUSED = ("a client key carries a monthly cap and the usage ledger (%s) is missing, unreadable or of an "
                 "unknown version: the hub would count every cap from zero (README.md, \"The usage ledger\")"
                 % METER_NAME)


class Refused(Exception):
    """A step that must not go ahead; the message never carries a secret."""


class Invalid(Refused):
    """An enrollment value that does not pass; `field` is one fixed word."""

    def __init__(self, field, message):
        super().__init__(message)
        self.field = field


def log(message):
    print("central-hub: " + message, flush=True)


class UniqueKeyLoader(yaml.SafeLoader):
    """A safe loader that rejects duplicate mapping keys, as the hub's loader does."""

    def construct_mapping(self, node, deep=False):
        seen = set()
        for key_node, _ in node.value:
            key = self.construct_object(key_node, deep=deep)
            try:
                duplicate = key in seen
            except TypeError:
                raise yaml.constructor.ConstructorError(
                    None, None, "unhashable mapping key", key_node.start_mark)
            if duplicate:
                raise yaml.constructor.ConstructorError(
                    None, None, "duplicate mapping key %r" % (key,), key_node.start_mark)
            seen.add(key)
        return super().construct_mapping(node, deep)


def parse(text, what):
    """Parse YAML text into a mapping, or refuse without echoing its content."""
    try:
        doc = yaml.load(text, Loader=UniqueKeyLoader)
    except yaml.YAMLError as err:
        mark = getattr(err, "problem_mark", None)
        where = " at line %d" % (mark.line + 1) if mark is not None else ""
        problem = getattr(err, "problem", None) or type(err).__name__
        raise Refused("%s does not parse%s: %s" % (what, where, problem))
    if not isinstance(doc, dict):
        raise Refused("%s is not a mapping" % what)
    return doc


def quote(value):
    """A YAML double-quoted scalar: JSON's string syntax is valid YAML."""
    return json.dumps(value)


def fill(template, values):
    """The template with each of its markers replaced, in one pass: a value that holds "@NAME@" stays as it is."""
    missing = sorted({m.group(0) for m in PLACEHOLDER.finditer(template)} - {"@%s@" % name for name in values})
    if missing:
        raise Refused("a placeholder is left unfilled: %s" % missing[0])
    return PLACEHOLDER.sub(lambda m: values[m.group(0)[1:-1]], template)


def render_first_boot(template, management_secret, auth_dir):
    if not management_secret:
        raise Refused("CENTRAL_HUB_MANAGEMENT_SECRET is empty or unset; no config rendered")
    if len(management_secret.encode("utf-8")) > SECRET_MAX_BYTES:
        raise Refused("CENTRAL_HUB_MANAGEMENT_SECRET is longer than %d bytes; the hub cannot hash it, no config rendered"
                      % SECRET_MAX_BYTES)
    text = fill(template, {
        "MANAGEMENT_SECRET": quote(management_secret),
        "GUARD_KEY": quote(secrets.token_hex(32)),
        "AUTH_DIR": quote(auth_dir),
    })
    parse(text, "the rendered config template")
    return text


# ---- the enrollment ----------------------------------------------------------

def check_base_url(base):
    """The outside endpoint's address, or Invalid('address'). Its trailing slash is dropped."""
    if not isinstance(base, str) or not base or len(base) > BASE_URL_MAX:
        raise Invalid("address", "the address is empty or too long")
    if "\\" in base or "@" in base or any(ch.isspace() or not " " < ch < "\x7f" for ch in base):
        raise Invalid("address", "the address holds a character it may not")
    try:
        parts = urlsplit(base)
        port = parts.port
    except ValueError:
        raise Invalid("address", "the address does not parse")
    if parts.scheme != "https" or parts.username is not None or parts.password is not None:
        raise Invalid("address", "the address is not https, or names a user")
    if not parts.hostname or not HOSTNAME.fullmatch(parts.hostname) or port not in (None, 443):
        raise Invalid("address", "the address's host or port is not one this hub calls")
    if parts.query or parts.fragment or "?" in base or "#" in base:
        raise Invalid("address", "the address has a query or a fragment")
    return base.rstrip("/")


def refused_host(hostname, refused_domains):
    """True when hostname is, or is under, one of refused_domains."""
    host = hostname.lower().rstrip(".")
    for domain in refused_domains:
        domain = domain.strip().lower().rstrip(".")
        if domain and (host == domain or host.endswith("." + domain)):
            return True
    return False


def check_record(record):
    """The enrollment in its one form, or Invalid naming the field that fails."""
    if not isinstance(record, dict):
        raise Invalid("format", "the enrollment is not a mapping")
    shape = record.get("shape")
    if shape not in SHAPES:
        raise Invalid("format", "the API format is not one of %s" % ", ".join(sorted(SHAPES)))
    base = check_base_url(record.get("base-url"))
    key = record.get("api-key")
    if not isinstance(key, str) or not API_KEY.fullmatch(key):
        raise Invalid("key", "the key is not 8 to 4096 printable characters without spaces")
    return {"shape": shape, "base-url": base, "api-key": key}


def record_check(record):
    """A short check of a saved enrollment: the page shows it to the person who saved, and the admin road
    prints it, so the two can be compared aloud. 32 bits of a hash: it names neither the address nor the key."""
    digest = hashlib.sha256(("central-hub enrollment\n%s\n%s\n%s" % (
        record["shape"], record["base-url"], record["api-key"])).encode()).hexdigest()
    return digest[:4] + "-" + digest[4:8]


def record_path(data_dir):
    return os.path.join(data_dir, RECORD_NAME)


def open_regular(path):
    """A read-only descriptor of path, which must be a regular file and no link; FileNotFoundError when there is
    none, OSError otherwise. The open never waits (a FIFO in its place is refused, not waited on)."""
    fd = os.open(path, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    try:
        if not stat.S_ISREG(os.fstat(fd).st_mode):
            raise OSError("not a regular file")
        os.set_blocking(fd, True)
    except BaseException:
        os.close(fd)
        raise
    return fd


def read_shared(path):
    """The text of the hub's saved config, read under a shared flock: the hub rewrites the file in place under an
    exclusive one (internal/config/config_file.go), so a read never sees half of a write. FileNotFoundError when
    there is none."""
    fd = open_regular(path)
    with os.fdopen(fd, "rb") as handle:
        fcntl.flock(handle.fileno(), fcntl.LOCK_SH)
        try:
            return handle.read().decode("utf-8")
        finally:
            fcntl.flock(handle.fileno(), fcntl.LOCK_UN)


def read_record(data_dir):
    """The saved enrollment, None when there is none, or Refused.

    The file must be a regular file of this user, of mode 0600 exactly.
    """
    path = record_path(data_dir)
    try:
        fd = open_regular(path)
    except FileNotFoundError:
        return None
    except OSError as err:
        raise Refused("%s cannot be opened as a file (%s)" % (RECORD_NAME, type(err).__name__))
    with os.fdopen(fd, encoding="utf-8") as handle:
        info = os.fstat(handle.fileno())
        if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600:
            raise Refused("%s is not a 0600 file of this user" % RECORD_NAME)
        try:
            record = json.load(handle)
        except ValueError:
            raise Refused("%s does not parse" % RECORD_NAME)
    return check_record(record)


def write_record(data_dir, record):
    """Save the enrollment (0600, this user). The caller holds the admin lock."""
    write_0600(record_path(data_dir), json.dumps(check_record(record), sort_keys=True) + "\n")


def remove_record(data_dir):
    return remove_file(record_path(data_dir))


# ---- the outside group's settings ---------------------------------------------

def prefix_setting(env):
    prefix = env.get("CENTRAL_HUB_OUTSIDE_PREFIX", "outside").strip()
    if not prefix:
        raise Refused("CENTRAL_HUB_OUTSIDE_PREFIX is empty; the prefix marks the group this entrypoint owns")
    if not PREFIX.fullmatch(prefix):
        raise Refused("CENTRAL_HUB_OUTSIDE_PREFIX is not one segment of letters, digits, '.', '_' and '-' "
                      "(the hub drops a prefix with a slash and publishes the group's models unprefixed)")
    if prefix.lower().startswith("claude"):
        raise Refused("CENTRAL_HUB_OUTSIDE_PREFIX starts with 'claude' (the hub publishes a model unprefixed "
                      "when the prefix equals its id)")
    return prefix


def models_setting(env):
    """The outside models (CENTRAL_HUB_OUTSIDE_MODELS, comma-separated), checked."""
    names = [name.strip() for name in env.get("CENTRAL_HUB_OUTSIDE_MODELS", "").split(",") if name.strip()]
    for name in names:
        if not MODEL.fullmatch(name) or name.lower() == "auto":
            raise Refused("CENTRAL_HUB_OUTSIDE_MODELS holds a name that is not a model name the hub can publish")
    if len(set(name.lower() for name in names)) != len(names):
        raise Refused("CENTRAL_HUB_OUTSIDE_MODELS names a model twice")
    return names


def levels_setting(env):
    levels = [level.strip() for level in env.get("CENTRAL_HUB_OUTSIDE_THINKING_LEVELS", "").split(",") if level.strip()]
    for level in levels:
        if not LEVEL.fullmatch(level):
            raise Refused("CENTRAL_HUB_OUTSIDE_THINKING_LEVELS holds a word that is not a thinking level")
    return levels


def outside_prefix(env, models=()):
    """The prefix, refused when the hub would publish one of the group's models unprefixed."""
    prefix = prefix_setting(env)
    if any(prefix.lower() == name.lower() for name in models):
        raise Refused("CENTRAL_HUB_OUTSIDE_PREFIX equals one of the outside models (the hub publishes a model "
                      "unprefixed when the prefix equals its id)")
    return prefix


def group_name(shape):
    """The credential group name the hub gives the outside group of a shape."""
    return SHAPES[shape]["group"]


def outside_block(template_dir, env, record):
    """The owned block's text for an enrollment, or None when there is none."""
    if record is None:
        return None
    record = check_record(record)
    shape = record["shape"]
    models = models_setting(env)
    if shape != "messages" and not models:
        raise Refused("the %s format needs CENTRAL_HUB_OUTSIDE_MODELS: its group serves only the models named"
                      % shape)
    priority = env.get("CENTRAL_HUB_OUTSIDE_PRIORITY", "1").strip()
    if not PRIORITY.fullmatch(priority) or not PRIORITY_MIN <= int(priority) <= PRIORITY_MAX:
        raise Refused("CENTRAL_HUB_OUTSIDE_PRIORITY is not an integer the hub can read (64-bit)")
    levels = levels_setting(env)
    listed = []
    for name in models:
        model = {"name": name, "alias": name}
        if levels:
            model["thinking"] = {"levels": levels}
        listed.append(model)
    with open(os.path.join(template_dir, SHAPES[shape]["template"]), encoding="utf-8") as handle:
        # The template's own comments stay in the template: comment lines
        # above the block would outlive it at the next boot's strip.
        template = "".join(line for line in handle if not line.lstrip().startswith("#"))
    values = {
        "OUTSIDE_BASE_URL": quote(record["base-url"]),
        "OUTSIDE_API_KEY": quote(record["api-key"]),
        "OUTSIDE_PREFIX": quote(outside_prefix(env, models)),
        "OUTSIDE_PRIORITY": str(int(priority)),
        "OUTSIDE_PROXY": quote(egress_url(env)),
    }
    values["OUTSIDE_MODELS"] = json.dumps(listed)
    block = fill(template, values)
    # The group must hold the enrollment's values exactly as saved, and be one group boot can prove it wrote.
    owned = parse(block, "the outside group template").get(OWNED_KEY)
    check_owned_mapping(owned, env)
    group = owned.get(SHAPES[shape]["provider"], [None])[0] if isinstance(owned, dict) else None
    if not isinstance(group, dict) or group.get("base-url") != record["base-url"] or \
            group["keys"][0].get("api-key") != record["api-key"]:
        raise Refused("the outside group template does not render the enrollment's address and key as saved")
    return block


def outside_mapping(template_dir, env, record):
    """The owned block as the hub's api-keys mapping (what management takes), or {}."""
    block = outside_block(template_dir, env, record)
    if block is None:
        return {}
    owned = parse(block, "the outside group template").get(OWNED_KEY)
    if not isinstance(owned, dict) or len(owned) != 1:
        raise Refused("the outside group template is not one api-keys provider")
    return owned


def egress_port(env):
    """The door's egress guard's port on loopback (CENTRAL_HUB_EGRESS_PORT), checked."""
    raw = env.get("CENTRAL_HUB_EGRESS_PORT", str(EGRESS_PORT_DEFAULT)).strip()
    if not raw.isdigit() or not 0 < int(raw) < 65536:
        raise Refused("CENTRAL_HUB_EGRESS_PORT is not a port")
    if int(raw) in (door_port(env), HUB_PORT):
        raise Refused("CENTRAL_HUB_EGRESS_PORT is the door's or the hub's port")
    return int(raw)


def egress_url(env):
    return "http://127.0.0.1:%d" % egress_port(env)


def boots_proxy(value):
    """True when value is a proxy address boot writes: the egress guard on a valid loopback port (the setting's value
    when boot wrote it; an operator may have changed the setting since)."""
    match = EGRESS_URL.fullmatch(value) if isinstance(value, str) else None
    return match is not None and int(match.group(1)) < 65536 and int(match.group(1)) != HUB_PORT


def owned_proxy(doc):
    """The proxy address of the one key of the one owned group, or None."""
    owned = doc.get(OWNED_KEY) if isinstance(doc, dict) else None
    for groups in owned.values() if isinstance(owned, dict) else []:
        for group in groups if isinstance(groups, list) else []:
            keys = group.get("keys") if isinstance(group, dict) else None
            for key in keys if isinstance(keys, list) else []:
                if isinstance(key, dict) and "proxy-url" in key:
                    return key["proxy-url"]
    return None


def strip_owned(text):
    """Remove the top-level api-keys block and the marker lines from text.

    A block runs from its key at column 0 to the next line that starts at
    column 0 with anything but a comment. Comment and blank lines just before
    that next key are kept: they are its own head comments.
    """
    out, pending, in_block = [], [], False
    for line in text.splitlines(keepends=True):
        bare = line.rstrip("\r\n")
        if bare.lstrip().startswith(BEGIN) or bare.lstrip().startswith(END):
            continue
        if OWNED_LINE.match(bare):
            in_block, pending = True, []
            continue
        if not in_block:
            out.append(line)
            continue
        if bare.strip() == "" or bare.startswith("#"):
            pending.append(line)
            continue
        if bare[0] in " \t":
            pending = []
            continue
        in_block = False
        out.extend(pending)
        pending = []
        out.append(line)
    out.extend(pending)
    return "".join(out)


def check_owned_mapping(owned, env):
    """Refuse when an api-keys mapping holds anything this folder did not write.

    The prefix alone proves nothing: the mapping may hold at most one group, in one of the three providers, with
    the outside prefix, the name "outside", only the fields the templates write, and one key (its proxy, when it
    names one, the door's egress guard on a loopback port: boot rewrites it to the current port). Anything else (a
    second group or a second key under the same prefix included) is a credential boot cannot prove it wrote, so it
    may neither remove it nor serve it.
    """
    if owned is None:
        return
    if not isinstance(owned, dict):
        raise Refused("api-keys is not the v8 upstream mapping")
    others = sorted(str(name) for name in owned if name not in PROVIDERS)
    if others:
        raise Refused("api-keys holds groups this entrypoint does not own: " + ", ".join(others))
    prefix = prefix_setting(env)
    groups = []
    for provider in PROVIDERS:
        listed = owned.get(provider)
        if listed is None:
            continue
        if not isinstance(listed, list):
            raise Refused("api-keys.%s is not a list" % provider)
        for group in listed:
            if not isinstance(group, dict) or group.get("prefix") != prefix:
                raise Refused("api-keys.%s holds a group without the outside prefix" % provider)
            groups.append((provider, group))
    if len(groups) > 1:
        raise Refused("api-keys holds %d groups under the outside prefix: boot writes one, and cannot tell which "
                      "one it wrote" % len(groups))
    for provider, group in groups:
        keys = group.get("keys")
        if group.get("name") != "outside" or set(group) - GROUP_FIELDS or not isinstance(keys, list) or \
                len(keys) != 1 or not isinstance(keys[0], dict) or set(keys[0]) - KEY_FIELDS or \
                not isinstance(keys[0].get("api-key"), str) or \
                ("proxy-url" in keys[0] and not boots_proxy(keys[0]["proxy-url"])):
            raise Refused("api-keys.%s holds a group under the outside prefix that is not the one group, with its one "
                          "key, that boot writes" % provider)


def check_owned(doc, env):
    """Refuse when the owned key holds anything this entrypoint did not write."""
    if doc.get("config-version") != 8:
        raise Refused("the saved config is not in the v8 layout, where api-keys holds upstream groups")
    check_owned_mapping(doc.get(OWNED_KEY), env)


def without_owned(doc):
    rest = dict(doc)
    rest.pop(OWNED_KEY, None)
    return rest


def compose(current, current_doc, block, env):
    """The candidate config text, checked; equal to current when nothing changes.

    The checks hold for an unchanged candidate too: a layout the line-based cut cannot take the block out of (the
    whole file as one JSON object, say) leaves the text as it is, and that must never pass for a removal.
    """
    check_owned(current_doc, env)
    candidate = strip_owned(current)
    if block is not None:
        if candidate and not candidate.endswith("\n"):
            candidate += "\n"
        candidate += BEGIN_LINE + block.rstrip("\n") + "\n" + END_LINE
    candidate_doc = current_doc if candidate == current else parse(candidate, "the candidate config")
    if without_owned(candidate_doc) != without_owned(current_doc):
        raise Refused("the candidate config differs from the saved one outside api-keys")
    if block is None:
        if OWNED_KEY in candidate_doc:
            raise Refused("the candidate config still holds api-keys")
    elif candidate_doc.get(OWNED_KEY) != parse(block, "the outside group template").get(OWNED_KEY):
        raise Refused("the candidate config's api-keys is not the outside group")
    return candidate


# ---- the door's routes -----------------------------------------------------------

def door_port(env):
    raw = env.get("CENTRAL_HUB_DOOR_PORT", str(DOOR_PORT_DEFAULT)).strip()
    if not raw.isdigit() or not 0 < int(raw) < 65536:
        raise Refused("CENTRAL_HUB_DOOR_PORT is not a port")
    return int(raw)


def model_base(name):
    """A model name without its prefix, in lower case."""
    return name.rsplit("/", 1)[-1].lower()


def door_routes(env):
    """The routes and models the door passes (CENTRAL_HUB_DOOR_ROUTES), checked.

    JSON: {"<route>": {"models": {"<name a caller sends>": "<name the hub serves>"},
    "headers": ["<request header passed on>", ...]}}. The default passes nothing.
    """
    raw = env.get("CENTRAL_HUB_DOOR_ROUTES", "").strip() or "{}"
    try:
        routes = json.loads(raw)
    except ValueError:
        raise Refused("CENTRAL_HUB_DOOR_ROUTES is not JSON")
    if not isinstance(routes, dict):
        raise Refused("CENTRAL_HUB_DOOR_ROUTES is not a JSON object")
    out = {}
    for path, route in routes.items():
        if path not in DOOR_ROUTES:
            raise Refused("CENTRAL_HUB_DOOR_ROUTES names a route the door cannot pass (only %s)"
                          % ", ".join(DOOR_ROUTES))
        if not isinstance(route, dict) or set(route) - {"models", "headers"}:
            raise Refused("CENTRAL_HUB_DOOR_ROUTES: a route holds fields other than models and headers")
        models = route.get("models")
        if not isinstance(models, dict) or not models:
            raise Refused("CENTRAL_HUB_DOOR_ROUTES: a route names no models")
        for public, hub in models.items():
            if not isinstance(hub, str) or not MODEL.fullmatch(public) or not HUB_MODEL.fullmatch(hub):
                raise Refused("CENTRAL_HUB_DOOR_ROUTES: a model name is not one the door can pass")
            if public.lower() == "auto" or model_base(hub) == "auto":
                raise Refused("CENTRAL_HUB_DOOR_ROUTES: model auto never passes (the hub resolves it across "
                              "every group)")
        headers = route.get("headers", [])
        if not isinstance(headers, list):
            raise Refused("CENTRAL_HUB_DOOR_ROUTES: a route's headers are not a list")
        for name in headers:
            if not isinstance(name, str) or not HEADER.fullmatch(name) or HEADER_REFUSED.fullmatch(name):
                raise Refused("CENTRAL_HUB_DOOR_ROUTES: a route passes a header the door builds or refuses")
        out[path] = {"models": dict(models), "headers": sorted(set(headers))}
    return out


# ---- the gate ---------------------------------------------------------------------

def remote_management_on(node):
    if isinstance(node, dict):
        for key, value in node.items():
            if key in ("allow-remote", "allow-remote-management") and value not in (False, None):
                return True
            if remote_management_on(value):
                return True
    elif isinstance(node, list):
        return any(remote_management_on(item) for item in node)
    return False


def client_keys(doc):
    access = doc.get("access")
    if isinstance(access, dict) and "api-keys" in access:
        keys = access.get("api-keys")
    elif doc.get("config-version") != 8 and isinstance(doc.get("api-keys"), list):
        keys = doc.get("api-keys")
    else:
        keys = []
    return [key for key in (keys or []) if isinstance(key, str) and key.strip()]


def gate(text, env=None):
    """Refuse a config the hub must not start on."""
    env = os.environ if env is None else env
    doc = parse(text, "the config the hub would start on")
    if "MANAGEMENT_PASSWORD" in text:
        raise Refused("the config mentions MANAGEMENT_PASSWORD")
    if remote_management_on(doc):
        raise Refused("the config turns remote management on")
    server = doc.get("server") if isinstance(doc.get("server"), dict) else {}
    if server.get("trusted-proxies") or doc.get("trusted-proxies"):
        raise Refused("the config trusts forwarded client-IP headers (trusted-proxies)")
    if server.get("host") not in LOOPBACK:
        raise Refused("the config's server.host is not loopback: only the door may listen beyond the machine")
    if server.get("port") in (door_port(env), egress_port(env)):
        raise Refused("the config's server.port is the door's or its egress guard's port")
    legacy = sorted(str(name) for name in doc if name not in V8_ROOTS)
    if legacy:
        raise Refused("the config holds top-level fields outside the v8 layout (%s): the hub still reads the old "
                      "spellings, past what this boot owns and checks" % ", ".join(legacy))
    if not client_keys(doc):
        raise Refused("the config has no client key: the hub would serve every caller")
    if not error_logs_off(doc):
        raise Refused("the config leaves error logs on (observability.logs.disable-error-logs is not true): the hub "
                      "would keep prompts and the upstream address on the volume")
    if request_log_on(doc):
        raise Refused("the config turns request logging on (observability.logs.request-log): the hub would keep "
                      "prompts and the upstream address on the volume")


def _logs(doc):
    observability = doc.get("observability") if isinstance(doc.get("observability"), dict) else {}
    return observability.get("logs") if isinstance(observability.get("logs"), dict) else {}


def error_logs_off(doc):
    """True when the config turns the hub's error log files off (the v8 layout)."""
    return _logs(doc).get("disable-error-logs") is True


def request_log_on(doc):
    """True when the config turns the hub's full request log on (the v8 layout)."""
    return _logs(doc).get("request-log") not in (False, None)


def logs_off(doc):
    """True when the hub would keep no prompt in a file: error logs off and request logging not on."""
    return error_logs_off(doc) and not request_log_on(doc)


# ---- the usage ledger ----------------------------------------------------------------

def _positive(number):
    return isinstance(number, (int, float)) and not isinstance(number, bool) and number > 0


def cap_set(cap):
    """True when a monthly cap entry caps something, as the hub reads it (MonthlyCap.Set): a ledger then matters."""
    if not isinstance(cap, dict):
        return False
    model_tokens = cap.get("model-tokens") if isinstance(cap.get("model-tokens"), dict) else {}
    return any(_positive(n) for n in [cap.get("usd"), cap.get("tokens")] + list(model_tokens.values()))


def cap_covers_every_model(cap):
    """True when a monthly cap entry caps every model of its group: a cost or token cap of the group itself. A cap
    on some models only (model-tokens) leaves every other model of the group uncapped at the hub (TokenCapFor)."""
    return isinstance(cap, dict) and (_positive(cap.get("usd")) or _positive(cap.get("tokens")))


def capped(doc):
    """True when a client key's policy carries a monthly cap."""
    access = doc.get("access") if isinstance(doc.get("access"), dict) else {}
    policies = access.get("api-key-policies") if isinstance(access.get("api-key-policies"), dict) else {}
    for policy in policies.values():
        caps = policy.get("monthly-caps") if isinstance(policy, dict) else None
        if isinstance(caps, dict) and any(cap_set(cap) for cap in caps.values()):
            return True
    return False


class _Object(list):
    """A JSON object as its (name, value) pairs, every one of them, in order (a repeated name included)."""


def _no_constant(name):
    raise ValueError("%s is not JSON" % name)


def _go_name(name):
    """A field name as Go's encoding/json matches it: in any case (simple case folding, so the Kelvin sign is a k
    and the long s an s)."""
    return name.replace("\u017f", "s").lower()


def _go_int64(value):
    return type(value) is int and -(2 ** 63) <= value < 2 ** 63


def _go_float64(value):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return False
    try:
        return math.isfinite(float(value))
    except OverflowError:
        return False


def _ledger_row(row):
    for name, value in row:
        field = _go_name(name)
        if value is None:
            continue
        if field in METER_TEXT_FIELDS and not isinstance(value, str):
            return False
        if field in METER_COUNT_FIELDS and not _go_int64(value):
            return False
        if field == "cost_usd" and not _go_float64(value):
            return False
    return True


def ledger_readable(path):
    """True when the hub's meter would read the ledger at path as it is (sdk/cliproxy/auth/client_key_meter.go,
    json.Unmarshal): a regular file, one JSON value, every field it knows matched in any case and every repeat of
    one decodable, each number fitting its Go type (no NaN, no infinity, no overflow), and the version it reads.
    Never raises, and never waits on a FIFO."""
    try:
        fd = open_regular(path)
    except OSError:
        return False
    try:
        with os.fdopen(fd, "rb") as handle:
            ledger = json.loads(handle.read().decode("utf-8"), object_pairs_hook=_Object, parse_constant=_no_constant)
    except (OSError, ValueError):
        return False
    if not isinstance(ledger, _Object):
        return False
    version = None
    for name, value in ledger:
        field = _go_name(name)
        if field == "version":
            if value is not None and not _go_int64(value):
                return False
            version = 0 if value is None else value
        elif field == "rows" and value is not None:
            if not isinstance(value, list) or isinstance(value, _Object):
                return False
            for row in value:
                if row is not None and (not isinstance(row, _Object) or not _ledger_row(row)):
                    return False
    return version == METER_VERSION


def check_ledger(data_dir, doc):
    """Refuse a capped key a ledger the hub cannot read; start an empty one while no key carries a cap."""
    path = os.path.join(data_dir, METER_NAME)
    if capped(doc):
        if not ledger_readable(path):
            raise Refused(METER_REFUSED)
        return
    if not os.path.lexists(path):
        write_0600(path, METER_EMPTY)
        log("usage ledger started empty (no client key carries a cap yet)")


def sync_dir(directory):
    """Flush a folder's own entries (a new name, a removed one) to the disk."""
    fd = os.open(directory or ".", os.O_RDONLY)
    try:
        os.fsync(fd)
    finally:
        os.close(fd)


def write_0600(path, text):
    """Write text to path atomically with mode 0600, then sync the folder.

    The text goes through a temporary file of its own beside path, created exclusively (never through a name
    another user of the folder could plant), and replaces path in one rename.
    """
    directory = os.path.dirname(path) or "."
    fd, tmp = tempfile.mkstemp(dir=directory, prefix=os.path.basename(path) + ".", suffix=".tmp")
    try:
        with os.fdopen(fd, "w", encoding="utf-8") as handle:
            handle.write(text)
            handle.flush()
            os.fsync(handle.fileno())
        os.replace(tmp, path)
    except BaseException:
        try:
            os.unlink(tmp)
        except FileNotFoundError:
            pass
        raise
    sync_dir(directory)


def remove_file(path):
    """Remove path and sync its folder; False when there was nothing to remove."""
    try:
        os.unlink(path)
    except FileNotFoundError:
        return False
    sync_dir(os.path.dirname(path))
    return True


def remove_stale_temporaries(data_dir):
    """Remove what an interrupted write_0600 left in the volume's top folder (it may hold a value since replaced)."""
    stale = re.compile(r"(config\.yaml|config\.yaml\.prev|%s|%s|%s|invitation\.json)\.[A-Za-z0-9_]{8}\.tmp"
                       % (re.escape(RECORD_NAME), re.escape(METER_NAME), re.escape(ISSUED_NAME)))
    for name in os.listdir(data_dir):
        path = os.path.join(data_dir, name)
        if stale.fullmatch(name) and stat.S_ISREG(os.lstat(path).st_mode):
            remove_file(path)


def read(path):
    with open(path, encoding="utf-8") as handle:
        return handle.read()


def refuse_other_sources(data_dir, env):
    """Refuse when anything but the config file this script checks could configure the hub."""
    if env.get("MANAGEMENT_PASSWORD", "").strip():
        raise Refused("MANAGEMENT_PASSWORD is set; it would open management to remote callers")
    for name in sorted(env):
        if OTHER_SOURCE.fullmatch(name) and env[name].strip():
            raise Refused("%s is set; the hub would load its config from somewhere other than config.yaml" % name)
    if os.path.lexists(os.path.join(data_dir, ".env")):
        raise Refused("%s/.env exists; the hub would load it at its start, past these checks" % data_dir)
    for name in RETIRED_SECRETS:
        if env.get(name, "").strip():
            raise Refused("%s is set; the outside group comes only from the enrollment on the volume "
                          "(unset the secret: fly secrets unset)" % name)


def unhashed_secret(doc):
    """True when the config holds a management secret the hub has not hashed yet."""
    management = doc.get("management") if isinstance(doc.get("management"), dict) else {}
    secret = management.get("secret-key")
    return isinstance(secret, str) and secret.strip() != "" and not BCRYPT.fullmatch(secret)


def enrolled_block(data_dir, template_dir, env):
    return outside_block(template_dir, env, read_record(data_dir))


def first_boot(config_path, data_dir, template_dir, auth_dir, env):
    """Write the first config once, outside group included, checked in full first."""
    template = read(os.path.join(template_dir, "config.template.yaml"))
    text = render_first_boot(template, env.get("CENTRAL_HUB_MANAGEMENT_SECRET", "").strip(), auth_dir)
    try:
        text = compose(text, parse(text, "the rendered config template"),
                       enrolled_block(data_dir, template_dir, env), env)
    except (Refused, OSError) as err:
        log("outside group not applied: %s; first boot renders the config without it" % err)
    gate(text, env)
    write_0600(config_path, text)
    log("first boot: rendered config.yaml (0600) from the template")
    if OWNED_KEY in parse(text, "the first config"):
        log("outside group written in the first config")


def later_boot(config_path, data_dir, template_dir, env):
    """Rewrite the owned block from the enrollment, keeping the saved file without it.

    The hub never starts on a previous outside group: an enrollment that
    cannot be applied removes the group, and a saved api-keys block this boot
    cannot prove it wrote (or a removal that does not pass its checks) refuses
    the start, leaving the file as it is.
    """
    current = read(config_path)
    current_doc = parse(current, "the saved config")
    check_owned(current_doc, env)
    try:
        candidate = compose(current, current_doc, enrolled_block(data_dir, template_dir, env), env)
    except (Refused, OSError) as err:
        log("outside group not applied: %s; the hub starts without an outside group" % err)
        candidate = compose(current, current_doc, None, env)
    # A previous copy an earlier build left may still hold an outside group: take it out at every boot.
    clean_previous(config_path)
    if candidate == current:
        return
    candidate_doc = parse(candidate, "the new config")
    state = "written" if OWNED_KEY in candidate_doc else "removed"
    before, after = owned_proxy(current_doc), owned_proxy(candidate_doc)
    if before is not None and after is not None and before != after:
        log("outside group's proxy moved to the egress guard's current port: %s" % after)
    if unhashed_secret(current_doc):
        # The hub has not started on this file yet; a copy would keep its
        # management secret in the clear after the hub hashes the live one.
        write_0600(config_path, candidate)
        log("outside group %s; no previous config kept (its management secret is not hashed yet)" % state)
        return
    # The copy never keeps the outside group: a replaced or removed address
    # and key must not outlive their group on the volume.
    write_0600(config_path + ".prev", without_outside(current))
    write_0600(config_path, candidate)
    log("outside group %s; the previous config, without its outside group, is kept as config.yaml.prev" % state)


def without_outside(text):
    """text with its api-keys block cut out, checked: Refused when the cut leaves api-keys in place."""
    stripped = strip_owned(text)
    if OWNED_KEY in parse(stripped, "the previous config"):
        raise Refused("the saved config's api-keys cannot be cut out of its layout")
    return stripped


def clean_previous(config_path):
    """Take the outside group out of config.yaml.prev (or remove the copy when it cannot be cut out)."""
    path = config_path + ".prev"
    try:
        fd = open_regular(path)
    except FileNotFoundError:
        return
    except OSError:
        remove_file(path)
        log("config.yaml.prev removed: it is not a file")
        return
    with os.fdopen(fd, encoding="utf-8") as handle:
        text = handle.read()
    try:
        if OWNED_KEY not in parse(text, "config.yaml.prev"):
            return
        write_0600(path, without_outside(text))
        log("outside group taken out of config.yaml.prev")
    except Refused:
        remove_file(path)
        log("config.yaml.prev removed: its outside group could not be cut out")


def prepare(data_dir, template_dir, env):
    refuse_other_sources(data_dir, env)
    door_port(env)
    egress_port(env)
    door_routes(env)
    config_path = os.path.join(data_dir, "config.yaml")
    auth_dir = os.path.join(data_dir, "auths")
    os.makedirs(auth_dir, mode=0o700, exist_ok=True)
    remove_stale_temporaries(data_dir)

    if os.path.exists(config_path):
        later_boot(config_path, data_dir, template_dir, env)
    else:
        first_boot(config_path, data_dir, template_dir, auth_dir, env)

    text = read(config_path)
    gate(text, env)
    os.chmod(config_path, 0o600)
    check_ledger(data_dir, parse(text, "the config the hub would start on"))


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--data-dir", required=True)
    parser.add_argument("--template-dir", required=True)
    args = parser.parse_args(argv)
    os.umask(0o077)
    try:
        prepare(args.data_dir, args.template_dir, os.environ)
    except (Refused, OSError) as err:
        log("refusing to start the hub: %s" % err)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
