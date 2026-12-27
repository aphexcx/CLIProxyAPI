#!/bin/sh
# The central hub's entrypoint (see README.md): prepare the config on the
# volume with hubconfig.py, then run the hub on loopback and the door in
# front of it (supervise.py), as an unprivileged user.
#
# Environment (README.md, "Secrets and settings"):
#   CENTRAL_HUB_MANAGEMENT_SECRET  the management secret (Fly secret; first boot)
#   CENTRAL_HUB_OUTSIDE_PREFIX     the outside group's model prefix (default "outside")
#   CENTRAL_HUB_OUTSIDE_PRIORITY   the outside group's priority (default 1)
#   CENTRAL_HUB_OUTSIDE_MODELS     the outside models (Responses and Chat formats)
#   CENTRAL_HUB_DOOR_ROUTES        the routes and models the door passes (JSON)
#   CENTRAL_HUB_PUBLIC_URL         this hub's public origin (the enrollment link)
#   CENTRAL_HUB_DATA_DIR           the volume (default /data)
#   CENTRAL_HUB_TEMPLATE_DIR       this folder's files (default /opt/central-hub)
#   CENTRAL_HUB_USER               the user the hub runs as when started as root
#   CENTRAL_HUB_PREPARE_ONLY=1     prepare the config and exit (tests)
set -eu

data_dir=${CENTRAL_HUB_DATA_DIR:-/data}
template_dir=${CENTRAL_HUB_TEMPLATE_DIR:-/opt/central-hub}
python=${CENTRAL_HUB_PYTHON:-python3}
hub=${CENTRAL_HUB_BIN:-/usr/local/bin/cli-proxy-api}

# Started as root (Fly mounts the volume root-owned): hand the volume's own
# directory to the hub's user and run the rest of this script as that user.
# Never recursively: everything below it the hub's user wrote itself, and root
# does not walk a tree another user controls.
if [ "$(id -u)" = 0 ] && [ -n "${CENTRAL_HUB_USER:-}" ]; then
  mkdir -p "$data_dir"
  chown "$CENTRAL_HUB_USER:$CENTRAL_HUB_USER" "$data_dir"
  exec setpriv --reuid="$CENTRAL_HUB_USER" --regid="$CENTRAL_HUB_USER" --init-groups -- sh "$0" "$@"
fi

umask 077
"$python" -I "$template_dir/hubconfig.py" --data-dir "$data_dir" --template-dir "$template_dir"

if [ "${CENTRAL_HUB_PREPARE_ONLY:-}" = 1 ]; then
  exit 0
fi

# The hub reads everything it needs from the config and gets no secret; the
# door keeps the management secret (supervise.py).
export CENTRAL_HUB_DATA_DIR="$data_dir" CENTRAL_HUB_TEMPLATE_DIR="$template_dir" CENTRAL_HUB_BIN="$hub" \
  CENTRAL_HUB_PYTHON="$python"
cd "$data_dir"
exec "$python" -I "$template_dir/supervise.py"
