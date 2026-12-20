#!/bin/sh
# The central hub's admin road. Run it INSIDE the machine:
#   fly ssh console --app <app> -C '/opt/central-hub/admin.sh <command>'
# It calls management on 127.0.0.1 with CENTRAL_HUB_MANAGEMENT_SECRET from the
# machine's own environment, so the secret never travels on a command line.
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
#   key-delete       delete a key with no label, read from stdin (DELETE ?value=); refuses
#                    when no other usable key would remain
#   invite           open a 30-minute single-use enrollment link and print it once
#   outside-status   whether an outside endpoint is enrolled, its format, and whether it serves
#   outside-apply    put the enrolled outside group into the running hub
#   outside-remove   remove the enrollment and its group
#   get <path>       GET a management path, e.g. /v0/management/anthropic-auth-url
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
base=http://127.0.0.1:8317

call() {
  curl -sS --fail-with-body -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" "$@"
}

count() {
  call "$base/v0/management/api-keys" | python3 -I -c 'import json, sys; print(len(json.load(sys.stdin)["api-keys"]))'
}

case "${1:-}" in
  key-count)
    count
    ;;
  key-issue | key-revoke | key-status | invite | outside-status | outside-apply | outside-remove)
    exec python3 -I "$here/hubadmin.py" "$@"
    ;;
  key-delete)
    read -r key
    [ -n "$key" ] || { echo "no key on stdin" >&2; exit 1; }
    before=$(count)
    # The hub deletes every entry equal to the value after trimming, and skips
    # blank entries: count the usable keys that would remain. The key reaches
    # python on stdin, ahead of the list.
    left=$({ printf '%s\n' "$key"; call "$base/v0/management/api-keys"; } | python3 -I -c '
import json, sys
key = sys.stdin.readline().strip()
keys = json.load(sys.stdin)["api-keys"]
print(len({k.strip() for k in keys if isinstance(k, str) and k.strip() and k.strip() != key}))')
    case "$left" in
      '' | *[!0-9]*) echo "refusing: could not count the keys that would remain" >&2; exit 1 ;;
    esac
    if [ "$left" -lt 1 ]; then
      echo "refusing: no other key would remain, and the hub would serve every caller" >&2
      exit 1
    fi
    call -X DELETE -G --data-urlencode "value=$key" "$base/v0/management/api-keys" >/dev/null
    echo "key count $before -> $(count)" >&2
    ;;
  get)
    call "$base${2:?path}"
    ;;
  post)
    call -X POST -H 'Content-Type: application/json' --data-binary @- "$base${2:?path}"
    ;;
  put)
    call -X PUT -H 'Content-Type: application/json' --data-binary @- "$base${2:?path}"
    ;;
  patch)
    call -X PATCH -H 'Content-Type: application/json' --data-binary @- "$base${2:?path}"
    ;;
  delete)
    call -X DELETE "$base${2:?path}"
    ;;
  *)
    sed -n '2,30p' "$0" >&2
    exit 2
    ;;
esac
