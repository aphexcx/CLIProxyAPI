#!/usr/bin/env python3
"""The central hub's admin road for box keys and the outside endpoint (README.md, "The admin road").

Run it INSIDE the machine, through admin.sh, as the hub's user: it calls
management on 127.0.0.1 with CENTRAL_HUB_MANAGEMENT_SECRET from the machine's
own environment, from its own memory (never on a command line). Every change a
named command makes (keys, the enrollment, the outside group) is made under one
lock (<data dir>/admin.lock) that a command waits for at most five seconds
before it refuses plainly and changes nothing; its access writes are guarded by
the config's ETag (If-Match). The generic post, put, patch and delete take no
lock and no ETag.

Commands:
  key-issue LABEL TOKENS GROUP...  issue a box key with its label, a monthly token cap of TOKENS
                                   on each GROUP, and those groups as the only ones it may use, in
                                   one management change; read all three back; print the key once.
                                   GROUP "outside" is the enrolled outside group; any other group
                                   must be a seat group, "<provider>-oauth".
  key-revoke LABEL                 remove the key issued as LABEL (and the key its policy names) with
                                   its policy in one change, read back that they are gone, and wait
                                   for the running hub to refuse the key; an absent label succeeds
  key-status LABEL                 print active, revoked or unavailable (unavailable never certifies
                                   a revocation), then the label's month-to-date use, if any
  key-count                        print how many client keys the hub holds (the guard key counts)
  key-delete                       delete a key with no label, read from stdin, in one change
  invite                           open a 30-minute, single-use enrollment invitation and print its
                                   link once (a new one supersedes the old); refused once enrolled,
                                   and while any box key allows an outside group
  outside-status                   not enrolled, or the enrolled format and whether the hub serves it
  outside-apply                    write the enrolled outside group into the running hub (the same
                                   group boot writes) and wait for it to serve
  outside-remove                   remove the enrollment from the volume and its group from the hub
  get PATH                         GET a management path; every credential in the answer is <redacted>
                                   (an answer that is not JSON, such as config.yaml, prints only by reveal)
  reveal PATH                      GET a management path with its credentials in the clear
  post|put|patch PATH              send stdin (JSON) to a management path
  delete PATH                      DELETE a management path, its query included
"""

import contextlib
import fcntl
import hashlib
import http.client
import json
import os
import re
import secrets
import stat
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
# Each key key-issue made, by label: the SHA-256 of the key (the hub's own ClientKeyID). It tells a revoked key apart
# from one whose policy a management write removed or relabelled while the key still serves. A revoke the running hub
# has not confirmed yet keeps the key itself there ("revoking"), so status and a second revoke can ask the running hub
# again; once it refuses the key, only its hash stays, marked "revoked".
ISSUED_NAME = hubconfig.ISSUED_NAME
# The credential groups an enrollment fills, in any of its formats.
OUTSIDE_GROUPS = frozenset(shape["group"] for shape in hubconfig.SHAPES.values())
# A field whose value is a credential or an upstream address: a generic read prints it as <redacted>.
SECRET_FIELD = re.compile(r"(?i)(.*[-_])?(api[-_]?keys?|keys?|secret|secret[-_]key|tokens?|access[-_]token|"
                          r"refresh[-_]token|id[-_]token|password|authorization|cookie|bearer|base[-_]?url|"
                          r"proxy[-_]?url)")
REDACTED = "<redacted>"


class LockBusy(Exception):
    pass


class Expired(Exception):
    pass


class AlreadyEnrolled(Exception):
    pass


class Granted(hubconfig.Refused):
    """A box key allows an outside group: a new enrollment would serve it at once, before anyone compared the
    check (README.md, "The one-time enrollment")."""

    def __init__(self, labels):
        super().__init__("box keys still allow an outside group: %s" % ", ".join(labels))
        self.labels = labels


class Unavailable(Exception):
    """The key state cannot be read, or does not read consistent: nothing is certified."""


class Ambiguous(hubconfig.Refused):
    """A label does not name one key alone: two policies carry it, its policy names another key than the one
    key-issue recorded for it, or the recorded key's policy now carries another label. Nothing is revoked or
    certified; the message names the label and the count only."""

    def __init__(self, label, count):
        super().__init__("%d keys or labels disagree over the label %s (two policies carry it, its policy names "
                         "another key than the one issued as it, or that key now carries another label); nothing was "
                         "revoked: settle it by hand (reveal, then one management write)" % (count, label))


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


def wait_until(check, seconds):
    """True once check() is true, polling for at most seconds; a check that cannot read counts as not yet."""
    deadline = time.monotonic() + seconds
    while True:
        try:
            if check():
                return True
        except Unavailable:
            pass
        if time.monotonic() >= deadline:
            return False
        time.sleep(0.5)


class Management:
    """The hub's management API on loopback. No response text ever reaches the output but through redact()."""

    def __init__(self, env):
        self.secret = env.get("CENTRAL_HUB_MANAGEMENT_SECRET", "").strip()
        if not self.secret:
            raise Unavailable("the management secret is not in this environment")
        hub = env.get("CENTRAL_HUB_HUB_URL", "http://127.0.0.1:8317")
        match = re.fullmatch(r"http://(127\.0\.0\.1|localhost|\[::1\]):([0-9]{1,5})/?", hub)
        if not match:
            raise Unavailable("CENTRAL_HUB_HUB_URL is not a loopback http address")
        self.host, self.port = match.group(1).strip("[]"), int(match.group(2))

    def call(self, method, path, body=None, etag=None, bearer=None, data=None, raw=False):
        # A local admin call: bounded so a hung hub cannot hang the command.
        conn = http.client.HTTPConnection(self.host, self.port, timeout=15)
        try:
            headers = {"Authorization": "Bearer " + (bearer or self.secret)}
            if body is not None:
                data = json.dumps(body).encode()
            if data is not None:
                headers["Content-Type"] = "application/json"
            if etag is not None:
                headers["If-Match"] = etag
            conn.request(method, path, data, headers)
            response = conn.getresponse()
            text = response.read()
            if raw:
                return response.status, text, response.getheader("ETag")
            try:
                decoded = json.loads(text) if text else None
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

def key_id(key):
    """The hub's name for a key (ClientKeyID): the hex SHA-256 of the key, trimmed as the hub trims it."""
    return hashlib.sha256(key.strip().encode()).hexdigest()


def key_state(access):
    """The key list and the policies, refused unless they read as the hub writes them. A policy whose key is not
    listed (its key deleted alone by an older road) admits no one: it is returned with the rest, never refused, so
    it can be revoked."""
    if not isinstance(access, dict):
        raise Unavailable("access is not a mapping")
    keys = access.get("api-keys") or []
    policies = access.get("api-key-policies") or {}
    if not isinstance(keys, list) or not all(isinstance(k, str) for k in keys) or not isinstance(policies, dict):
        raise Unavailable("the key list or the policies do not read as the hub writes them")
    if not all(isinstance(p, dict) for p in policies.values()):
        raise Unavailable("a policy is not a mapping")
    return keys, policies


def issued_path(data_dir):
    return os.path.join(data_dir, ISSUED_NAME)


def read_issued(data_dir):
    """{label: {"key": key_id, ...}} for the keys key-issue made; {} before the first. Unavailable when it is not a
    regular file of this user of mode 0600 exactly, or does not parse."""
    try:
        fd = hubconfig.open_regular(issued_path(data_dir))
    except FileNotFoundError:
        return {}
    except OSError:
        raise Unavailable("%s is not a file" % ISSUED_NAME)
    try:
        with os.fdopen(fd, encoding="utf-8") as handle:
            info = os.fstat(handle.fileno())
            if info.st_uid != os.getuid() or stat.S_IMODE(info.st_mode) != 0o600:
                raise Unavailable("%s is not a 0600 file of this user" % ISSUED_NAME)
            issued = json.load(handle)
    except (OSError, ValueError):
        raise Unavailable("%s does not parse" % ISSUED_NAME)
    if not isinstance(issued, dict) or not all(isinstance(v, dict) and isinstance(v.get("key"), str)
                                               for v in issued.values()):
        raise Unavailable("%s is not the issue record" % ISSUED_NAME)
    return issued


def write_issued(data_dir, issued):
    hubconfig.write_0600(issued_path(data_dir), json.dumps(issued, sort_keys=True) + "\n")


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
    """Issue a key with its label, cap and groups in one change. Returns the key and the groups it was issued for,
    after reading all three back. The groups are resolved once, under the lock."""
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    if not TOKENS.fullmatch(tokens or ""):
        raise hubconfig.Refused("the token cap is not a positive whole number")
    management = Management(env)
    with lock(data_dir):
        groups = resolve_groups(data_dir, groups)
        policy = {"label": label, "allowed-groups": groups,
                  "monthly-caps": {g: {"tokens": int(tokens)} for g in groups}}
        access, etag = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        if any(p.get("label") == label for p in policies.values()):
            raise hubconfig.Refused("the label is in use; revoke it first")
        issued = read_issued(data_dir)
        earlier = issued.get(label, {})
        if earlier.get("key") in {key_id(k) for k in keys if k.strip()}:
            raise hubconfig.Refused("a key issued earlier as %s still serves (its policy was removed or relabelled): "
                                    "run key-revoke %s first" % (label, label))
        if earlier.get("revoking"):
            raise hubconfig.Refused("the running hub has not confirmed the revoke of the key issued earlier as %s: "
                                    "run key-revoke %s first" % (label, label))
        # The shape the router's kit unwraps on a box: 48 URL-safe characters.
        key = secrets.token_urlsafe(36)
        # Recorded before the change, so a key the hub took is always on record; taken back unless it saved.
        write_issued(data_dir, dict(issued, **{label: {"key": key_id(key)}}))
        try:
            status, _, _ = management.call("PATCH", "/v8/management/config/access",
                                           {"api-keys": keys + [key], "api-key-policies": {key: policy}}, etag)
        except Unavailable:
            write_issued(data_dir, issued)
            raise Unavailable("the hub did not answer the change, which it may have saved; no key was printed: run "
                              "key-status %s, then key-revoke %s if it says active" % (label, label))
        if status != 200:
            write_issued(data_dir, issued)
            raise hubconfig.Refused("the hub refused the change (HTTP %d); no key was issued" % status)
        back, _ = management.get("/v8/management/config/access")
        back_keys, back_policies = key_state(back)
        got = back_policies.get(key) or {}
        caps = got.get("monthly-caps") or {}
        if key not in back_keys or got.get("label") != label or got.get("allowed-groups") != groups or \
                any((caps.get(g) or {}).get("tokens") != int(tokens) for g in groups):
            raise hubconfig.Refused("the read-back does not show the key, its label, groups and cap: "
                                    "run key-revoke %s" % label)
    return key, groups


def refused_by_running_hub(management, key):
    """True when the running hub (not only its saved file) refuses key."""
    status, _, _ = management.call("GET", "/v1/models", bearer=key)
    return status == 401


def label_holder(keys, policies, label, entry):
    """The one key that answers to label, or None: the key its policy names, or the listed key key-issue recorded
    for it. Ambiguous when the label does not name one key alone (two policies carry it, its policy names another key
    than the recorded one, or the recorded key's policy now carries another label: revoking it would take that
    label's key)."""
    named = [k for k, p in policies.items() if p.get("label") == label]
    identities = {key_id(k) for k in named}
    if entry.get("key"):
        identities.add(entry["key"])
    if len(identities) > 1:
        raise Ambiguous(label, len(identities))
    if named:
        return named[0]
    listed = [k for k in keys if k.strip() and key_id(k) == entry.get("key")]
    if not listed:
        return None
    others = {p.get("label") for k, p in policies.items() if k.strip() == listed[0].strip()} - {label}
    if others:
        raise Ambiguous(label, 1 + len(others))
    return listed[0]


def confirm_revoked(data_dir, label, key):
    """Mark the label's pending revoke of key confirmed: drop the key itself from the record, keep its hash."""
    with lock(data_dir):
        issued = read_issued(data_dir)
        if issued.get(label, {}).get("revoking") == key:
            write_issued(data_dir, dict(issued, **{label: {"key": key_id(key), "revoked": True}}))


def key_revoke(env, data_dir, label):
    """Remove the label's key and policy in one change. Returns 'revoked' or 'absent'.

    The label's key is the one its policy names, or the one key-issue recorded for it (a management write may have
    removed its policy while the key serves); when both name a key and they differ, or two policies carry the label,
    nothing is revoked (Ambiguous). 'revoked' is printed only once the running hub refuses the key; until then the
    door already does (it reads the saved file), the command says unavailable, and the revoke stays pending in the
    record: a second revoke (or key-status) asks the running hub again.
    """
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    management = Management(env)
    with lock(data_dir):
        access, etag = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        issued = read_issued(data_dir)
        entry = issued.get(label) or {}
        holder = label_holder(keys, policies, label, entry)
        if holder is None:
            if entry.get("revoking"):
                pending = entry["revoking"]
            elif entry.get("revoked") is True:
                return "revoked"
            else:
                return "absent"
        else:
            pending = holder.strip()
            if not [k for k in keys if k.strip() and k.strip() != pending]:
                raise hubconfig.Refused("no other key would remain, and the hub would serve every caller")
            after = dict(access)
            after["api-keys"] = [k for k in keys if k.strip() != pending]
            after["api-key-policies"] = {k: p for k, p in policies.items() if k.strip() != pending}
            # Pending before the change: a revoke the hub saved is never left without the key to check it by.
            write_issued(data_dir, dict(issued, **{label: {"key": key_id(pending), "revoking": pending}}))
            status, _, _ = management.call("PUT", "/v8/management/config/access", after, etag)
            if status != 200:
                write_issued(data_dir, issued)
                raise hubconfig.Refused("the hub refused the change (HTTP %d); nothing was revoked" % status)
            back, _ = management.get("/v8/management/config/access")
            back_keys, back_policies = key_state(back)
            if any(k.strip() == pending for k in back_keys) or any(k.strip() == pending for k in back_policies) or \
                    any(p.get("label") == label for p in back_policies.values()):
                raise Unavailable("the read-back still shows the label's key")
    if not wait_until(lambda: refused_by_running_hub(management, pending), LIVE_WAIT_SECONDS):
        raise Unavailable("the revoke is saved and the door refuses the key, but the running hub still accepted it "
                          "after %d s; it stays pending: run key-revoke %s again" % (LIVE_WAIT_SECONDS, label))
    with contextlib.suppress(LockBusy):
        confirm_revoked(data_dir, label, pending)  # else the next status or revoke confirms it
    return "revoked"


def key_status(env, data_dir, label):
    """'active', 'revoked' or 'unavailable', and the label's month-to-date rows.

    'active' when the label's policy names a listed key. 'revoked' only when no listed key is the label's and the
    running hub refuses its key: asked now when the key is at hand (a revoke still pending, or a policy whose key is
    gone from the list), or confirmed by an earlier revoke. Anything else is 'unavailable', and nothing is certified:
    a label never issued here, a key issued as the label that still serves without its policy, more than one key
    answering to the label, a key removed by a management write that no revoke confirmed, or a hub that did not
    answer.
    """
    if not LABEL.fullmatch(label or ""):
        raise hubconfig.Refused("the label is not lower-case letters, digits and '-', starting with a letter")
    try:
        management = Management(env)
        access, _ = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        entry = read_issued(data_dir).get(label) or {}
        holder = label_holder(keys, policies, label, entry)
        listed = {key_id(k) for k in keys if k.strip()}
        named = holder is not None and policies.get(holder, {}).get("label") == label
        if named and key_id(holder) in listed:
            state = "active"
        elif entry.get("key") in listed or (holder is None and not entry):
            state = "unavailable"
        else:
            at_hand = entry.get("revoking") or (holder if named else None)
            if at_hand:
                state = "revoked" if refused_by_running_hub(management, at_hand) else "unavailable"
                if state == "revoked" and entry.get("revoking"):
                    with contextlib.suppress(LockBusy, Unavailable, OSError):
                        confirm_revoked(data_dir, label, entry["revoking"])
            else:
                state = "revoked" if entry.get("revoked") is True else "unavailable"
    except (Unavailable, Ambiguous):
        return "unavailable", []
    rows = []
    if state != "unavailable":
        try:
            status, report, _ = management.call("GET", "/v8/management/observability/usage/client-keys")
            if status == 200 and isinstance(report, dict):
                for row in report.get("rows") or []:
                    if isinstance(row, dict) and row.get("label") == label:
                        rows.append({k: row.get(k) for k in ("group", "model", "requests", "input_tokens",
                                                             "output_tokens", "cap_tokens", "share_used",
                                                             "cap_reached")})
                rows = [dict(r, resets_at=report.get("resets_at")) for r in rows]
        except Unavailable:
            pass
    return state, rows


def key_count(env):
    access, _ = Management(env).get("/v8/management/config/access")
    keys, _ = key_state(access)
    return len(keys)


def key_delete(env, data_dir, key):
    """Delete a key with no label (one an earlier build issued) in one guarded change. Returns 'deleted' or
    'absent'. A labelled key, or one key-issue made, is key-revoke's: its policy must go with it."""
    key = key.strip()
    if not key or any(ch.isspace() for ch in key):
        raise hubconfig.Refused("no key on stdin")
    management = Management(env)
    with lock(data_dir):
        access, etag = management.get("/v8/management/config/access")
        keys, policies = key_state(access)
        labels = [p.get("label") for k, p in policies.items() if k.strip() == key]
        if labels or key_id(key) in {v["key"] for v in read_issued(data_dir).values()}:
            raise hubconfig.Refused("the key was issued with a label: run key-revoke %s, which removes its policy "
                                    "with it" % (labels[0] if labels and isinstance(labels[0], str) else "<label>"))
        if key not in {k.strip() for k in keys}:
            return "absent"
        if not {k.strip() for k in keys if k.strip() and k.strip() != key}:
            raise hubconfig.Refused("no other key would remain, and the hub would serve every caller")
        after = dict(access)
        after["api-keys"] = [k for k in keys if k.strip() != key]
        status, _, _ = management.call("PUT", "/v8/management/config/access", after, etag)
        if status != 200:
            raise hubconfig.Refused("the hub refused the change (HTTP %d); nothing was deleted" % status)
        back, _ = management.get("/v8/management/config/access")
        back_keys, _ = key_state(back)
        if key in {k.strip() for k in back_keys}:
            raise Unavailable("the read-back still shows the key")
    return "deleted"


# ---- the enrollment ------------------------------------------------------------------

def invitation_path(data_dir):
    return os.path.join(data_dir, INVITATION_NAME)


def read_invitation(data_dir):
    try:
        fd = hubconfig.open_regular(invitation_path(data_dir))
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


def open_invitation(data_dir):
    """The open invitation (read once), or None."""
    if os.path.lexists(hubconfig.record_path(data_dir)):
        return None
    invitation = read_invitation(data_dir)
    return invitation if invitation is not None and invitation["expires"] > time.time() else None


def invitation_open(data_dir):
    return open_invitation(data_dir) is not None


def invitation_valid(data_dir, proof):
    invitation = open_invitation(data_dir)
    return invitation is not None and secrets.compare_digest(invitation["digest"],
                                                             hashlib.sha256(proof.encode()).hexdigest())


def outside_grants(data_dir):
    """The labels of the box keys whose policy allows an outside group, from the hub's saved config."""
    try:
        doc = hubconfig.parse(hubconfig.read_shared(os.path.join(data_dir, "config.yaml")), "the saved config")
    except FileNotFoundError:
        return []
    except (OSError, UnicodeDecodeError):
        raise hubconfig.Refused("the saved config cannot be read")
    access = doc.get("access") if isinstance(doc.get("access"), dict) else {}
    policies = access.get("api-key-policies") if isinstance(access.get("api-key-policies"), dict) else {}
    labels = []
    for policy in policies.values():
        groups = policy.get("allowed-groups") if isinstance(policy, dict) else None
        if isinstance(groups, list) and OUTSIDE_GROUPS & {str(g).strip().lower() for g in groups}:
            label = policy.get("label")
            labels.append(label if isinstance(label, str) and LABEL.fullmatch(label) else "(a key with no label)")
    return sorted(labels)


def invite(env, data_dir):
    """Open a new invitation (it supersedes any open one); returns the link."""
    public = env.get("CENTRAL_HUB_PUBLIC_URL", "").strip().rstrip("/")
    if not re.fullmatch(r"https?://[A-Za-z0-9.-]+(:[0-9]{1,5})?", public):
        raise hubconfig.Refused("CENTRAL_HUB_PUBLIC_URL is not set to this hub's public origin")
    with lock(data_dir):
        if os.path.lexists(hubconfig.record_path(data_dir)):
            raise AlreadyEnrolled()
        granted = outside_grants(data_dir)
        if granted:
            raise Granted(granted)
        nonce = secrets.token_urlsafe(32)
        hubconfig.write_0600(invitation_path(data_dir), json.dumps(
            {"digest": hashlib.sha256(nonce.encode()).hexdigest(), "expires": time.time() + INVITATION_SECONDS}))
    return public + "/enter#" + nonce


def enroll(env, data_dir, template_dir, proof, record):
    """Save the enrollment once, under the lock, after checking the invitation again (and that no box key allows
    an outside group); close the link; then put the group into the running hub. Returns 'live' or 'pending'
    (saved; the hub has not served it yet). The saved file and the closed link both reach the disk first."""
    with lock(data_dir):
        if not invitation_valid(data_dir, proof):
            raise Expired()
        if os.path.lexists(hubconfig.record_path(data_dir)):
            raise AlreadyEnrolled()
        granted = outside_grants(data_dir)
        if granted:
            raise Granted(granted)
        hubconfig.write_record(data_dir, record)
        hubconfig.remove_file(invitation_path(data_dir))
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


def served(management, env, mapping):
    """True when the running hub serves what mapping makes: nothing behind the outside prefix for no group; for a
    group, every model it names behind the prefix (at least one model for a Messages group with no list)."""
    access, _ = management.get("/v8/management/config/access")
    prefix = hubconfig.prefix_setting(env) + "/"
    listed = {name for name in listed_models(management, access) if isinstance(name, str) and name.startswith(prefix)}
    if not mapping:
        return not listed
    groups = next(iter(mapping.values()))
    expected = {prefix + (m.get("alias") or m.get("name")) for m in groups[0].get("models") or []
                if isinstance(m, dict) and (m.get("alias") or m.get("name"))}
    return expected <= listed if expected else bool(listed)


def put_outside(management, env, data_dir, template_dir, replace):
    """Under the lock: read the enrollment and the hub's saved group, and write the group the enrollment makes, or
    its absence. Returns (mapping, True) when another group stood in its place and was taken out alone (unless
    replace): until the running hub has dropped it, its models (the same names, it may be) would read as the new
    group's."""
    with lock(data_dir):
        mapping = hubconfig.outside_mapping(template_dir, env, hubconfig.read_record(data_dir))
        current, etag = management.get("/v8/management/config")
        owned = strip_indexes(current.get("api-keys")) if isinstance(current, dict) else None
        hubconfig.check_owned_mapping(owned, env)
        owned = owned or {}
        if owned == mapping:
            return mapping, False
        taking_out = bool(owned) and bool(mapping) and not replace
        if mapping and not taking_out:
            status, _, _ = management.call("PUT", "/v8/management/config/api-keys", mapping, etag)
        else:
            status, _, _ = management.call("DELETE", "/v8/management/config/api-keys", None, etag)
        if status != 200:
            raise hubconfig.Refused("the hub refused the outside group (HTTP %d)" % status)
        return mapping, taking_out


def apply_outside(env, data_dir, template_dir, wait=None):
    """Write the enrolled outside group (or its absence) into the running hub, then wait for the model list.
    Returns 'live' (served), 'removed' (no enrollment, nothing served) or 'pending'."""
    wait = LIVE_WAIT_SECONDS if wait is None else wait
    management = Management(env)
    mapping, taken_out = put_outside(management, env, data_dir, template_dir, replace=False)
    if taken_out:
        if not wait_until(lambda: served(management, env, {}), wait):
            return "pending"
        mapping, _ = put_outside(management, env, data_dir, template_dir, replace=True)
    if wait_until(lambda: served(management, env, mapping), wait):
        return "live" if mapping else "removed"
    return "pending"


def outside_status(env, data_dir):
    template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", os.path.dirname(os.path.abspath(__file__)))
    try:
        record = hubconfig.read_record(data_dir)
    except hubconfig.Refused:
        return "enrollment unreadable: outside.json is not a valid 0600 file of the hub's user"
    try:
        management = Management(env)
        mapping = hubconfig.outside_mapping(template_dir, env, record)
        current, _ = management.get("/v8/management/config")
        owned = strip_indexes(current.get("api-keys")) if isinstance(current, dict) else None
        serving = (owned or {}) == mapping and served(management, env, mapping)
        if record is None:
            serving = not serving  # for no enrollment: does an outside group still serve?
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
        hubconfig.remove_file(invitation_path(data_dir))
    state = apply_outside(env, data_dir, template_dir)
    return ("removed" if removed else "nothing enrolled") + ("" if state == "removed" else
                                                             "; the hub still serves it: run outside-apply")


# ---- generic management calls ------------------------------------------------------------

def credential_values(doc):
    """Every client key a config's access lists (the guard key among them), every key a policy is named by, and the
    management secret as the hub stores it (its hash)."""
    values = set()
    access = doc.get("access") if isinstance(doc, dict) and isinstance(doc.get("access"), dict) else {}
    keys = access.get("api-keys")
    values |= {k.strip() for k in keys if isinstance(k, str)} if isinstance(keys, list) else set()
    policies = access.get("api-key-policies")
    values |= {k.strip() for k in policies if isinstance(k, str)} if isinstance(policies, dict) else set()
    management = doc.get("management") if isinstance(doc, dict) and isinstance(doc.get("management"), dict) else {}
    if isinstance(management.get("secret-key"), str):
        values.add(management["secret-key"].strip())
    return values


def known_secrets(env, data_dir, management):
    """Values that never leave in a generic answer, whatever field or shape holds them: every client key and policy
    key of the saved config and of the hub's access (the guard key among them), the management secret and its stored
    hash, and the enrollment's address, host and key. Unavailable when the saved config cannot be read: without its
    keys, nothing could be redacted by value."""
    values = {env.get("CENTRAL_HUB_MANAGEMENT_SECRET", "").strip()}
    try:
        saved = hubconfig.parse(hubconfig.read_shared(os.path.join(data_dir, "config.yaml")), "the saved config")
    except (OSError, hubconfig.Refused):
        raise Unavailable("the saved config cannot be read, so its keys cannot be redacted (reveal prints the answer "
                          "in the clear)")
    values |= credential_values(saved)
    with contextlib.suppress(Unavailable):
        access, _ = management.get("/v8/management/config/access")
        values |= credential_values({"access": access})
    try:
        record = hubconfig.read_record(data_dir)
    except hubconfig.Refused:
        record = None
    if record:
        base = record["base-url"]
        values |= {record["api-key"], base, base.split("://", 1)[-1].split("/", 1)[0]}
    return sorted((v for v in values if len(v) >= 4), key=len, reverse=True)


def redact(node, name="", values=()):
    """node with every credential shown as <redacted>, at every depth, the root included: the value of any field
    named for one, and any known secret (every client key, the management secret and its hash, the enrollment's
    values) inside any string, a field's name included. A field named by a credential (a policy's key) shows as
    <key N>."""
    if isinstance(node, dict):
        out = {}
        for i, (key, value) in enumerate(node.items(), 1):
            shown = redact(key, "", values) if isinstance(key, str) else key
            if name == "api-key-policies" or shown != key:
                shown = "<key %d>" % i
            out[shown] = redact(value, str(key), values)
        return out
    if isinstance(node, list):
        return [redact(value, name, values) for value in node]
    if isinstance(node, str):
        if SECRET_FIELD.fullmatch(name):
            return REDACTED
        for value in values:
            node = re.sub(re.escape(value), REDACTED, node, flags=re.IGNORECASE)
    return node


def management_call(env, data_dir, method, path, reveal=False):
    """One generic management call (body from stdin for a write); prints the answer, redacted unless reveal.
    Returns the exit code: 0 for a 2xx answer, 1 otherwise. An answer that is not JSON (YAML, text) is printed only
    by reveal: its credentials cannot be told apart field by field."""
    if not path.startswith("/") or any(ch.isspace() for ch in path):
        raise hubconfig.Refused("the path is not a management path")
    data = sys.stdin.read().encode() if method in ("POST", "PUT", "PATCH") else None
    management = Management(env)
    status, text, _ = management.call(method, path, data=data, raw=True)
    try:
        body, is_json = (json.loads(text) if text else None), True
    except ValueError:
        body, is_json = None, False
    if reveal:
        print("reveal: this answer holds credentials in the clear; keep it off every screen share, paste and log",
              file=sys.stderr)
        print(json.dumps(body, indent=2) if is_json else text.decode("utf-8", "replace"))
    elif not is_json:
        print("refused: the answer (HTTP %d) is not JSON, so its credentials cannot be redacted field by field: "
              "read it with reveal %s" % (status, path), file=sys.stderr)
        return 1
    else:
        print(json.dumps(redact(body, "", known_secrets(env, data_dir, management)), indent=2))
    return 0 if 200 <= status < 300 else 1


# ---- the command line --------------------------------------------------------------------

def main(argv, env):
    data_dir = env.get("CENTRAL_HUB_DATA_DIR", "/data")
    template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", os.path.dirname(os.path.abspath(__file__)))
    os.umask(0o077)
    command, args = (argv[0], argv[1:]) if argv else ("", [])
    calls = {"get": "GET", "reveal": "GET", "post": "POST", "put": "PUT", "patch": "PATCH", "delete": "DELETE"}
    try:
        if command == "key-issue" and len(args) >= 3:
            key, groups = key_issue(env, data_dir, args[0], args[1], args[2:])
            print("issued %s: cap %s tokens a month on %s; read back" % (args[0], args[1], ", ".join(groups)),
                  file=sys.stderr)
            print(key)
        elif command == "key-revoke" and len(args) == 1:
            print(key_revoke(env, data_dir, args[0]))
        elif command == "key-status" and len(args) == 1:
            state, rows = key_status(env, data_dir, args[0])
            print(state)
            for row in rows:
                print(json.dumps(row, sort_keys=True))
            return 0 if state != "unavailable" else 3
        elif command == "key-count" and not args:
            print(key_count(env))
        elif command == "key-delete" and not args:
            before = key_count(env)
            print(key_delete(env, data_dir, sys.stdin.read()))
            print("key count %d -> %d" % (before, key_count(env)), file=sys.stderr)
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
        elif command in calls and len(args) == 1:
            return management_call(env, data_dir, calls[command], args[0], reveal=command == "reveal")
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
    except Granted as err:
        print("refused: %s; a new enrollment would serve them at once (a key's outside group is the one enrolled "
              "when it was issued): %s first, then issue new keys once the new enrollment's check is confirmed"
              % (err, "; ".join("key-revoke " + label for label in err.labels)), file=sys.stderr)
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
