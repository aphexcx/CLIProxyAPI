#!/usr/bin/env python3
"""Run the hub on loopback and the door in front of it (see README.md, "What boot does").

entrypoint.sh execs this as the hub's user once the config has passed its
checks. The hub gets no secret in its environment; the door keeps the
management secret, which it needs to put an enrollment into the running hub.
When either process ends, the other is stopped and this exits non-zero, so
Fly restarts the machine and boot checks everything again: the hub never
serves without its door, and the door never answers for a hub that is gone.
"""

import os
import signal
import subprocess
import sys

# Secrets the hub never needs: it reads everything from its config.
HUB_UNSET = ("CENTRAL_HUB_MANAGEMENT_SECRET",)


def main(env):
    data_dir = env.get("CENTRAL_HUB_DATA_DIR", "/data")
    template_dir = env.get("CENTRAL_HUB_TEMPLATE_DIR", os.path.dirname(os.path.abspath(__file__)))
    hub_bin = env.get("CENTRAL_HUB_BIN", "/usr/local/bin/cli-proxy-api")
    python = env.get("CENTRAL_HUB_PYTHON", sys.executable or "python3")
    hub_env = {k: v for k, v in env.items() if k not in HUB_UNSET}
    # The hub writes no error logs (the config turns them off; boot refuses one that does not).
    hub = subprocess.Popen([hub_bin, "-config", os.path.join(data_dir, "config.yaml")], cwd=data_dir, env=hub_env)
    door = subprocess.Popen([python, "-I", os.path.join(template_dir, "door.py")], cwd=data_dir, env=dict(env))
    children = {hub.pid: ("hub", hub), door.pid: ("door", door)}
    stopping = []

    def stop(signum, _frame):
        stopping.append(signum)
        for _, proc in children.values():
            if proc.poll() is None:
                proc.send_signal(signal.SIGTERM)

    signal.signal(signal.SIGTERM, stop)
    signal.signal(signal.SIGINT, stop)
    while True:
        try:
            pid, status = os.wait()
        except ChildProcessError:
            break
        except InterruptedError:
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
    return 0 if stopping and stopping[0] in (signal.SIGTERM, signal.SIGINT) else 1


if __name__ == "__main__":
    sys.exit(main(os.environ))
