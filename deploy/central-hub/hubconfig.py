#!/usr/bin/env python3
"""Prepare the central hub's config on the volume before the hub starts.

entrypoint.sh runs this at every boot. It:

1. refuses to go on when anything but <data dir>/config.yaml could configure
   the hub: MANAGEMENT_PASSWORD, a store or control-plane selector in the
   environment, or a <data dir>/.env (the hub loads ./.env at its start);
2. renders <data dir>/config.yaml from config.template.yaml at the FIRST boot
   only (mode 0600), from CENTRAL_HUB_MANAGEMENT_SECRET, with the outside
   group already in it when its secrets are set: one write, checked in full
   before it is made, and no previous file;
3. at every later boot, manages the one top-level block it owns, `api-keys`
   (the outside group), from CENTRAL_HUB_OUTSIDE_BASE_URL and
   CENTRAL_HUB_OUTSIDE_API_KEY: written when both are set, removed when they
   are not. Every candidate is parsed and compared with the saved file before
   it replaces it, and the saved file is kept beside it as config.yaml.prev
   (never while it still holds the management secret unhashed); a candidate
   that fails leaves the saved file in place and the hub starts on it;
4. refuses to let the hub start on a config that would open management to
   remote callers or serve every caller.

It never touches client keys or seats, and it never prints a secret.
"""

import argparse
import json
import os
import re
import secrets
import sys

import yaml

OWNED_KEY = "api-keys"
BEGIN = "# BEGIN central-hub outside group"
END = "# END central-hub outside group"
BEGIN_LINE = BEGIN + " (entrypoint.sh rewrites this block at every boot from the CENTRAL_HUB_OUTSIDE_* secrets)\n"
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


class Refused(Exception):
    """A step that must not go ahead; the message never carries a secret."""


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
    text = template
    for name, value in values.items():
        text = text.replace("@" + name + "@", value)
    if PLACEHOLDER.search(text):
        raise Refused("a placeholder is left unfilled: %s" % PLACEHOLDER.search(text).group(0))
    return text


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


def outside_block(template_dir, env):
    """The owned block's text from the secrets, or None when they are absent."""
    base_url = env.get("CENTRAL_HUB_OUTSIDE_BASE_URL", "").strip()
    api_key = env.get("CENTRAL_HUB_OUTSIDE_API_KEY", "").strip()
    if not base_url and not api_key:
        return None
    if not base_url or not api_key:
        log("only one of CENTRAL_HUB_OUTSIDE_BASE_URL and CENTRAL_HUB_OUTSIDE_API_KEY is set: no outside group")
        return None
    priority = env.get("CENTRAL_HUB_OUTSIDE_PRIORITY", "1").strip()
    if not PRIORITY.fullmatch(priority) or not PRIORITY_MIN <= int(priority) <= PRIORITY_MAX:
        raise Refused("CENTRAL_HUB_OUTSIDE_PRIORITY is not an integer the hub can read (64-bit)")
    with open(os.path.join(template_dir, "outside-group.template.yaml"), encoding="utf-8") as handle:
        template = handle.read()
    return fill(template, {
        "OUTSIDE_BASE_URL": quote(base_url),
        "OUTSIDE_API_KEY": quote(api_key),
        "OUTSIDE_PREFIX": quote(outside_prefix(env)),
        "OUTSIDE_PRIORITY": str(int(priority)),
    })


def outside_prefix(env):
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


def check_owned(doc, env):
    """Refuse when the owned key holds anything this entrypoint did not write."""
    if doc.get("config-version") != 8:
        raise Refused("the saved config is not in the v8 layout, where api-keys holds upstream groups")
    owned = doc.get(OWNED_KEY)
    if owned is None:
        return
    if not isinstance(owned, dict):
        raise Refused("api-keys is not the v8 upstream mapping")
    others = sorted(str(name) for name in owned if name != "claude")
    if others:
        raise Refused("api-keys holds groups this entrypoint does not own: " + ", ".join(others))
    groups = owned.get("claude") or []
    if not isinstance(groups, list):
        raise Refused("api-keys.claude is not a list")
    prefix = outside_prefix(env)
    for group in groups:
        if not isinstance(group, dict) or group.get("prefix") != prefix:
            raise Refused("api-keys.claude holds a group without the outside prefix")


def without_owned(doc):
    rest = dict(doc)
    rest.pop(OWNED_KEY, None)
    return rest


def compose(current, current_doc, block, env):
    """The candidate config text, checked; equal to current when nothing changes."""
    check_owned(current_doc, env)
    candidate = strip_owned(current)
    if block is not None:
        if candidate and not candidate.endswith("\n"):
            candidate += "\n"
        candidate += BEGIN_LINE + block.rstrip("\n") + "\n" + END_LINE
    if candidate == current:
        return current
    candidate_doc = parse(candidate, "the candidate config")
    if without_owned(candidate_doc) != without_owned(current_doc):
        raise Refused("the candidate config differs from the saved one outside api-keys")
    if block is None:
        if OWNED_KEY in candidate_doc:
            raise Refused("the candidate config still holds api-keys")
    elif candidate_doc.get(OWNED_KEY) != parse(block, "the outside group template").get(OWNED_KEY):
        raise Refused("the candidate config's api-keys is not the outside group")
    return candidate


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


def gate(text):
    """Refuse a config the hub must not start on."""
    doc = parse(text, "the config the hub would start on")
    if "MANAGEMENT_PASSWORD" in text:
        raise Refused("the config mentions MANAGEMENT_PASSWORD")
    if remote_management_on(doc):
        raise Refused("the config turns remote management on")
    server = doc.get("server") if isinstance(doc.get("server"), dict) else {}
    if server.get("trusted-proxies") or doc.get("trusted-proxies"):
        raise Refused("the config trusts forwarded client-IP headers (trusted-proxies)")
    if not client_keys(doc):
        raise Refused("the config has no client key: the hub would serve every caller")


def write_0600(path, text):
    """Write text to path atomically with mode 0600."""
    tmp = path + ".tmp"
    if os.path.lexists(tmp):
        os.unlink(tmp)
    fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as handle:
        handle.write(text)
        handle.flush()
        os.fsync(handle.fileno())
    os.replace(tmp, path)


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


def unhashed_secret(doc):
    """True when the config holds a management secret the hub has not hashed yet."""
    management = doc.get("management") if isinstance(doc.get("management"), dict) else {}
    secret = management.get("secret-key")
    return isinstance(secret, str) and secret.strip() != "" and not BCRYPT.fullmatch(secret)


def first_boot(config_path, template_dir, auth_dir, env):
    """Write the first config once, outside group included, checked in full first."""
    template = read(os.path.join(template_dir, "config.template.yaml"))
    text = render_first_boot(template, env.get("CENTRAL_HUB_MANAGEMENT_SECRET", "").strip(), auth_dir)
    try:
        text = compose(text, parse(text, "the rendered config template"), outside_block(template_dir, env), env)
    except (Refused, OSError) as err:
        log("outside group not applied: %s; first boot renders the config without it" % err)
    gate(text)
    write_0600(config_path, text)
    log("first boot: rendered config.yaml (0600) from the template")
    if OWNED_KEY in parse(text, "the first config"):
        log("outside group written in the first config")


def later_boot(config_path, template_dir, env):
    """Rewrite the owned block when the secrets ask for it, keeping the saved file."""
    current = read(config_path)
    current_doc = parse(current, "the saved config")
    try:
        candidate = compose(current, current_doc, outside_block(template_dir, env), env)
    except (Refused, OSError) as err:
        log("outside group not applied: %s; starting on the previous config" % err)
        return
    if candidate == current:
        return
    state = "written" if OWNED_KEY in parse(candidate, "the new config") else "removed"
    if unhashed_secret(current_doc):
        # The hub has not started on this file yet; a copy would keep its
        # management secret in the clear after the hub hashes the live one.
        write_0600(config_path, candidate)
        log("outside group %s; no previous config kept (its management secret is not hashed yet)" % state)
        return
    write_0600(config_path + ".prev", current)
    write_0600(config_path, candidate)
    log("outside group %s; the previous config is kept as config.yaml.prev" % state)


def prepare(data_dir, template_dir, env):
    refuse_other_sources(data_dir, env)
    config_path = os.path.join(data_dir, "config.yaml")
    auth_dir = os.path.join(data_dir, "auths")
    os.makedirs(auth_dir, mode=0o700, exist_ok=True)

    if os.path.exists(config_path):
        later_boot(config_path, template_dir, env)
    else:
        first_boot(config_path, template_dir, auth_dir, env)

    gate(read(config_path))
    os.chmod(config_path, 0o600)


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
