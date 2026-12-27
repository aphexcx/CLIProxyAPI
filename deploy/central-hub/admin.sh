#!/bin/sh
# The central hub's admin road. Run it INSIDE the machine:
#   fly ssh console --app <app> -C '/opt/central-hub/admin.sh <command>'
# Every command runs in hubadmin.py, which calls management on 127.0.0.1
# with CENTRAL_HUB_MANAGEMENT_SECRET from the machine's own environment and
# sends it from its own memory: the secret never travels on a command line.
# Started as root (as fly ssh console is), it runs as the hub's user, so the
# files it writes on the volume are the hub's.
#
# Commands:
#   key-issue LABEL TOKENS GROUP...  issue a box key: its label, a monthly token cap on each
#                    group and those groups only, in one management change; read all three back
#                    and print the key once (hubadmin.py; GROUP "outside" is the enrolled group)
#   key-revoke LABEL revoke the label's key and policy in one change (waits at most 5 s for
#                    another change, then refuses plainly); an absent label succeeds
#   key-status LABEL active, revoked or unavailable, and the label's month-to-date use
#   key-count        print how many client keys the hub holds (the guard key counts)
#   key-delete       delete a key with no label (one an earlier build issued), read from stdin,
#                    in one guarded change; refuses a labelled key (key-revoke it) and refuses
#                    when no other usable key would remain
#   invite           open a 30-minute single-use enrollment link and print it once
#   outside-status   whether an outside endpoint is enrolled, its format, and whether it serves
#   outside-apply    put the enrolled outside group into the running hub
#   outside-remove   remove the enrollment and its group
#   get <path>       GET a management path, every credential in the answer shown as <redacted>
#   reveal <path>    GET a management path with its credentials in the clear (say why first)
#   post <path>      POST stdin as JSON to a management path
#   put <path>       PUT stdin as JSON to a management path (a PUT replaces a whole list)
#   patch <path>     PATCH stdin as JSON to a management path
#   delete <path>    DELETE a management path, its query included
set -eu
: "${CENTRAL_HUB_MANAGEMENT_SECRET:?the management secret is not in this environment}"
if [ "$(id -u)" = 0 ] && [ -n "${CENTRAL_HUB_USER:-}" ]; then
  exec setpriv --reuid="$CENTRAL_HUB_USER" --regid="$CENTRAL_HUB_USER" --init-groups -- sh "$0" "$@"
fi
here=$(cd "$(dirname "$0")" && pwd)

case "${1:-}" in
  key-issue | key-revoke | key-status | key-count | key-delete | invite | outside-status | outside-apply | \
    outside-remove | get | reveal | post | put | patch | delete)
    exec python3 -I "$here/hubadmin.py" "$@"
    ;;
  *)
    sed -n '2,29p' "$0" >&2
    exit 2
    ;;
esac
