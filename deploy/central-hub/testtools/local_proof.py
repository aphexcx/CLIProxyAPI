#!/usr/bin/env python3
"""The local two-hub proof: a BOX hub whose Claude upstream is a CENTRAL hub.

Everything runs on loopback in --work: two stand-in upstreams (standin.py),
a CENTRAL hub whose config is rendered by this folder's entrypoint and whose
"seats" are a stand-in API-key group, and a BOX hub whose central group is
the CENTRAL hub with the box's own client key. In the seated rows the BOX
also has "its own seat": a second stand-in as an API-key group at a higher
priority than the central group (an OAuth seat cannot be made locally).

Each row is TODAY's behaviour: nothing here changes the hub. Every row
restarts both hubs, so no binding or cooldown carries over from the row
before. A row records what a session sees (a real `claude -p`, when --claude
is given) and what a Messages request shaped as Claude Code's gets from the
BOX: the status, the error text, the seconds, and whether the BOX serves the
next request.

usage: local_proof.py --hub-bin <cli-proxy-api> --work <new dir> --yaml-python <python with PyYAML>
                      [--claude <claude>] [--window 150] [--rows s1,s2,...]
Prints one JSON line per row and writes rows.jsonl and PROOF-rows.md in --work.
"""

import argparse
import http.client
import json
import os
import re
import select
import signal
import socket
import subprocess
import sys
import time
import uuid

HERE = os.path.dirname(os.path.abspath(__file__))
FOLDER = os.path.dirname(HERE)

CENTRAL_PORT, BOX_PORT, OPEN_PORT = 18417, 18317, 18419
CENTRAL_UP_PORT, SEAT_UP_PORT = 18501, 18502
CENTRAL_SECRET = "proof-central-management-secret"
BOX_SECRET = "proof-box-management-secret"
BOX_CLIENT_KEY = "proof-box-client-key"
BOX_KEY_ON_CENTRAL = "proof-box-key-on-central-" + "0" * 39
MODEL = "claude-sonnet-5-5"
FABLE = "claude-fable-5-2"
ADDRESSES = {"central hub": "127.0.0.1:%d" % CENTRAL_PORT, "central upstream": "127.0.0.1:%d" % CENTRAL_UP_PORT}


class Proof:
    def __init__(self, args):
        self.args = args
        self.work = os.path.abspath(args.work)
        self.procs = {}
        self.rows = []

    # ---- processes -------------------------------------------------------

    def path(self, *parts):
        return os.path.join(self.work, *parts)

    def spawn(self, name, argv, cwd):
        log = open(self.path("logs", name + ".log"), "a", encoding="utf-8")
        log.write("\n==== start %s\n" % time.strftime("%H:%M:%S"))
        log.flush()
        self.procs[name] = subprocess.Popen(argv, cwd=cwd, stdout=log, stderr=subprocess.STDOUT,
                                            start_new_session=True)

    def stop(self, name):
        proc = self.procs.pop(name, None)
        if proc is None:
            return
        try:
            os.killpg(proc.pid, signal.SIGTERM)
            proc.wait(timeout=10)
        except (ProcessLookupError, subprocess.TimeoutExpired):
            try:
                os.killpg(proc.pid, signal.SIGKILL)
            except ProcessLookupError:
                pass
            proc.wait()

    def wait_healthy(self, port, seconds=30):
        deadline = time.time() + seconds
        while time.time() < deadline:
            try:
                conn = http.client.HTTPConnection("127.0.0.1", port, timeout=2)
                conn.request("GET", "/healthz")
                if conn.getresponse().status == 200:
                    return
            except OSError:
                pass
            time.sleep(0.25)
        raise RuntimeError("hub on port %d did not come up" % port)

    def start_standins(self):
        for name, port in (("central-upstream", CENTRAL_UP_PORT), ("box-seat", SEAT_UP_PORT)):
            self.spawn("standin-" + name, [sys.executable, "-I", os.path.join(HERE, "standin.py"),
                                           "--port", str(port), "--name", name,
                                           "--log", self.path("logs", "standin-%s.jsonl" % name)], self.work)
        time.sleep(1)

    def control(self, port, **state):
        base = {"mode": "ok", "refuse_models": [], "fail_next": 0, "fail_status": 500}
        base.update(state)
        conn = http.client.HTTPConnection("127.0.0.1", port, timeout=5)
        conn.request("POST", "/_control", body=json.dumps(base), headers={"Content-Type": "application/json"})
        conn.getresponse().read()

    def start_central(self):
        self.spawn("central-hub", [self.args.hub_bin, "-config", self.path("central", "config.yaml"), "--local-model"],
                   self.path("central"))
        self.wait_healthy(CENTRAL_PORT)

    def start_box(self, seated):
        config = self.path("box", "config-seated.yaml" if seated else "config-seatless.yaml")
        self.spawn("box-hub", [self.args.hub_bin, "-config", config, "--local-model"], self.path("box"))
        self.wait_healthy(BOX_PORT)

    def restart(self, seated):
        self.stop("box-hub")
        self.stop("central-hub")
        self.control(CENTRAL_UP_PORT)
        self.control(SEAT_UP_PORT)
        self.start_central()
        self.start_box(seated)

    # ---- configs ---------------------------------------------------------

    def setup(self):
        for sub in ("logs", "central", "box", "box/auths", "open", "open/auths", "claude-home", "claude-cwd"):
            os.makedirs(self.path(sub), exist_ok=True)
        env = {"PATH": os.environ["PATH"], "CENTRAL_HUB_DATA_DIR": self.path("central"),
               "CENTRAL_HUB_TEMPLATE_DIR": FOLDER, "CENTRAL_HUB_PYTHON": self.args.yaml_python,
               "CENTRAL_HUB_PREPARE_ONLY": "1", "CENTRAL_HUB_MANAGEMENT_SECRET": CENTRAL_SECRET}
        out = subprocess.run(["sh", os.path.join(FOLDER, "entrypoint.sh")], env=env, capture_output=True, text=True)
        if out.returncode != 0:
            raise RuntimeError("entrypoint render failed: " + out.stdout + out.stderr)
        text = open(self.path("central", "config.yaml"), encoding="utf-8").read()
        text = text.replace('  host: ""\n', '  host: "127.0.0.1"\n', 1).replace("  port: 8317\n", "  port: %d\n" % CENTRAL_PORT, 1)
        # Locally the central hub's seats are a stand-in API-key group.
        text += ("api-keys:\n  claude:\n    - name: \"central-seats\"\n      base-url: \"http://127.0.0.1:%d\"\n"
                 "      keys:\n        - api-key: \"standin-central-key\"\n" % CENTRAL_UP_PORT)
        with open(self.path("central", "config.yaml"), "w", encoding="utf-8") as handle:
            handle.write(text)
        for seated in (False, True):
            name = "config-seated.yaml" if seated else "config-seatless.yaml"
            with open(self.path("box", name), "w", encoding="utf-8") as handle:
                handle.write(self.box_config(seated))
        with open(self.path("open", "config.yaml"), "w", encoding="utf-8") as handle:
            handle.write(self.box_config(False).replace("  port: %d\n" % BOX_PORT, "  port: %d\n" % OPEN_PORT)
                         .replace('    - "%s"\n' % BOX_CLIENT_KEY, "    []\n").replace("  api-keys:\n    []", "  api-keys: []")
                         .replace(self.path("box", "auths"), self.path("open", "auths")))
        self.start_standins()
        self.start_central()
        # The box key is added the way an admin adds it: PATCH append on loopback.
        status, body = self.manage("PATCH", "/v0/management/api-keys", {"old": "no-such-key", "new": BOX_KEY_ON_CENTRAL})
        if status != 200:
            raise RuntimeError("could not add the box key on the central hub: %s %s" % (status, body))
        self.stop("central-hub")

    def box_config(self, seated):
        seat = ""
        if seated:
            seat = ("    - name: \"seat\"\n      base-url: \"http://127.0.0.1:%d\"\n      priority: 0\n"
                    "      keys:\n        - api-key: \"standin-seat-key\"\n" % SEAT_UP_PORT)
        return """config-version: 8
server:
  host: "127.0.0.1"
  port: %(port)d
management:
  allow-remote: false
  secret-key: "%(secret)s"
access:
  api-keys:
    - "%(client)s"
routing:
  strategy: "round-robin"
  session-affinity: true
  session-affinity-ttl: "1h"
  retry:
    request-retry: 3
    max-retry-interval: 30
oauth:
  auth-dir: "%(auth)s"
requests:
  passthrough-headers: true
  tls-handshake-timeout-seconds: 10
observability:
  logs:
    debug: false
    logging-to-file: false
    error-logs-max-files: 10
    request-log: false
  usage:
    usage-statistics-enabled: true
upstream:
  claude:
    quota:
      enabled: true
      poll-interval: "5m"
      fable-reserve-week-left-percent: 0
api-keys:
  claude:
%(seat)s    - name: "central"
      base-url: "http://127.0.0.1:%(central)d"
      priority: -1
      keys:
        - api-key: "%(boxkey)s"
""" % {"port": BOX_PORT, "secret": BOX_SECRET, "client": BOX_CLIENT_KEY, "auth": self.path("box", "auths"),
       "seat": seat, "central": CENTRAL_PORT, "boxkey": BOX_KEY_ON_CENTRAL}

    def manage(self, method, path, body=None):
        conn = http.client.HTTPConnection("127.0.0.1", CENTRAL_PORT, timeout=10)
        headers = {"Authorization": "Bearer " + CENTRAL_SECRET}
        data = None
        if body is not None:
            data = json.dumps(body)
            headers["Content-Type"] = "application/json"
        conn.request(method, path, body=data, headers=headers)
        resp = conn.getresponse()
        return resp.status, resp.read().decode(errors="replace")

    # ---- requests --------------------------------------------------------

    def raw(self, session, model=MODEL, window=20.0, port=None, key=BOX_CLIENT_KEY):
        """A Messages request shaped as Claude Code's, streamed; returns what the BOX did."""
        # Read at call time: --port-offset moves BOX_PORT after this module loads.
        port = BOX_PORT if port is None else port
        body = {
            "model": model, "max_tokens": 64, "stream": True,
            "system": [{"type": "text", "text": "You are Claude Code, Anthropic's official CLI for Claude."}],
            "messages": [{"role": "user", "content": "Reply with one word."}],
            "metadata": {"user_id": "user_proof_account__session_" + session},
        }
        headers = {"Host": "127.0.0.1:%d" % port, "Content-Type": "application/json",
                   "anthropic-version": "2023-06-01",
                   "anthropic-beta": "claude-code-20250219,interleaved-thinking-2025-05-14",
                   "User-Agent": "claude-cli/2.1.346 (external, cli)", "x-app": "cli",
                   "X-Claude-Code-Session-Id": session, "Connection": "close"}
        if key:
            headers["Authorization"] = "Bearer " + key
        payload = json.dumps(body).encode()
        headers["Content-Length"] = str(len(payload))
        request = ("POST /v1/messages?beta=true HTTP/1.1\r\n" +
                   "".join("%s: %s\r\n" % item for item in headers.items()) + "\r\n").encode() + payload
        start = time.time()
        result = {"status": None, "seconds": None, "text": "", "first_byte": None}
        data, ended = b"", ""
        try:
            sock = socket.create_connection(("127.0.0.1", port), timeout=5)
            sock.sendall(request)
            while True:
                remaining = window - (time.time() - start)
                if remaining <= 0:
                    ended = " [no more bytes within %.0f s]" % window if data else "[no status line within %.0f s]" % window
                    break
                readable, _, _ = select.select([sock], [], [], min(remaining, 1.0))
                if not readable:
                    continue
                chunk = sock.recv(65536)
                if not chunk:
                    break
                if result["first_byte"] is None:
                    result["first_byte"] = round(time.time() - start, 2)
                data += chunk
            sock.close()
        except OSError as err:
            ended = "[%s: %s]" % (type(err).__name__, err)
        result["seconds"] = round(time.time() - start, 2)
        head, _, rest = data.partition(b"\r\n\r\n")
        status_line = head.split(b"\r\n", 1)[0].decode(errors="replace")
        if status_line.startswith("HTTP/"):
            result["status"] = int(status_line.split()[1])
        if b"transfer-encoding: chunked" in head.lower():
            rest = dechunk(rest)
        text = rest.decode(errors="replace") + ended
        if not data and not ended:
            text = "[connection closed with no response]"
        result["served_by"] = served_by(text)
        result["text"] = summarize(text)
        return result

    def claude(self, session, prompt, resume=False, model=MODEL):
        if not self.args.claude:
            return None
        env = {"PATH": os.environ["PATH"], "HOME": self.path("claude-home"),
               "CLAUDE_CONFIG_DIR": self.path("claude-home"),
               "ANTHROPIC_BASE_URL": "http://127.0.0.1:%d" % BOX_PORT, "ANTHROPIC_AUTH_TOKEN": BOX_CLIENT_KEY,
               "CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC": "1", "DISABLE_AUTOUPDATER": "1",
               "DISABLE_TELEMETRY": "1", "DISABLE_ERROR_REPORTING": "1"}
        argv = [self.args.claude, "-p", prompt, "--model", model, "--tools", "", "--strict-mcp-config",
                "--setting-sources", ""]
        argv += ["--resume", session] if resume else ["--session-id", session]
        start = time.time()
        try:
            out = subprocess.run(argv, cwd=self.path("claude-cwd"), env=env, capture_output=True, text=True,
                                 timeout=self.args.window)
            text = (out.stdout + out.stderr).strip()
            code = out.returncode
        except subprocess.TimeoutExpired as err:
            text = ((err.stdout or b"").decode(errors="replace") if isinstance(err.stdout, bytes) else (err.stdout or ""))
            text = text.strip() + " [no answer within %d s; killed]" % self.args.window
            code = None
        return {"exit": code, "seconds": round(time.time() - start, 2), "served_by": served_by(text),
                "text": summarize(text)}

    def until_served(self, session, limit=None):
        """Seconds until the BOX serves again after a fault is lifted, and the last answer before."""
        limit = self.args.recovery_limit if limit is None else limit
        start, last = time.time(), None
        while time.time() - start < limit:
            got = self.raw(session, window=10)
            if got["status"] == 200 and got["served_by"]:
                return {"seconds": round(time.time() - start, 2), "served_by": got["served_by"]}
            last = {"status": got["status"], "text": got["text"][:200]}
            time.sleep(2)
        return {"seconds": None, "note": "not served within %d s" % limit, "last": last}

    def mark(self):
        """Where the BOX's logs stand now, so leaks() reads only what a row adds."""
        try:
            size = os.path.getsize(self.path("logs", "box-hub.log"))
        except OSError:
            size = 0
        return time.time(), size

    def leaks(self, since):
        """Which of the two addresses appear in what the BOX logged since `since` (from mark())."""
        started, offset = since
        found = {}
        for label, address in ADDRESSES.items():
            hits = []
            for root, _, files in os.walk(self.path("box")):
                for name in files:
                    full = os.path.join(root, name)
                    if name.endswith(".yaml") or os.path.getmtime(full) < started:
                        continue
                    try:
                        if address in open(full, encoding="utf-8", errors="replace").read():
                            hits.append(os.path.relpath(full, self.work))
                    except OSError:
                        pass
            try:
                with open(self.path("logs", "box-hub.log"), encoding="utf-8", errors="replace") as handle:
                    handle.seek(offset)
                    if address in handle.read():
                        hits.append("logs/box-hub.log")
            except OSError:
                pass
            found[label] = sorted(set(hits))
        return found

    def record(self, row, **fields):
        fields["row"] = row
        fields["at"] = time.strftime("%H:%M:%S")
        self.rows.append(fields)
        line = json.dumps(fields, sort_keys=True)
        print(line, flush=True)
        with open(self.path("rows.jsonl"), "a", encoding="utf-8") as handle:
            handle.write(line + "\n")

    # ---- rows ------------------------------------------------------------

    def fault(self, kind):
        """Apply one central-side fault; returns a function that lifts it."""
        if kind == "stopped":
            self.stop("central-hub")
            return self.start_central
        if kind == "revoked":
            status, _ = self.manage("DELETE", "/v0/management/api-keys?value=" + BOX_KEY_ON_CENTRAL)
            assert status == 200, status
            return lambda: self.manage("PATCH", "/v0/management/api-keys", {"old": "no-such-key", "new": BOX_KEY_ON_CENTRAL})
        mode = {"hang": {"mode": "hang"}, "stall": {"mode": "stall"}, "all429": {"mode": "all429"},
                "close": {"mode": "close"}}.get(kind)
        if mode is None and kind.startswith("status"):
            mode = {"mode": "status", "fail_status": int(kind[6:])}
        self.control(CENTRAL_UP_PORT, **mode)
        return lambda: self.control(CENTRAL_UP_PORT)

    def s_row(self, name, kind, seated):
        """s1..s6: one fault on the central side, seatless or with a ready seat."""
        self.restart(seated)
        session = str(uuid.uuid4())
        since = self.mark()
        lift = (lambda: None) if kind == "serving" else self.fault(kind)
        session_view = self.claude(session, "Reply with one word.")
        raw_view = self.raw(str(uuid.uuid4()), window=self.args.raw_window)
        next_view = self.raw(str(uuid.uuid4()), window=20)
        turn2 = self.claude(session, "And again.", resume=True) if seated and session_view else None
        leaks = self.leaks(since) if kind in ("stopped", "hang") else None
        lift()
        recovery = self.until_served(str(uuid.uuid4())) if kind != "serving" else None
        self.record(name, seated=seated, fault=kind, session=session_view, raw=raw_view, next=next_view,
                    turn2=turn2, recovery=recovery, leaks=leaks)

    def bound_row(self, name, kind, settle=65):
        """A session bound to the central group while the seat is ready, then a central fault."""
        self.restart(True)
        session = str(uuid.uuid4())
        self.control(SEAT_UP_PORT, mode="all429")
        turn1 = self.raw(session, window=30)
        self.control(SEAT_UP_PORT)
        time.sleep(settle)
        lift = (lambda: None) if kind == "none" else self.fault(kind)
        turn2 = self.raw(session, window=self.args.raw_window)
        turn3 = self.raw(session, window=30)
        lift()
        self.record(name, fault=kind, note="turn1 with the seat walled (429); seat ready again; waited %d s" % settle,
                    turn1=turn1, turn2=turn2, turn3=turn3)

    def run(self):
        rows = self.args.rows.split(",") if self.args.rows else None
        want = lambda name: rows is None or name in rows
        self.setup()
        series = [("serving", "s1"), ("stopped", "s2"), ("hang", "s3"), ("stall", "s4"), ("revoked", "s5"), ("all429", "s6")]
        for seated in (False, True):
            for kind, name in series:
                label = ("seated-" if seated else "seatless-") + name
                if want(label):
                    self.s_row(label, kind, seated)
        for status in ("status500", "status502", "status503", "status504", "close"):
            label = "seatless-" + status
            if want(label):
                self.restart(False)
                since = self.mark()
                lift = self.fault(status)
                got = self.raw(str(uuid.uuid4()), window=60)
                lift()
                recovery = self.until_served(str(uuid.uuid4()))
                self.record(label, fault=status, raw=got, recovery=recovery, leaks=self.leaks(since))
        if want("r1-cold"):
            self.restart(True)
            self.record("r1-cold", raw=self.raw(str(uuid.uuid4())), note="seat ready, cache cold")
        if want("r2-fable-blocked"):
            self.restart(True)
            self.control(SEAT_UP_PORT, fail_next=1, fail_status=500)
            self.control(CENTRAL_UP_PORT, mode="refuse", refuse_models=["fable"])
            fable = self.raw(str(uuid.uuid4()), model=FABLE, window=self.args.raw_window)
            now = self.raw(str(uuid.uuid4()))
            time.sleep(65)
            later = self.raw(str(uuid.uuid4()))
            self.record("r2-fable-blocked", note="Fable refused by the central upstream; a Fable request (seat fails once with 500) "
                        "then non-Fable cold picks at once and after 65 s",
                        fable=fable, cold_now=now, cold_after_65s=later)
        if want("r4-seat-fails-once"):
            self.restart(True)
            session = str(uuid.uuid4())
            self.control(SEAT_UP_PORT, fail_next=1, fail_status=500)
            turn1 = self.raw(session)
            time.sleep(65)
            turn2 = self.raw(session)
            self.record("r4-seat-fails-once", note="seat answers 500 once; turn 2 of the same session 65 s later",
                        turn1=turn1, turn2=turn2)
        for kind, label in (("none", "r5-walled-then-ready"), ("status503", "r6-bound-central-503"),
                            ("stopped", "r6-bound-central-refused"), ("hang", "r7-bound-central-hang"),
                            ("stall", "r8-bound-central-stall"), ("revoked", "r10-bound-key-revoked")):
            if want(label):
                self.bound_row(label, kind)
        if want("r11-walled-and-central-fails"):
            self.restart(True)
            self.control(SEAT_UP_PORT, mode="all429")
            self.control(CENTRAL_UP_PORT, mode="status", fail_status=503)
            got = self.raw(str(uuid.uuid4()), window=60)
            self.record("r11-walled-and-central-fails", note="seat 429 and central upstream 503", raw=got)
        if want("e0-open-hub"):
            self.spawn("open-hub", [self.args.hub_bin, "-config", self.path("open", "config.yaml"), "--local-model"],
                       self.path("open"))
            self.wait_healthy(OPEN_PORT)
            got = self.raw(str(uuid.uuid4()), port=OPEN_PORT, key=None)
            self.stop("open-hub")
            self.record("e0-open-hub", note="a hub with an empty client-key list, a request with NO key", raw=got)
        if want("h-cloak"):
            self.record("h-cloak", seen=self.cloak_view())

    def cloak_view(self):
        """What each upstream saw: user agents and system-prompt heads, deduplicated."""
        seen = {}
        for name in ("central-upstream", "box-seat"):
            agents, heads = set(), set()
            try:
                for line in open(self.path("logs", "standin-%s.jsonl" % name), encoding="utf-8"):
                    entry = json.loads(line)
                    if entry.get("path") == "messages":
                        agents.add(entry.get("ua", ""))
                        heads.add(entry.get("system_head", ""))
            except OSError:
                pass
            seen[name] = {"user_agents": sorted(agents), "system_heads": sorted(heads)}
        return seen

    def close(self):
        for name in list(self.procs):
            self.stop(name)


def dechunk(data):
    """Decode a chunked body, keeping what arrived when it was cut short."""
    out = b""
    while data:
        size_line, sep, data = data.partition(b"\r\n")
        if not sep:
            break
        try:
            size = int(size_line.split(b";")[0], 16)
        except ValueError:
            break
        if size == 0:
            break
        out += data[:size]
        data = data[size + 2:]
    return out


def served_by(text):
    match = re.search(r"standin (central-upstream|box-seat)", text or "")
    return {"central-upstream": "central", "box-seat": "seat"}.get(match.group(1)) if match else None


def summarize(text):
    """Collapse an SSE stream to its text and errors; keep error bodies whole."""
    if "event:" not in (text or ""):
        return (text or "")[:500]
    parts = []
    for line in text.splitlines():
        if line.startswith("data:"):
            try:
                data = json.loads(line[5:])
            except ValueError:
                continue
            if data.get("type") == "content_block_delta":
                parts.append(data.get("delta", {}).get("text", ""))
            elif data.get("type") == "error":
                parts.append("[error " + json.dumps(data.get("error")) + "]")
    tail = text[text.rfind("["):] if text.rstrip().endswith("]") and "[" in text else ""
    return ("".join(parts) + (" " + tail if tail.startswith("[silence") or tail.startswith("[no more") else ""))[:500]


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--hub-bin", required=True)
    parser.add_argument("--work", required=True)
    parser.add_argument("--yaml-python", required=True)
    parser.add_argument("--claude")
    parser.add_argument("--window", type=int, default=150, help="seconds a claude -p run may take before it is killed")
    parser.add_argument("--raw-window", type=float, default=90, help="seconds a Messages request may take")
    parser.add_argument("--recovery-limit", type=int, default=150,
                        help="seconds to wait for the BOX to serve again after a fault is lifted")
    parser.add_argument("--port-offset", type=int, default=0, help="added to every port, to run proofs side by side")
    parser.add_argument("--rows")
    args = parser.parse_args(argv)
    if args.port_offset:
        for name in ("CENTRAL_PORT", "BOX_PORT", "OPEN_PORT", "CENTRAL_UP_PORT", "SEAT_UP_PORT"):
            globals()[name] += args.port_offset
        ADDRESSES.update({"central hub": "127.0.0.1:%d" % globals()["CENTRAL_PORT"],
                          "central upstream": "127.0.0.1:%d" % globals()["CENTRAL_UP_PORT"]})
    proof = Proof(args)
    try:
        proof.run()
    finally:
        proof.close()


if __name__ == "__main__":
    main(sys.argv[1:])
