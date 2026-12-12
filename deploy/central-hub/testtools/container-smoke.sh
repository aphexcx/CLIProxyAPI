#!/bin/sh
# Container smoke test of the central hub image, on this machine only: the
# first boot, the key check, management called from outside the container
# (it arrives from the bridge, as Fly's proxy arrives from a private address),
# the admin road inside the container on 127.0.0.1, a box key added by PATCH
# and kept across a restart, and a refused start. Dummy values only.
#
# usage: container-smoke.sh <image> <empty work dir> [host port]
set -eu
image=${1:?image}
work=${2:?an empty work directory}
port=${3:-18900}
name=central-hub-smoke
secret=smoke-management-secret
box_key=$(printf 'smoke-box-key-%s' "$(date +%s)")

mkdir -p "$work/data"
umask 077
printf 'CENTRAL_HUB_MANAGEMENT_SECRET=%s\n' "$secret" > "$work/env"

say() { printf '%s\n' "$*"; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
inside() { docker exec "$name" sh -c "$1"; }
start() {
  docker run -d --rm --name "$name" -p "127.0.0.1:$port:8317" --env-file "$work/env" -v "$work/data:/data" "$image" >/dev/null
  i=0
  until [ "$(code "http://127.0.0.1:$port/healthz")" = 200 ]; do
    i=$((i + 1))
    if [ "$i" -gt 120 ]; then say "FAIL hub did not come up"; docker logs "$name"; exit 1; fi
    sleep 0.5
  done
}
check() {
  label=$1 want=$2 got=$3
  if [ "$got" = "$want" ]; then say "PASS $label: $got"; else say "FAIL $label: got $got, want $want"; fi
}
body='{"model":"claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}'

say "== first boot"
start
docker logs "$name" 2>&1 | grep 'central-hub:' || true
check "healthz" 200 "$(code "http://127.0.0.1:$port/healthz")"
check "model request with no key" 401 "$(code -X POST -H 'Content-Type: application/json' -d "$body" "http://127.0.0.1:$port/v1/messages")"
check "model request with a wrong key" 401 "$(code -X POST -H 'Content-Type: application/json' -H 'Authorization: Bearer wrong' -d "$body" "http://127.0.0.1:$port/v1/messages")"
check "management from outside the container, right secret" 403 "$(code -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v0/management/api-keys")"
check "management from outside the container, v8 route" 403 "$(code -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v8/management/config")"
check "control panel route" 404 "$(code "http://127.0.0.1:$port/management.html")"
# The hub registers the OAuth callback outside the management middleware: it
# answers any caller while management is on. Recorded, not a pass or fail.
say "INFO oauth-callback from outside with no key: GET $(code "http://127.0.0.1:$port/v0/management/oauth-callback?provider=anthropic&state=none&code=none"), POST $(code -X POST -H 'Content-Type: application/json' -d '{"provider":"anthropic","state":"none","code":"none"}' "http://127.0.0.1:$port/v0/management/oauth-callback")"
check "management inside on 127.0.0.1, secret from the environment" 200 "$(inside 'curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys')"
check "management inside on 127.0.0.1, no secret" 401 "$(inside 'curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:8317/v0/management/api-keys')"
say "client keys before: $(inside 'curl -s -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys' | python3 -I -c 'import json,sys; print(len(json.load(sys.stdin)["api-keys"]))')"
check "PATCH append of a box key inside" 200 "$(inside "curl -s -o /dev/null -w '%{http_code}' -X PATCH -H \"Authorization: Bearer \$CENTRAL_HUB_MANAGEMENT_SECRET\" -H 'Content-Type: application/json' -d '{\"old\":\"no-such-key\",\"new\":\"$box_key\"}' http://127.0.0.1:8317/v0/management/api-keys")"
say "client keys after: $(inside 'curl -s -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys' | python3 -I -c 'import json,sys; print(len(json.load(sys.stdin)["api-keys"]))')"
say "model request with the box key and no seat: $(code -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $box_key" -d "$body" "http://127.0.0.1:$port/v1/messages")"
say "hub process: $(inside 'grep ^Uid: /proc/1/status; id hub')"
say "config mode: $(inside 'stat -c %a /data/config.yaml')"
say "secret-key in the saved config: $(inside 'grep -c "secret-key: .\$2" /data/config.yaml') bcrypt line(s); plaintext present: $(inside "grep -c '$secret' /data/config.yaml || true")"
say "files on the volume: $(inside 'cd /data && find . -maxdepth 2 | sort | tr "\n" " "')"
docker stop "$name" >/dev/null

say "== second boot"
start
docker logs "$name" 2>&1 | grep 'central-hub:' || true
check "box key kept across the restart" 1 "$(inside "grep -c '$box_key' /data/config.yaml")"
check "model request with no key after restart" 401 "$(code -X POST -H 'Content-Type: application/json' -d "$body" "http://127.0.0.1:$port/v1/messages")"

say "== admin.sh inside the machine"
check "admin.sh key-count" 2 "$(inside '/opt/central-hub/admin.sh key-count')"
minted=$(inside '/opt/central-hub/admin.sh key-add 2>/dev/null')
check "admin.sh key-add printed a 64-hex key" 64 "$(printf '%s' "$minted" | tr -cd '0-9a-f' | wc -c | tr -d ' ')"
check "admin.sh key-count after key-add" 3 "$(inside '/opt/central-hub/admin.sh key-count')"
check "the minted key is accepted (not 401) from outside" yes "$([ "$(code -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $minted" -d "$body" "http://127.0.0.1:$port/v1/messages")" != 401 ] && echo yes || echo no)"
printf '%s\n' "$minted" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete
printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete
check "the deleted key gets 401" 401 "$(code -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $minted" -d "$body" "http://127.0.0.1:$port/v1/messages")"
check "admin.sh key-count after two deletes (the guard key)" 1 "$(inside '/opt/central-hub/admin.sh key-count')"
check "admin.sh key-delete refuses to empty the list" refused "$(printf 'anything\n' | docker exec -i "$name" /opt/central-hub/admin.sh key-delete >/dev/null 2>&1 && echo deleted || echo refused)"
printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-append
check "admin.sh key-append gave the box key back" 2 "$(inside '/opt/central-hub/admin.sh key-count')"
check "the box key given back is accepted (not 401)" yes "$([ "$(code -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $box_key" -d "$body" "http://127.0.0.1:$port/v1/messages")" != 401 ] && echo yes || echo no)"
docker stop "$name" >/dev/null

say "== MANAGEMENT_PASSWORD in the environment"
if docker run --rm --env-file "$work/env" -e MANAGEMENT_PASSWORD=x -v "$work/data:/data" "$image" > "$work/refused.log" 2>&1; then
  say "FAIL the image started with MANAGEMENT_PASSWORD set"
else
  say "PASS refused: $(grep 'central-hub:' "$work/refused.log")"
fi
