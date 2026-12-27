#!/usr/bin/env python3
"""Run the hub on loopback and the door in front of it (see README.md, "What boot does").

entrypoint.sh execs this as the hub's user once the config has passed its
checks. The hub gets no secret in its environment; the door keeps the
management secret, which it needs to put an enrollment into the running hub.
When either process ends, the other is stopped and this exits non-zero, so
Fly restarts the machine and boot checks everything again: the hub never
serves without its door, and the door never answers for a hub that is gone.
A process still running CENTRAL_HUB_STOP_GRACE_SECONDS (default 8) after its
SIGTERM is killed, so one that ignores the signal never holds the machine.
"""

import os
import signal
import subprocess
import sys
import time

# Secrets the hub never needs: it reads everything from its config.
HUB_UNSET = ("CENTRAL_HUB_MANAGEMENT_SECRET",)


class Interrupted(Exception):
    """A stop signal arrived: the loop goes round again with its deadline set."""


def main(env):
    data_dir = env.get("CENTRAL_HUB_DATA_DIR", "/data")
    template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", os.path.dirname(os.path.abspath(__file__)))
    hub_bin = env.get("CENTRAL_HUB_BIN", "/usr/local/bin/cli-proxy-api")
    python = env.get("CENTRAL_HUB_PYTHON", sys.executable or "python3")
    grace = float(env.get("CENTRAL_HUB_STOP_GRACE_SECONDS", "8"))
    hub_env = {k: v for k, v in env.items() if k not in HUB_UNSET}
    # The hub writes no error logs (the config turns them off; boot refuses one that does not).
    hub = subprocess.Popen([hub_bin, "-config", os.path.join(data_dir, "config.yaml")], cwd=data_dir, env=hub_env)
    door = subprocess.Popen([python, "-I", os.path.join(template_dir, "door.py")], cwd=data_dir, env=dict(env))
    children = {hub.pid: ("hub", hub), door.pid: ("door", door)}
    stopping = []

    deadline = []

    def stop(signum, _frame):
        stopping.append(signum)
        if not deadline:
            deadline.append(time.monotonic() + grace)
        for _, proc in children.values():
            if proc.poll() is None:
                proc.send_signal(signal.SIGTERM)

    def on_signal(signum, frame):
        stop(signum, frame)
        # Out of a blocking wait (which Python would otherwise resume), so the grace period is kept.
        raise Interrupted()

    signal.signal(signal.SIGTERM, on_signal)
    signal.signal(signal.SIGINT, on_signal)
    while children:
        try:
            if deadline and time.monotonic() >= deadline[0]:
                # Past the grace period: whatever still runs ignored its SIGTERM.
                for name, proc in children.values():
                    if proc.poll() is None:
                        print("central-hub: the %s did not stop within %g s of SIGTERM; killing it" % (name, grace),
                              flush=True)
                        proc.kill()
            try:
                # While stopping, never block past the grace period; until then, wait for any child.
                pid, status = os.waitpid(-1, os.WNOHANG) if deadline else os.wait()
            except ChildProcessError:
                break
            if pid == 0:
                time.sleep(0.05)
                continue
            if pid not in children:
                continue
            name, ended = children.pop(pid)
            ended.returncode = os.waitstatus_to_exitcode(status)
            if not stopping:
                print("central-hub: the %s ended (status %s); stopping the rest so the machine restarts"
                      % (name, ended.returncode), flush=True)
                # Marked first: the exit status is decided by what stopped the machine.
                stopping.append("ended")
                stop(signal.SIGTERM, None)
        except Interrupted:
            continue
    return 0 if stopping and stopping[0] in (signal.SIGTERM, signal.SIGINT) else 1



if __name__ == "__main__":
    sys.exit(main(os.environ))
