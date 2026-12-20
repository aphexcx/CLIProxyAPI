#!/usr/bin/env python3
"""The central hub's admin road for box keys and the outside endpoint (README.md, "The admin road").

Run it INSIDE the machine, through admin.sh, as the hub's user: it calls
management on 127.0.0.1 with CENTRAL_HUB_MANAGEMENT_SECRET from the machine's
own environment. Every change is one management write guarded by the
config's ETag (If-Match), made under one lock (<data dir>/admin.lock) that a
command waits for at most five seconds before it refuses plainly and
changes nothing.

Commands:
  key-issue LABEL TOKENS GROUP...  issue a box key with its label, a monthly token cap of TOKENS
                                   on each GROUP, and those groups as the only ones it may use, in
                                   one management change; read all three back; print the key once.
                                   GROUP "outside" is the enrolled outside group; any other group
                                   must be a seat group, "<provider>-oauth".
  key-revoke LABEL                 remove the key holding LABEL and its policy in one change, and
                                   read back that they are gone; an absent label succeeds when the
                                   key state reads consistent
  key-status LABEL                 print active, revoked or unavailable (unavailable never certifies
                                   a revocation), then the label's month-to-date use, if any
  invite                           open a 30-minute, single-use enrollment invitation and print its
                                   link once (a new one supersedes the old); refused once enrolled
  outside-status                   not enrolled, or the enrolled format and whether the hub serves it
  outside-apply                    write the enrolled outside group into the running hub (the same
                                   group boot writes) and wait for it to serve
  outside-remove                   remove the enrollment from the volume and its group from the hub
"""

import contextlib
import fcntl
import hashlib
import http.client
import json
import os
import re
import secrets
import sys
import time

# python3 -I puts no script directory on the path: this folder's modules are named here.
sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import hubconfig  # noqa: E402

LABEL = re.compile(r"[a-z][a-z0-9-]{0,60}")
TOKENS = re.compile(r"[1-9][0-9]{0,11}")
SEAT_GROUP = re.compile(r"[a-z0-9][a-z0-9-]{0,60}-oauth")
LOCK_WAIT_SECONDS = 5
INVITATION_SECONDS = 1800
INVITATION_NAME = "invitation.json"
LIVE_WAIT_SECONDS = 20


class LockBusy(Exception):
    pass


class Expired(Exception):
    pass


class AlreadyEnrolled(Exception):
    pass


class Unavailable(Exception):
    """The key state cannot be read, or does not read consistent: nothing is certified."""


@contextlib.contextmanager
def lock(data_dir, timeout=LOCK_WAIT_SECONDS):
    fd = os.open(os.path.join(data_dir, "admin.lock"), os.O_RDWR | os.O_CREAT | os.O_NOFOLLOW, 0o600)
    try:
        deadline = time.monotonic() + timeout
        while True:
            try:
                fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
                break
            except BlockingIOError:
                if time.monotonic() >= deadline:
                    raise LockBusy()
                time.sleep(0.1)
        yield
    finally:
        os.close(fd)


class Management:
    """The hub's management API on loopback. No response text ever reaches the output."""

    def __init__(self, env):
        self.secret = env.get("CENTRAL_HUB_MANAGEMENT_SECRET", "").strip()
        if not self.secret:
            raise Unavailable("the management secret is not in this environment")
        hub = env.get("CENTRAL_HUB_HUB_URL", "http://127.0.0.1:8317")
        match = re.fullmatch(r"http://(127\.0\.0\.1|localhost|\[::1\]):([0-9]{1,5})/?", hub)
        if not match:
            raise Unavailable("CENTRAL_HUB_HUB_URL is not a loopback http address")
        self.host, self.port = match.group(1).strip("[]"), int(match.group(2))

    def call(self, method, path, body=None, etag=None, bearer=None):
        # A local admin call: bounded so a hung hub cannot hang the command.
        conn = http.client.HTTPConnection(self.host, self.port, timeout=15)
        try:
            headers = {"Authorization": "Bearer " + (bearer or self.secret)}
            data = None
            if body is not None:
                data = json.dumps(body).encode()
                headers["Content-Type"] = "application/json"
            if etag is not None:
                headers["If-Match"] = etag
            conn.request(method, path, data, headers)
            response = conn.getresponse()
            raw = response.read()
            try:
                decoded = json.loads(raw) if raw else None
            except ValueError:
                decoded = None
            return response.status, decoded, response.getheader("ETag")
        except (OSError, http.client.HTTPException):
            raise Unavailable("management did not answer on loopback")
        finally:
            conn.close()

    def get(self, path):
        status, body, etag = self.call("GET", path)
        if status != 200 or not etag:
            raise Unavailable("management GET %s answered %s" % (path, status))
        return body, etag


# ---- box keys ---------------------------------------------------------------------

def key_state(access):
    """The key list and the policies, refused unless they read consistent."""
    if not isinstance(access, dict):
        raise Unavailable("access is not a mapping")
    keys = access.get("api-keys") or []
    policies = access.get("api-key-policies") or {}
    if not isinstance(keys, list) or not all(isinstance(k, str) for k in keys) or not isinstance(policies, dict):
        raise Unavailable("the key list or the policies do not read as the hub writes them")
    if any(key not in keys for key in policies):
        raise Unavailable("a policy belongs to no listed key")
    labels = [p.get("label") for p in policies.values() if isinstance(p, dict)]
    if len(labels) != len(policies):
        raise Unavailable("a policy is not a mapping")
    return keys, policies


def resolve_groups(data_dir, groups):
    out = []
    for group in groups:
        if group == "outside":
            record = hubconfig.read_record(data_dir)
            if record is None:
                raise hubconfig.Refused("no outside endpoint is enrolled, so there is no outside group to allow")
            group = hubconfig.group_name(record["shape"])
        elif not SEAT_GROUP.fullmatch(group):
            raise hubconfig.Refused("a group must be outside or a seat group <provider>-oauth")
        if group not in out:
            out.append(group)
    if not out:
        raise hubconfig.Refused("name at least one group")
    return out


def key_issue(env, data_dir, label, tokens, groups):
    """Issue a key with its label, cap and groups in one change; returns the key after reading all three back."""
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    if not TOKENS.fullmatch(tokens or ""):
        raise hubconfig.Refused("the token cap is not a positive whole number")
    groups = resolve_groups(data_dir, groups)
    policy = {"label": label, "allowed-groups": groups, "monthly-caps": {g: {"tokens": int(tokens)} for g in groups}}
    management = Management(env)
    with lock(data_dir):
        access, etag = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        if any(p.get("label") == label for p in policies.values()):
            raise hubconfig.Refused("the label is in use; revoke it first")
        # The shape the router's kit unwraps on a box: 48 URL-safe characters.
        key = secrets.token_urlsafe(36)
        status, _, _ = management.call("PATCH", "/v8/management/config/access",
                                       {"api-keys": keys + [key], "api-key-policies": {key: policy}}, etag)
        if status != 200:
            raise hubconfig.Refused("the hub refused the change (HTTP %d); no key was issued" % status)
        back, _ = management.get("/v8/management/config/access")
        back_keys, back_policies = key_state(back)
        got = back_policies.get(key) or {}
        caps = got.get("monthly-caps") or {}
        if key not in back_keys or got.get("label") != label or got.get("allowed-groups") != groups or \
                any((caps.get(g) or {}).get("tokens") != int(tokens) for g in groups):
            raise hubconfig.Refused("the read-back does not show the key, its label, groups and cap: "
                                    "run key-revoke %s" % label)
    return key


def key_revoke(env, data_dir, label):
    """Remove the label's key and policy in one change. Returns 'revoked' or 'absent'."""
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    management = Management(env)
    with lock(data_dir):
        access, etag = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        held = [key for key, policy in policies.items() if policy.get("label") == label]
        if not held:
            return "absent"
        if len(held) > 1:
            raise Unavailable("more than one key holds the label")
        key = held[0]
        left = [k for k in keys if k.strip() and k.strip() != key.strip()]
        if not left:
            raise hubconfig.Refused("no other key would remain, and the hub would serve every caller")
        after = dict(access)
        after["api-keys"] = [k for k in keys if k.strip() != key.strip()]
        after["api-key-policies"] = {k: p for k, p in policies.items() if k != key}
        status, _, _ = management.call("PUT", "/v8/management/config/access", after, etag)
        if status != 200:
            raise hubconfig.Refused("the hub refused the change (HTTP %d); nothing was revoked" % status)
        back, _ = management.get("/v8/management/config/access")
        back_keys, back_policies = key_state(back)
        if key in back_keys or any(p.get("label") == label for p in back_policies.values()):
            raise Unavailable("the read-back still shows the label")
    return "revoked"


def key_status(env, label):
    """'active', 'revoked' or 'unavailable', and the label's month-to-date rows."""
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    try:
        management = Management(env)
        access, _ = management.get("/v8/management/config/access")
        _, policies = key_state(access)
    except Unavailable:
        return "unavailable", []
    held = [p for p in policies.values() if p.get("label") == label]
    if len(held) > 1:
        return "unavailable", []
    rows = []
    try:
        status, report, _ = management.call("GET", "/v8/management/observability/usage/client-keys")
        if status == 200 and isinstance(report, dict):
            for row in report.get("rows") or []:
                if isinstance(row, dict) and row.get("label") == label:
                    rows.append({k: row.get(k) for k in ("group", "model", "requests", "input_tokens", "output_tokens",
                                                         "cap_tokens", "share_used", "cap_reached")})
            rows = [dict(r, resets_at=report.get("resets_at")) for r in rows]
    except Unavailable:
        pass
    return ("active" if held else "revoked"), rows


# ---- the enrollment ------------------------------------------------------------------

def invitation_path(data_dir):
    return os.path.join(data_dir, INVITATION_NAME)


def read_invitation(data_dir):
    try:
        fd = os.open(invitation_path(data_dir), os.O_RDONLY | os.O_NOFOLLOW)
    except OSError:
        return None
    try:
        with os.fdopen(fd, encoding="utf-8") as handle:
            invitation = json.load(handle)
    except (OSError, ValueError):
        return None
    if not isinstance(invitation, dict) or not isinstance(invitation.get("digest"), str) or \
            not isinstance(invitation.get("expires"), (int, float)):
        return None
    return invitation


def invitation_open(data_dir):
    if os.path.lexists(hubconfig.record_path(data_dir)):
        return False
    invitation = read_invitation(data_dir)
    return invitation is not None and invitation["expires"] > time.time()


def invitation_valid(data_dir, proof):
    if not invitation_open(data_dir):
        return False
    digest = hashlib.sha256(proof.encode()).hexdigest()
    return secrets.compare_digest(read_invitation(data_dir)["digest"], digest)


def invite(env, data_dir):
    """Open a new invitation (it supersedes any open one); returns the link."""
    public = env.get("CENTRAL_HUB_PUBLIC_URL", "").strip().rstrip("/")
    if not re.fullmatch(r"https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?", public):
        raise hubconfig.Refused("CENTRAL_HUB_PUBLIC_URL is not set to this hub's public origin")
    with lock(data_dir):
        if os.path.lexists(hubconfig.record_path(data_dir)):
            raise AlreadyEnrolled()
        nonce = secrets.token_urlsafe(32)
        hubconfig.write_0600(invitation_path(data_dir), json.dumps(
            {"digest": hashlib.sha256(nonce.encode()).hexdigest(), "expires": time.time() + INVITATION_SECONDS}))
    return public + "/enter#" + nonce


def enroll(env, data_dir, template_dir, proof, record):
    """Save the enrollment once, under the lock, after checking the invitation again; close the link; then put
    the group into the running hub. Returns 'live' or 'pending' (saved; the hub has not served it yet)."""
    with lock(data_dir):
        if not invitation_valid(data_dir, proof):
            raise Expired()
        if os.path.lexists(hubconfig.record_path(data_dir)):
            raise AlreadyEnrolled()
        hubconfig.write_record(data_dir, record)
        os.unlink(invitation_path(data_dir))
    try:
        return apply_outside(env, data_dir, template_dir)
    except (Unavailable, hubconfig.Refused, LockBusy, OSError):
        return "pending"


def strip_indexes(node):
    if isinstance(node, dict):
        return {k: strip_indexes(v) for k, v in node.items() if k not in ("auth-index", "auth_index")}
    if isinstance(node, list):
        return [strip_indexes(v) for v in node]
    return node


def listed_models(management, access):
    """The model ids the hub lists to a key with no policy (the guard key)."""
    keys, policies = key_state(access)
    plain = [k for k in keys if k.strip() and k not in policies]
    if not plain:
        raise Unavailable("no key without a policy to list models with")
    status, body, _ = management.call("GET", "/v1/models", bearer=plain[0])
    if status != 200 or not isinstance(body, dict):
        raise Unavailable("the model list did not answer")
    return [m.get("id") for m in body.get("data") or [] if isinstance(m, dict)]


def serves_outside(management, env):
    access, _ = management.get("/v8/management/config/access")
    prefix = hubconfig.prefix_setting(env) + "/"
    return any(isinstance(name, str) and name.startswith(prefix) for name in listed_models(management, access))


def apply_outside(env, data_dir, template_dir, wait=LIVE_WAIT_SECONDS):
    """Write the enrolled outside group (or its absence) into the running hub, then wait for the model list.
    Returns 'live' (served), 'removed' (no enrollment, nothing served) or 'pending'."""
    record = hubconfig.read_record(data_dir)
    mapping = hubconfig.outside_mapping(template_dir, env, record)
    management = Management(env)
    with lock(data_dir):
        current, etag = management.get("/v8/management/config")
        owned = strip_indexes(current.get("api-keys")) if isinstance(current, dict) else None
        hubconfig.check_owned_mapping(owned, env)
        if (owned or {}) != mapping:
            if mapping:
                status, _, _ = management.call("PUT", "/v8/management/config/api-keys", mapping, etag)
            else:
                status, _, _ = management.call("DELETE", "/v8/management/config/api-keys", None, etag)
            if status != 200:
                raise hubconfig.Refused("the hub refused the outside group (HTTP %d)" % status)
    deadline = time.monotonic() + wait
    while True:
        try:
            if serves_outside(management, env) == bool(mapping):
                return "live" if mapping else "removed"
        except Unavailable:
            pass
        if time.monotonic() >= deadline:
            return "pending"
        time.sleep(0.5)


def outside_status(env, data_dir):
    try:
        record = hubconfig.read_record(data_dir)
    except hubconfig.Refused:
        return "enrollment unreadable: outside.json is not a valid 0600 file of the hub's user"
    try:
        serving = serves_outside(Management(env), env)
    except (Unavailable, hubconfig.Refused):
        serving = None
    if record is None:
        if serving:
            return "not enrolled, but the hub still serves an outside group: run outside-apply"
        return "not enrolled" + ("" if serving is False else " (the hub's model list did not answer)")
    word = {True: "live", False: "not live: run outside-apply (or restart the machine)",
            None: "unknown: the hub's model list did not answer"}[serving]
    return "enrolled (%s, group %s, check %s), %s" % (record["shape"], hubconfig.group_name(record["shape"]),
                                                     hubconfig.record_check(record), word)


def outside_remove(env, data_dir, template_dir):
    with lock(data_dir):
        removed = hubconfig.remove_record(data_dir)
        try:
            os.unlink(invitation_path(data_dir))
        except FileNotFoundError:
            pass
    state = apply_outside(env, data_dir, template_dir)
    return ("removed" if removed else "nothing enrolled") + ("" if state == "removed" else
                                                             "; the hub still serves it: run outside-apply")


# ---- the command line --------------------------------------------------------------------

def main(argv, env):
    data_dir = env.get("CENTRAL_HUB_DATA_DIR", "/data")
    template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", os.path.dirname(os.path.abspath(__file__)))
    os.umask(0o077)
    command, args = (argv[0], argv[1:]) if argv else ("", [])
    try:
        if command == "key-issue" and len(args) >= 3:
            key = key_issue(env, data_dir, args[0], args[1], args[2:])
            print("issued %s: cap %s tokens a month on %s; read back" % (args[0], args[1], ", ".join(
                resolve_groups(data_dir, args[2:]))), file=sys.stderr)
            print(key)
        elif command == "key-revoke" and len(args) == 1:
            print(key_revoke(env, data_dir, args[0]))
        elif command == "key-status" and len(args) == 1:
            state, rows = key_status(env, args[0])
            print(state)
            for row in rows:
                print(json.dumps(row, sort_keys=True))
            return 0 if state != "unavailable" else 3
        elif command == "invite" and not args:
            link = invite(env, data_dir)
            print("invitation open for %d minutes; single use; a new one supersedes it" % (INVITATION_SECONDS // 60),
                  file=sys.stderr)
            print(link)
        elif command == "outside-status" and not args:
            print(outside_status(env, data_dir))
        elif command == "outside-apply" and not args:
            print(apply_outside(env, data_dir, template_dir))
        elif command == "outside-remove" and not args:
            print(outside_remove(env, data_dir, template_dir))
        else:
            print(__doc__.split("Commands:", 1)[1].rstrip(), file=sys.stderr)
            return 2
    except LockBusy:
        print("busy for %d seconds: another admin change or an enrollment holds the lock; nothing changed; "
              "retry" % LOCK_WAIT_SECONDS, file=sys.stderr)
        return 75
    except AlreadyEnrolled:
        print("refused: an outside endpoint is already enrolled (outside-remove first)", file=sys.stderr)
        return 1
    except Unavailable as err:
        print("unavailable: %s; nothing is certified" % err, file=sys.stderr)
        return 3
    except (hubconfig.Refused, OSError) as err:
        print("refused: %s" % err, file=sys.stderr)
        return 1
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:], os.environ))
