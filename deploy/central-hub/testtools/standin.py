#!/usr/bin/env python3
"""A stand-in Claude Messages upstream for the central hub's proofs.

It answers POST /v1/messages (streaming or not) and /v1/messages/count_tokens
on loopback, and fails on command. It never calls anything; it holds no real
key and accepts any. Each answer names the stand-in (--name), so a proof can
tell which upstream served a request.

Control (loopback, no key):
  GET  /_control            the current mode and request counts
  POST /_control  {"mode": M, "refuse_models": [...], "fail_next": N, "fail_status": S}

Modes:
  ok        answer every request
  refuse    answer 429 for a model containing any of refuse_models, else ok
  all429    answer 429 to every request
  hang      read the request, then send nothing until the client goes away
  stall     send the stream's first chunk, then nothing until the client goes away
  status    answer fail_status (500, 502, 503 or 504) to every request
  close     read the request, then close the connection without a response
fail_next N makes the next N message requests answer fail_status, then the mode applies.

Every request is logged as one JSON line to --log (no bodies, no keys): the
time, path, model, stream flag, user agent, the first characters of the system
prompt, and what the stand-in did.
"""

import argparse
import json
import select
import socket
import sys
import threading
import time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

STATE_LOCK = threading.Lock()
STATE = {"mode": "ok", "refuse_models": [], "fail_next": 0, "fail_status": 500, "count": 0}
HOLD_LIMIT_SECONDS = 1800


def error_body(status):
    kind = {
        429: "rate_limit_error",
        500: "api_error",
        502: "api_error",
        503: "overloaded_error",
        504: "api_error",
    }.get(status, "api_error")
    return {"type": "error", "error": {"type": kind, "message": "stand-in %d" % status}}


def system_head(body):
    system = body.get("system")
    if isinstance(system, list):
        system = " ".join(part.get("text", "") for part in system if isinstance(part, dict))
    if not isinstance(system, str):
        return ""
    return system[:60]


class Handler(BaseHTTPRequestHandler):
    protocol_version = "HTTP/1.1"
    server_version = "standin"

    def log_message(self, fmt, *args):
        pass

    def record(self, **fields):
        fields["t"] = round(time.time(), 3)
        fields["name"] = self.server.name
        line = json.dumps(fields, sort_keys=True)
        with STATE_LOCK:
            with open(self.server.log_path, "a", encoding="utf-8") as handle:
                handle.write(line + "\n")

    def send_json(self, status, payload):
        data = json.dumps(payload).encode()
        self.send_response(status)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(data)))
        self.end_headers()
        self.wfile.write(data)
        self.wfile.flush()

    def read_body(self):
        length = int(self.headers.get("Content-Length") or 0)
        raw = self.rfile.read(length) if length else b""
        try:
            return json.loads(raw or b"{}")
        except ValueError:
            return {}

    def hold_until_gone(self):
        """Wait, sending nothing, until the client closes the connection."""
        sock = self.connection
        deadline = time.time() + HOLD_LIMIT_SECONDS
        while time.time() < deadline:
            readable, _, _ = select.select([sock], [], [], 0.5)
            if readable:
                try:
                    if not sock.recv(1, socket.MSG_PEEK):
                        break
                except OSError:
                    break
        self.close_connection = True
        return round(time.time(), 3)

    def do_GET(self):
        if self.path.startswith("/_control"):
            with STATE_LOCK:
                self.send_json(200, dict(STATE))
            return
        if self.path.startswith("/v1/models"):
            self.send_json(200, {"data": [], "has_more": False})
            return
        self.send_json(404, {"error": "not found"})

    def do_POST(self):
        if self.path.startswith("/_control"):
            update = self.read_body()
            with STATE_LOCK:
                for key in ("mode", "refuse_models", "fail_next", "fail_status"):
                    if key in update:
                        STATE[key] = update[key]
                state = dict(STATE)
            self.send_json(200, state)
            return
        body = self.read_body()
        model = str(body.get("model", ""))
        if self.path.startswith("/v1/messages/count_tokens"):
            self.record(path="count_tokens", model=model, action="ok")
            self.send_json(200, {"input_tokens": 12})
            return
        if not self.path.startswith("/v1/messages"):
            self.send_json(404, {"error": "not found"})
            return
        stream = bool(body.get("stream"))
        with STATE_LOCK:
            STATE["count"] += 1
            mode = STATE["mode"]
            status = int(STATE["fail_status"])
            if STATE["fail_next"] > 0:
                STATE["fail_next"] -= 1
                mode = "status"
            refused = any(m and m in model for m in STATE["refuse_models"])
        info = {
            "path": "messages",
            "model": model,
            "stream": stream,
            "ua": self.headers.get("User-Agent", ""),
            "x_app": self.headers.get("X-App", ""),
            "session": self.headers.get("X-Claude-Code-Session-Id", ""),
            "system_head": system_head(body),
        }
        if mode == "refuse" and refused or mode == "all429":
            self.record(action="429", **info)
            self.send_json(429, error_body(429))
            return
        if mode == "status":
            self.record(action=str(status), **info)
            self.send_json(status, error_body(status))
            return
        if mode == "close":
            self.record(action="close", **info)
            self.close_connection = True
            try:
                self.connection.shutdown(socket.SHUT_RDWR)
            except OSError:
                pass
            return
        if mode == "hang":
            self.record(action="hang", **info)
            gone = self.hold_until_gone()
            self.record(action="hang_released", released=gone, **info)
            return
        text = "standin %s served %s" % (self.server.name, model)
        if not stream:
            self.record(action="ok", **info)
            self.send_json(200, {
                "id": "msg_standin",
                "type": "message",
                "role": "assistant",
                "model": model,
                "content": [{"type": "text", "text": text}],
                "stop_reason": "end_turn",
                "stop_sequence": None,
                "usage": {"input_tokens": 12, "output_tokens": 6},
            })
            return
        self.send_response(200)
        self.send_header("Content-Type", "text/event-stream")
        self.send_header("Cache-Control", "no-cache")
        self.send_header("Connection", "close")
        self.end_headers()
        self.close_connection = True
        start = {"type": "message_start", "message": {
            "id": "msg_standin", "type": "message", "role": "assistant", "model": model,
            "content": [], "stop_reason": None, "stop_sequence": None,
            "usage": {"input_tokens": 12, "output_tokens": 1}}}
        self.event("message_start", start)
        self.event("content_block_start", {"type": "content_block_start", "index": 0,
                                           "content_block": {"type": "text", "text": ""}})
        self.event("content_block_delta", {"type": "content_block_delta", "index": 0,
                                           "delta": {"type": "text_delta", "text": "standin %s " % self.server.name}})
        if mode == "stall":
            self.record(action="stall", **info)
            gone = self.hold_until_gone()
            self.record(action="stall_released", released=gone, **info)
            return
        self.event("content_block_delta", {"type": "content_block_delta", "index": 0,
                                           "delta": {"type": "text_delta", "text": "served %s" % model}})
        self.event("content_block_stop", {"type": "content_block_stop", "index": 0})
        self.event("message_delta", {"type": "message_delta",
                                     "delta": {"stop_reason": "end_turn", "stop_sequence": None},
                                     "usage": {"output_tokens": 6}})
        self.event("message_stop", {"type": "message_stop"})
        self.record(action="ok", **info)

    def event(self, name, payload):
        self.wfile.write(("event: %s\ndata: %s\n\n" % (name, json.dumps(payload))).encode())
        self.wfile.flush()


def main(argv):
    parser = argparse.ArgumentParser(description="stand-in Claude Messages upstream")
    parser.add_argument("--port", type=int, required=True)
    parser.add_argument("--name", required=True)
    parser.add_argument("--log", required=True)
    args = parser.parse_args(argv)
    server = ThreadingHTTPServer(("127.0.0.1", args.port), Handler)
    server.daemon_threads = True
    server.name = args.name
    server.log_path = args.log
    print("standin %s listening on 127.0.0.1:%d" % (args.name, args.port), flush=True)
    server.serve_forever()


if __name__ == "__main__":
    main(sys.argv[1:])
