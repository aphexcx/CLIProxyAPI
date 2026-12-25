#!/usr/bin/env python3
"""The door proof: the central hub behind its door, on loopback, with the release binary.

Run it INSIDE the built image, as root, the way Fly starts the machine:

    docker run --rm --user 0:0 --add-host standin.test:127.0.0.1 \\
      -v <this folder>/testtools:/t:ro -v <empty dir>:/work \\
      --entrypoint python3 central-hub:local -I /t/door_proof.py --work /work

Everything is on loopback inside the container: a stand-in upstream over TLS
at https://standin.test (a test CA the hub trusts through SSL_CERT_FILE, so an
enrollment keeps its https-only rule), the central hub started by the image's
own entrypoint (hub on 127.0.0.1:8317, door on :8080), box keys issued and
revoked by the image's own admin road, and a BOX hub of the same release whose
only upstream is a Responses entry pointing at the door, the way the router's
kit gives a box its entry. No network beyond loopback, no real key, no real
endpoint.

Checks, one JSON line each (PASS or FAIL):
  pin       the release the image runs
  enroll-*  the enrollment page: served while an invitation is open, refuses a
            loopback address, closes when a newer invitation supersedes it
  shape-*   each outside format (Responses, Chat Completions, Messages): a box
            hub's Responses call reaches the stand-in through the door and the
            central hub, the stand-in sees the outside model name
  r3-*      cp-ai6x R3: model "auto" through the door never reaches the outside
            stand-in; straight at the hub (no door) it does
  f2a-*     cp-tbnf F2(a): an error event with no "type", then the terminal event:
            through the door the caller gets the one fixed error and none of
            the stand-in's text; straight at the hub it does not
  cap-*     PART D: a one-token key gets 200, then 429 with the reset; a hub
            restart keeps the count; a revoked key is refused at once and after
            the restart; a second key is served throughout; the revoke's
            bounded wait, its success on an absent label, and status
            unavailable while the hub is down
Prints the lines, writes <work>/door-proof.jsonl, and exits 1 when any check fails.
"""

import argparse
import datetime
import http.client
import json
import os
import pwd
import re
import signal
import socket
import ssl
import subprocess
import sys
import time

from cryptography import x509
from cryptography.hazmat.primitives import hashes, serialization
from cryptography.hazmat.primitives.asymmetric import ec
from cryptography.x509.oid import NameOID

HERE = os.path.dirname(os.path.abspath(__file__))
FOLDER = "/opt/central-hub"
HUB_BIN = "/usr/local/bin/cli-proxy-api"
SECRET = "proof-central-management-secret"
OUTSIDE_KEY = "proof-outside-key-" + "0" * 24
BOX_CLIENT = "proof-box-client-key"
BOX_SECRET = "proof-box-management-secret"
MODEL = "test-model"
STANDIN = "standin.test"
DOOR, HUB, BOX = 8080, 8317, 18317
ROUTES = {path: {"models": {MODEL: "outside/" + MODEL}} for path in
          ("/v1/responses", "/v1/chat/completions", "/v1/messages")}
ROUTES["/v1/messages"]["headers"] = ["anthropic-version"]
NATIVE = {"responses": "/v1/responses", "chat": "/v1/chat/completions", "messages": "/v1/messages"}
HUB_MODEL = "outside/" + MODEL
BASES = {"responses": "https://%s/v1" % STANDIN, "chat": "https://%s/v1" % STANDIN,
         "messages": "https://%s" % STANDIN}
FIXED = b'event: error\ndata: {"type":"error","message":"Inference unavailable"}\n\n'
FIXED_MESSAGES = (b'event: error\ndata: {"type":"error","error":{"type":"api_error",'
                  b'"message":"Inference unavailable"}}\n\n')
OFFSPEC_TEXT = b"standin off-spec error text"
# Run as the hub's user: stdin to argv[1], 0600, through a temporary name of its own created exclusively.
WRITE_0600 = r"""
import os, secrets, sys
path, text = sys.argv[1], sys.stdin.read()
tmp = "%s.%s.tmp" % (path, secrets.token_hex(8))
fd = os.open(tmp, os.O_WRONLY | os.O_CREAT | os.O_EXCL | os.O_NOFOLLOW, 0o600)
with os.fdopen(fd, "w") as handle:
    handle.write(text)
    handle.flush()
    os.fsync(handle.fileno())
os.replace(tmp, path)
"""


class Proof:
    def __init__(self, work):
        self.work = work
        self.data = os.path.join(work, "central")
        self.rows = []
        self.procs = {}
        self.hub_uid = pwd.getpwnam("hub").pw_uid
        self.hub_gid = pwd.getpwnam("hub").pw_gid
        self.env = {
            "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin", "HOME": "/root",
            "CENTRAL_HUB_DATA_DIR": self.data, "CENTRAL_HUB_USER": "hub",
            "CENTRAL_HUB_MANAGEMENT_SECRET": SECRET, "CENTRAL_HUB_OUTSIDE_MODELS": MODEL,
            "CENTRAL_HUB_DOOR_ROUTES": json.dumps(ROUTES), "CENTRAL_HUB_PUBLIC_URL": "http://127.0.0.1:%d" % DOOR,
            "SSL_CERT_FILE": os.path.join(work, "ca-bundle.pem"),
            # The stand-in runs on loopback: the egress guard lets its one name reach it (443 only).
            "CENTRAL_HUB_EGRESS_LOOPBACK_HOSTS": STANDIN,
        }

    # ---- records ------------------------------------------------------------------

    def check(self, name, ok, **fields):
        row = dict(check=name, result="PASS" if ok else "FAIL", **fields)
        self.rows.append(row)
        line = json.dumps(row, sort_keys=True)
        print(line, flush=True)
        with open(os.path.join(self.work, "door-proof.jsonl"), "a") as handle:
            handle.write(line + "\n")
        return ok

    # ---- the stand-in -----------------------------------------------------------------

    def certs(self):
        """A test CA and a certificate for the stand-in's name; the hub trusts the CA through SSL_CERT_FILE."""
        now = datetime.datetime.now(datetime.timezone.utc)
        ca_key = ec.generate_private_key(ec.SECP256R1())
        ca_name = x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, "door proof test CA")])
        ca = (x509.CertificateBuilder().subject_name(ca_name).issuer_name(ca_name).public_key(ca_key.public_key())
              .serial_number(x509.random_serial_number()).not_valid_before(now - datetime.timedelta(minutes=5))
              .not_valid_after(now + datetime.timedelta(days=1))
              .add_extension(x509.BasicConstraints(ca=True, path_length=None), critical=True)
              .add_extension(x509.SubjectKeyIdentifier.from_public_key(ca_key.public_key()), critical=False)
              .add_extension(x509.KeyUsage(digital_signature=True, key_cert_sign=True, crl_sign=True,
                                           content_commitment=False, key_encipherment=False, data_encipherment=False,
                                           key_agreement=False, encipher_only=False, decipher_only=False),
                             critical=True)
              .sign(ca_key, hashes.SHA256()))
        key = ec.generate_private_key(ec.SECP256R1())
        cert = (x509.CertificateBuilder().subject_name(x509.Name([x509.NameAttribute(NameOID.COMMON_NAME, STANDIN)]))
                .issuer_name(ca_name).public_key(key.public_key()).serial_number(x509.random_serial_number())
                .not_valid_before(now - datetime.timedelta(minutes=5)).not_valid_after(now + datetime.timedelta(days=1))
                .add_extension(x509.SubjectAlternativeName([x509.DNSName(STANDIN)]), critical=False)
                .add_extension(x509.AuthorityKeyIdentifier.from_issuer_public_key(ca_key.public_key()), critical=False)
                .add_extension(x509.ExtendedKeyUsage([x509.oid.ExtendedKeyUsageOID.SERVER_AUTH]), critical=False)
                .sign(ca_key, hashes.SHA256()))
        pem = lambda c: c.public_bytes(serialization.Encoding.PEM)  # noqa: E731
        with open(os.path.join(self.work, "standin.pem"), "wb") as handle:
            handle.write(pem(cert))
        with open(os.path.join(self.work, "standin.key"), "wb") as handle:
            handle.write(key.private_bytes(serialization.Encoding.PEM, serialization.PrivateFormat.PKCS8,
                                           serialization.NoEncryption()))
        with open(os.path.join(self.work, "ca.pem"), "wb") as handle:
            handle.write(pem(ca))
        with open("/etc/ssl/certs/ca-certificates.crt", "rb") as system:
            bundle = system.read()
        with open(self.env["SSL_CERT_FILE"], "wb") as handle:
            handle.write(bundle + b"\n" + pem(ca))
        os.chmod(self.env["SSL_CERT_FILE"], 0o644)

    def spawn(self, name, argv, env=None, cwd=None):
        log = open(os.path.join(self.work, name + ".log"), "a")
        self.procs[name] = subprocess.Popen(argv, env=env or self.env, cwd=cwd or self.work, stdout=log,
                                            stderr=subprocess.STDOUT, start_new_session=True)

    def stop(self, name):
        proc = self.procs.pop(name, None)
        if proc is None:
            return
        try:
            os.killpg(proc.pid, signal.SIGTERM)
            proc.wait(timeout=20)
        except (ProcessLookupError, subprocess.TimeoutExpired):
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.wait()

    def start_standin(self):
        self.spawn("standin", [sys.executable, "-I", os.path.join(HERE, "standin.py"), "--port", "443", "--name",
                               "outside", "--log", os.path.join(self.work, "standin.jsonl"), "--tls-cert",
                               os.path.join(self.work, "standin.pem"), "--tls-key",
                               os.path.join(self.work, "standin.key")])
        self.wait_port(443)

    def standin_control(self, **state):
        base = {"mode": "ok", "refuse_models": [], "fail_next": 0, "fail_status": 500}
        base.update(state)
        context = ssl.create_default_context(cafile=os.path.join(self.work, "ca.pem"))
        conn = http.client.HTTPSConnection(STANDIN, 443, context=context, timeout=10)
        conn.request("POST", "/_control", json.dumps(base), {"Content-Type": "application/json"})
        conn.getresponse().read()
        conn.close()

    def standin_calls(self):
        try:
            with open(os.path.join(self.work, "standin.jsonl")) as handle:
                rows = [json.loads(line) for line in handle]
        except FileNotFoundError:
            return []
        return [r for r in rows if r.get("path") in ("responses", "chat", "messages") and
                not r.get("action", "").endswith("_released")]

    # ---- the central hub ------------------------------------------------------------------

    def wait_port(self, port, seconds=30):
        deadline = time.time() + seconds
        while time.time() < deadline:
            try:
                socket.create_connection(("127.0.0.1", port), timeout=1).close()
                return
            except OSError:
                time.sleep(0.2)
        raise RuntimeError("nothing listens on %d" % port)

    def wait_healthy(self, seconds=60):
        deadline = time.time() + seconds
        while time.time() < deadline:
            try:
                status, _ = self.http(DOOR, "GET", "/healthz")
                if status == 200:
                    return
            except OSError:
                pass
            time.sleep(0.3)
        raise RuntimeError("the door's /healthz did not answer 200")

    def start_central(self):
        self.spawn("central", [os.path.join(FOLDER, "entrypoint.sh")])
        self.wait_healthy()

    def stop_central(self):
        self.stop("central")

    def enroll(self, shape):
        """Save the enrollment the way the door does: outside.json, 0600, written by the hub's user itself. Root
        never writes in the folder the hub's user holds: a name planted there would redirect its write."""
        as_hub = {"user": self.hub_uid, "group": self.hub_gid, "extra_groups": []} if os.getuid() == 0 else {}
        subprocess.run([sys.executable, "-I", "-c", WRITE_0600, os.path.join(self.data, "outside.json")],
                       input=json.dumps({"shape": shape, "base-url": BASES[shape], "api-key": OUTSIDE_KEY}),
                       text=True, check=True, timeout=60, **as_hub)

    def admin(self, *args, stdin=None):
        out = subprocess.run([os.path.join(FOLDER, "admin.sh"), *args], env=self.env, input=stdin,
                             capture_output=True, text=True, timeout=120)
        return out.returncode, out.stdout.strip(), out.stderr.strip()

    def issue(self, label, tokens="1000000"):
        code, key, err = self.admin("key-issue", label, tokens, "outside")
        if code != 0 or not re.fullmatch(r"[A-Za-z0-9_-]{48}", key):
            raise RuntimeError("key-issue %s failed: %s" % (label, err))
        return key

    # ---- requests -------------------------------------------------------------------------

    def http(self, port, method, path, body=None, headers=None):
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=60)
        try:
            data = json.dumps(body).encode() if isinstance(body, (dict, list)) else body
            conn.request(method, path, data, dict(headers or {}, **({"Content-Type": "application/json"}
                                                                   if data is not None else {})))
            response = conn.getresponse()
            return response.status, response.read()
        finally:
            conn.close()

    def call(self, port, path, key, model=MODEL, extra=None):
        """One streamed request in the route's own format; returns (status, body bytes)."""
        if path == "/v1/messages":
            body = {"model": model, "stream": True, "max_tokens": 32,
                    "messages": [{"role": "user", "content": "Reply with one word."}]}
        elif path == "/v1/chat/completions":
            body = {"model": model, "stream": True, "messages": [{"role": "user", "content": "Reply with one word."}]}
        else:
            body = {"model": model, "stream": True, "input": "Reply with one word."}
        body.update(extra or {})
        headers = {"Authorization": "Bearer " + key}
        if path == "/v1/messages":
            headers["anthropic-version"] = "2023-06-01"
        return self.http(port, "POST", path, body, headers)

    # ---- the box hub ----------------------------------------------------------------------

    def start_box(self, box_key, shape="responses"):
        """A box hub of the same release whose one upstream is the door. Its Responses entry is the one the
        router's kit gives a box; for the Chat and Messages formats it gets that format's own entry."""
        box = os.path.join(self.work, "box")
        os.makedirs(os.path.join(box, "auths"), exist_ok=True)
        config = {
            "config-version": 8,
            "server": {"host": "127.0.0.1", "port": BOX},
            "management": {"allow-remote": False, "secret-key": BOX_SECRET, "disable-control-panel": True},
            "access": {"api-keys": [BOX_CLIENT]},
            "oauth": {"auth-dir": os.path.join(box, "auths")},
            "requests": {"passthrough-headers": False},
            "observability": {"logs": {"request-log": False, "logging-to-file": False}},
            "api-keys": {"codex": [{"name": "pm-inference", "base-url": "http://127.0.0.1:%d/v1" % DOOR,
                                    "keys": [{"api-key": box_key}], "request-retry": 0,
                                    "models": [{"name": MODEL, "alias": MODEL,
                                                "thinking": {"levels": ["low", "medium", "high", "xhigh"]}}]}]},
        }
        if shape == "chat":
            config["api-keys"] = {"openai-compatibility": [{
                "name": "pm-inference", "base-url": "http://127.0.0.1:%d/v1" % DOOR, "keys": [{"api-key": box_key}],
                "request-retry": 0, "models": [{"name": MODEL, "alias": MODEL}]}]}
        elif shape == "messages":
            config["api-keys"] = {"claude": [{
                "name": "pm-inference", "base-url": "http://127.0.0.1:%d" % DOOR, "keys": [{"api-key": box_key}],
                "request-retry": 0, "models": [{"name": MODEL, "alias": MODEL}]}]}
        with open(os.path.join(box, "config.yaml"), "w") as handle:
            json.dump(config, handle)
        self.stop("box")
        self.spawn("box", [HUB_BIN, "-config", os.path.join(box, "config.yaml"), "--local-model"], cwd=box,
                   env={"PATH": self.env["PATH"], "HOME": box})
        self.wait_port(BOX)
        deadline = time.time() + 30
        while time.time() < deadline:
            status, body = self.http(BOX, "GET", "/v1/models", headers={"Authorization": "Bearer " + BOX_CLIENT})
            if status == 200 and MODEL.encode() in body:
                return
            time.sleep(0.3)
        raise RuntimeError("the box hub does not list the model")

    # ---- the proof ------------------------------------------------------------------------

    def run(self):
        os.makedirs(self.data, exist_ok=True)
        self.certs()
        self.start_standin()
        version = subprocess.run([HUB_BIN, "--help"], capture_output=True, text=True).stdout.splitlines()[:1]
        self.check("pin: the image runs release linux-7b17c7d5", bool(version) and "linux-7b17c7d5" in version[0],
                   version=version)
        self.start_central()
        self.enrollment()
        self.shapes()
        self.r3()
        self.f2a()
        self.cap()

    def enrollment(self):
        code, link, err = self.admin("invite")
        proof = link.split("#", 1)[1] if "#" in link else ""
        self.check("enroll: invite prints one link of the public origin", code == 0 and
                   link.startswith(self.env["CENTRAL_HUB_PUBLIC_URL"] + "/enter#") and len(proof) == 43, note=err)
        status, page = self.http(DOOR, "GET", "/enter")
        self.check("enroll: the page is served while the invitation is open", status == 200 and b"@@PUB@@" not in page
                   and b"atob('" in page, status=status)
        code2, link2, _ = self.admin("invite")
        status, body = self.http(DOOR, "POST", "/enter", {"wrapped": "", "iv": "", "payload": ""},
                                 {"Origin": self.env["CENTRAL_HUB_PUBLIC_URL"], "Authorization": "Bearer " + proof})
        self.check("enroll: a newer invitation supersedes the older link", code2 == 0 and status == 410,
                   status=status)
        proof2 = link2.split("#", 1)[1]
        status, body = self.http(DOOR, "POST", "/enter", {"wrapped": "", "iv": "", "payload": ""},
                                 {"Origin": "https://elsewhere.invalid", "Authorization": "Bearer " + proof2})
        self.check("enroll: a save from another origin is refused", status == 403, status=status)
        # A save of the stand-in's own address, sealed as a browser seals it: the name resolves to loopback.
        status, body = self.sealed_save(proof2, BASES["responses"], OUTSIDE_KEY, "responses")
        self.check("enroll: an address that resolves to loopback is refused and nothing is saved",
                   status == 400 and json.loads(body) == {"saved": False, "field": "address"} and
                   not os.path.exists(os.path.join(self.data, "outside.json")), status=status)
        status, _ = self.http(DOOR, "GET", "/enter")
        self.check("enroll: the refusal leaves the link open", status == 200, status=status)
        with open(os.path.join(self.data, "door-access.log"), "rb") as handle:
            log = handle.read()
        self.check("enroll: the access log holds neither the address, the key nor the link",
                   STANDIN.encode() not in log and OUTSIDE_KEY.encode() not in log and proof2.encode() not in log)

    def sealed_save(self, proof, base, key, shape):
        import base64
        from cryptography.hazmat.primitives.asymmetric import padding
        from cryptography.hazmat.primitives.ciphers.aead import AESGCM
        _, page = self.http(DOOR, "GET", "/enter")
        pub = serialization.load_der_public_key(base64.b64decode(re.search(rb"atob\('([^']+)'\)", page).group(1)))
        aes, iv = os.urandom(32), os.urandom(12)
        payload = AESGCM(aes).encrypt(iv, json.dumps({"base": base, "key": key, "shape": shape}).encode(), None)
        wrapped = pub.encrypt(aes, padding.OAEP(mgf=padding.MGF1(hashes.SHA256()), algorithm=hashes.SHA256(),
                                                label=None))
        b64 = lambda b: base64.b64encode(b).decode()  # noqa: E731
        return self.http(DOOR, "POST", "/enter", {"wrapped": b64(wrapped), "iv": b64(iv), "payload": b64(payload)},
                         {"Origin": self.env["CENTRAL_HUB_PUBLIC_URL"], "Authorization": "Bearer " + proof})

    def box_call(self, shape="responses"):
        return self.call(BOX, NATIVE[shape], BOX_CLIENT)

    def shapes(self):
        self.keys = {}
        for index, shape in enumerate(("responses", "chat", "messages")):
            self.enroll(shape)
            if index == 0:
                # The first enrollment goes in at boot, the others by the admin road into the running hub.
                self.stop_central()
                self.start_central()
                state = "boot"
            else:
                code, state, err = self.admin("outside-apply")
            code, status_line, _ = self.admin("outside-status")
            self.check("shape-%s: the outside group serves (%s)" % (shape, state),
                       state in ("boot", "live") and "live" in status_line, status=status_line)
            key = self.issue("box-" + shape)
            self.keys[shape] = key
            self.start_box(key, shape)
            before = len(self.standin_calls())
            status, body = self.box_call(shape)
            calls = self.standin_calls()[before:]
            entry = {"responses": "Responses entry (the kit's)", "chat": "Chat entry",
                     "messages": "Messages entry"}[shape]
            self.check("shape-%s: a box hub's %s reaches the stand-in through the door and the central hub"
                       % (shape, entry), status == 200 and b"standin outside" in body and
                       b"served " + MODEL.encode() in body and FIXED not in body and FIXED_MESSAGES not in body and
                       len(calls) == 1 and calls[0]["path"] == shape and calls[0]["model"] == MODEL, status=status,
                       standin=[(c["path"], c["model"]) for c in calls], body=body[-300:].decode(errors="replace"))
            if shape != "responses":
                # The kit's Responses entry against this format: the hub would translate the outside stream.
                self.start_box(key, "responses")
                before = len(self.standin_calls())
                status, body = self.box_call("responses")
                calls = self.standin_calls()[before:]
                self.check("shape-%s: a box hub's Responses entry is refused at the door (the hub would translate)"
                           % shape, status >= 400 and not calls, status=status)
        self.stop("box")

    def r3(self):
        """cp-ai6x R3 on the Responses format: model auto at the door, and straight at the hub."""
        self.enroll("responses")
        self.admin("outside-apply")
        key = self.keys["responses"]
        before = len(self.standin_calls())
        answers = {}
        for path in ("/v1/responses", "/v1/chat/completions", "/v1/messages"):
            for model in ("auto", "auto(high)", "outside/auto"):
                status, _ = self.call(DOOR, path, key, model=model)
                answers["%s %s" % (path, model)] = status
        reached = self.standin_calls()[before:]
        self.check("r3-door: model auto through the door is refused and never reaches the outside stand-in",
                   all(s == 400 for s in answers.values()) and not reached, answers=answers)
        before = len(self.standin_calls())
        status, body = self.call(HUB, "/v1/responses", key, model="auto")
        reached = self.standin_calls()[before:]
        self.check("r3-hub (red without the door): model auto straight at the hub reaches the outside stand-in",
                   status == 200 and len(reached) == 1, status=status,
                   standin=[(c["path"], c["model"]) for c in reached])

    def f2a(self):
        """cp-tbnf F2(a): an error event whose data has no "type", then the terminal event."""
        for shape in ("messages", "responses", "chat"):
            path = NATIVE[shape]
            self.enroll(shape)
            self.admin("outside-apply")
            key = self.keys[shape]
            self.standin_control(mode="offspec")
            fixed = FIXED_MESSAGES if path == "/v1/messages" else FIXED
            terminal = {"/v1/messages": b"message_stop", "/v1/responses": b"response.completed",
                        "/v1/chat/completions": b"[DONE]"}[path]
            status, body = self.call(DOOR, path, key)
            self.check("f2a-door-%s: the caller gets the one fixed error, no terminal event, none of the text" % shape,
                       status == 200 and body.endswith(fixed) and terminal not in body and OFFSPEC_TEXT not in body,
                       status=status, tail=body[-200:].decode(errors="replace"))
            status, body = self.call(HUB, path, key, model=HUB_MODEL)
            # Without the door the caller gets a clean end after the error event, or the endpoint's own error
            # text (the hub names the last upstream error in its refusal once the credential cools down).
            self.check("f2a-hub-%s (red without the door): straight at the hub the caller gets a clean end or the "
                       "endpoint's text" % shape, not body.endswith(fixed) and (terminal in body or
                                                                               OFFSPEC_TEXT in body),
                       status=status, clean_end=terminal in body, text_reaches_caller=OFFSPEC_TEXT in body,
                       tail=body[-200:].decode(errors="replace"))
            self.start_box(key, shape)
            status, body = self.box_call(shape)
            self.check("f2a-box-%s: a box hub's call in this format never ends as a clean answer" % shape,
                       OFFSPEC_TEXT not in body and (status >= 400 or terminal not in body), status=status,
                       tail=body[-200:].decode(errors="replace"))
            self.stop("box")
            if shape == "messages":
                # Why the door passes an outside model only on its own format's route: a Responses call that the
                # hub translates for a Messages endpoint loses the error event and ends as a clean completion.
                status, body = self.call(HUB, "/v1/responses", key, model=HUB_MODEL)
                self.check("f2a-hub-translated (red, refused at the door): a Responses call translated for the "
                           "Messages endpoint ends as response.completed", status == 200 and
                           b"response.completed" in body and OFFSPEC_TEXT not in body, status=status,
                           tail=body[-160:].decode(errors="replace"))
                status, body = self.call(DOOR, "/v1/responses", key)
                self.check("f2a-door-translated: the door refuses that call before the hub", status == 400,
                           status=status)
            self.standin_control(mode="ok")

    def cap(self):
        """PART D on the release binary: the cap, a restart, a revoke and a second key."""
        self.enroll("responses")
        self.admin("outside-apply")
        one = self.issue("cap-one", "1")
        two = self.issue("keep-two")
        three = self.issue("gone-three")
        code, out, _ = self.admin("key-status", "cap-one")
        self.check("cap: key-status reads the new key active", code == 0 and out.splitlines()[0] == "active")
        status, _ = self.call(DOOR, "/v1/responses", one)
        self.check("cap: a one-token key's first call is served", status == 200, status=status)
        time.sleep(1)
        status, body = self.call(DOOR, "/v1/responses", one)
        reset = re.search(rb"monthly cap reached; resets at (\S+Z)", body)
        self.check("cap: its second call is 429 with the reset", status == 429 and reset is not None, status=status,
                   body=body.decode(errors="replace"))
        code, out, _ = self.admin("key-status", "cap-one")
        counted = [json.loads(line) for line in out.splitlines()[1:]]
        self.check("cap: key-status shows the count and the cap reached", code == 0 and counted and
                   counted[0].get("cap_reached") is True and counted[0].get("requests", 0) >= 1, rows=counted)
        for name, key in (("keep-two", two), ("gone-three", three)):
            status, _ = self.call(DOOR, "/v1/responses", key)
            self.check("cap: %s is served before the revoke" % name, status == 200, status=status)
        code, out, _ = self.admin("key-revoke", "gone-three")
        status, _ = self.call(DOOR, "/v1/responses", three)
        self.check("cap: a revoked key is refused at once", code == 0 and out == "revoked" and status == 401,
                   revoke=out, status=status)
        code, out, _ = self.admin("key-status", "gone-three")
        self.check("cap: key-status reads the revoked label revoked (its month's use stays in the meter)",
                   code == 0 and out.splitlines()[0] == "revoked", status=out.splitlines()[0])
        code, out, _ = self.admin("key-revoke", "no-such-label")
        self.check("cap: revoking an absent label succeeds", code == 0 and out == "absent", answer=out)
        # The bounded wait: another holder of the admin lock for longer than five seconds.
        holder = subprocess.Popen([sys.executable, "-I", "-c", (
            "import fcntl, os, sys, time\n"
            "fd = os.open(sys.argv[1], os.O_RDWR | os.O_CREAT, 0o600)\n"
            "fcntl.flock(fd, fcntl.LOCK_EX)\nprint('held', flush=True)\ntime.sleep(9)\n"),
            os.path.join(self.data, "admin.lock")], stdout=subprocess.PIPE, text=True)
        holder.stdout.readline()
        started = time.time()
        code, out, err = self.admin("key-revoke", "keep-two")
        waited = round(time.time() - started, 1)
        holder.wait()
        status, _ = self.call(DOOR, "/v1/responses", two)
        self.check("cap: a revoke behind a held lock waits at most five seconds, refuses plainly, changes nothing",
                   code == 75 and "busy" in err and 4.5 <= waited < 9 and status == 200, exit=code, waited=waited,
                   message=err, status=status)
        # One restart of the hub.
        self.stop_central()
        code, out, _ = self.admin("key-status", "cap-one")
        self.check("cap: key-status says unavailable while the hub is down (never certifies)",
                   code == 3 and out.splitlines()[0] == "unavailable", status=out)
        self.start_central()
        status, body = self.call(DOOR, "/v1/responses", one)
        again = re.search(rb"monthly cap reached; resets at (\S+Z)", body)
        self.check("cap: after the restart the one-token key is 429 again with the same reset",
                   status == 429 and again is not None and reset is not None and again.group(1) == reset.group(1),
                   status=status)
        code, out, _ = self.admin("key-status", "cap-one")
        kept = [json.loads(line) for line in out.splitlines()[1:]]
        self.check("cap: the count is kept over the restart", kept and kept[0].get("requests") ==
                   counted[0].get("requests") and kept[0].get("input_tokens") == counted[0].get("input_tokens"),
                   before=counted, after=kept)
        status, _ = self.call(DOOR, "/v1/responses", three)
        self.check("cap: the revoked key is refused after the restart", status == 401, status=status)
        status, _ = self.call(DOOR, "/v1/responses", two)
        self.check("cap: the second key is served after the restart", status == 200, status=status)
        status, _ = self.call(HUB, "/v1/responses", three)
        self.check("cap: the hub itself refuses the revoked key after the restart", status == 401, status=status)

    def close(self):
        for name in list(self.procs):
            self.stop(name)


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--work", required=True)
    args = parser.parse_args(argv)
    if os.getuid() != 0 or not os.path.exists(HUB_BIN):
        print("run inside the image, as root (see the usage above)", file=sys.stderr)
        return 2
    proof = Proof(os.path.abspath(args.work))
    try:
        proof.run()
    except Exception as err:
        proof.check("the proof ran to its end", False, error="%s: %s" % (type(err).__name__, err))
    finally:
        proof.close()
    fails = [r for r in proof.rows if r["result"] != "PASS"]
    print("== %d checks, %d failed" % (len(proof.rows), len(fails)), flush=True)
    return 1 if fails else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
