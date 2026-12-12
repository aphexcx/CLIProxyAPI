#!/bin/sh
# The central hub's admin road. Run it INSIDE the machine:
#   fly ssh console --app <app> -C '/opt/central-hub/admin.sh <command>'
# It calls management on 127.0.0.1 with CENTRAL_HUB_MANAGEMENT_SECRET from the
# machine's own environment, so the secret never travels on a command line.
#
# Commands:
#   key-count        print how many client keys the hub holds (the guard key counts)
#   key-add          mint a 64-hex box key, append it (PATCH, never PUT), read back
#                    that the count went up by one, and print the key once
#   key-append       append the box key read from stdin (a key revoked and given back)
#   key-delete       delete the box key read from stdin (DELETE ?value=); refuses
#                    when no other usable key would remain
#   get <path>       GET a management path, e.g. /v0/management/anthropic-auth-url
#   post <path>      POST stdin as JSON to a management path
#   put <path>       PUT stdin as JSON to a management path (a PUT replaces a whole list)
#   patch <path>     PATCH stdin as JSON to a management path
#   delete <path>    DELETE a management path, its query included
set -eu
: "${CENTRAL_HUB_MANAGEMENT_SECRET:?the management secret is not in this environment}"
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
  key-add)
    before=$(count)
    key=$(od -An -tx1 -N32 /dev/urandom | tr -d ' \n')
    # PATCH {old, new} appends when old matches no key; a PUT would replace the list.
    call -X PATCH -H 'Content-Type: application/json' \
      -d "{\"old\":\"append-$key\",\"new\":\"$key\"}" "$base/v0/management/api-keys" >/dev/null
    after=$(count)
    if [ "$after" -ne $((before + 1)) ]; then
      echo "key count went from $before to $after, not up by one" >&2
      exit 1
    fi
    echo "key count $before -> $after" >&2
    printf '%s\n' "$key"
    ;;
  key-append)
    read -r key
    [ -n "$key" ] || { echo "no key on stdin" >&2; exit 1; }
    before=$(count)
    call -X PATCH -H 'Content-Type: application/json' \
      -d "{\"old\":\"append-$key\",\"new\":\"$key\"}" "$base/v0/management/api-keys" >/dev/null
    echo "key count $before -> $(count)" >&2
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
    sed -n '2,19p' "$0" >&2
    exit 2
    ;;
esac
