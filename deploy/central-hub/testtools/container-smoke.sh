#!/bin/sh
# Container smoke test of the central hub image, on this machine only: the
# first boot, the key check, management called from outside the container
# (it arrives from the bridge, as Fly's proxy arrives from a private address),
# the keyless OAuth callbacks the public name carries, the admin road inside
# the container on 127.0.0.1, a box key added by PATCH and kept across a
# restart, and refused starts. Dummy values only.
#
# Each check prints PASS or FAIL; the run exits 1 when any check fails.
#
# usage: container-smoke.sh <image> <empty work dir> [host port]
set -eu
image=${1:?image}
work=${2:?an empty work directory}
port=${3:-18900}
name=central-hub-smoke
secret=smoke-management-secret
box_key=$(printf 'smoke-box-key-%s' "$(date +%s)")
checks=0
fails=0
refusals=0

mkdir -p "$work/data"
umask 077
printf 'CENTRAL_HUB_MANAGEMENT_SECRET=%s\n' "$secret" > "$work/env"

say() { printf '%s\n' "$*"; }
code() { curl -s -o /dev/null -w '%{http_code}' "$@"; }
# The status and the error message of a JSON answer (or the start of its body).
answer() {
  curl -s -w '\n%{http_code}' "$@" | python3 -I -c '
import json, sys
body, _, status = sys.stdin.read().rpartition("\n")
try:
    error = json.loads(body)["error"]
    message = error["message"] if isinstance(error, dict) else error
except Exception:
    message = body.strip()[:60]
print(status, message)'
}
inside() { docker exec "$name" sh -c "$1"; }
keys() { inside 'curl -s -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys'; }
key_count() { keys | python3 -I -c 'import json, sys; print(len(json.load(sys.stdin)["api-keys"]))'; }
stop() {
  docker stop "$name" >/dev/null 2>&1 || true
  # --rm removes the container after it stops; wait for that so the name is free.
  i=0
  while docker container inspect "$name" >/dev/null 2>&1 && [ "$i" -lt 100 ]; do
    i=$((i + 1))
    sleep 0.2
  done
}
trap stop EXIT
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
  checks=$((checks + 1))
  if [ "$got" = "$want" ]; then
    say "PASS $label: $got"
  else
    say "FAIL $label: got $got, want $want"
    fails=$((fails + 1))
  fi
}
# A start that must be refused, bounded so that an image that does start
# cannot hang the run. Extra arguments go to docker run.
refused() {
  label=$1
  shift
  refusals=$((refusals + 1))
  docker run --rm --name "$name-refused-$refusals" --env-file "$work/env" -v "$work/data:/data" "$@" "$image" > "$work/refused.log" 2>&1 &
  pid=$!
  i=0
  while kill -0 "$pid" 2>/dev/null && [ "$i" -le 60 ]; do
    i=$((i + 1))
    sleep 0.5
  done
  if kill -0 "$pid" 2>/dev/null; then
    docker stop "$name-refused-$refusals" >/dev/null 2>&1 || true
    wait "$pid" || true
    check "$label" refused "still running after 30 s"
    return
  fi
  if wait "$pid"; then status=0; else status=$?; fi
  if [ "$status" -ne 0 ] && grep -q 'central-hub: refusing to start the hub' "$work/refused.log"; then
    check "$label" refused refused
    say "  $(grep 'central-hub:' "$work/refused.log")"
  else
    check "$label" refused "exit $status"
  fi
}
body='{"model":"claude-sonnet-5-5","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}'
model() { answer -X POST -H 'Content-Type: application/json' "$@" -d "$body" "http://127.0.0.1:$port/v1/messages"; }
# A key the hub accepts while no seat is signed in: the key check passes and
# no credential serves the model.
no_seat='400 unknown provider for model claude-sonnet-5-5'
no_key='401 Missing API key'
bad_key='401 Invalid API key'

say "== first boot"
start
docker logs "$name" 2>&1 | grep 'central-hub:' || true
check "healthz" 200 "$(code "http://127.0.0.1:$port/healthz")"
check "model request with no key" "$no_key" "$(model)"
check "model request with a wrong key" "$bad_key" "$(model -H 'Authorization: Bearer wrong')"
check "management from outside the container, right secret" 403 "$(code -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v0/management/api-keys")"
check "management from outside the container, v8 route" 403 "$(code -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v8/management/config")"
check "control panel route" 404 "$(code "http://127.0.0.1:$port/management.html")"
check "management inside on 127.0.0.1, secret from the environment" 200 "$(inside 'curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys')"
check "management inside on 127.0.0.1, no secret" 401 "$(inside 'curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:8317/v0/management/api-keys')"
check "client keys at first boot (the guard key)" 1 "$(key_count)"
check "PATCH append of a box key inside" 200 "$(inside "curl -s -o /dev/null -w '%{http_code}' -X PATCH -H \"Authorization: Bearer \$CENTRAL_HUB_MANAGEMENT_SECRET\" -H 'Content-Type: application/json' -d '{\"old\":\"no-such-key\",\"new\":\"$box_key\"}' http://127.0.0.1:8317/v0/management/api-keys")"
check "client keys after the PATCH" 2 "$(key_count)"
check "model request with the box key, no seat" "$no_seat" "$(model -H "Authorization: Bearer $box_key")"
check "the hub runs as the user hub" "$(inside 'id -u hub')" "$(inside "awk '/^Uid:/ {print \$2}' /proc/1/status")"
check "config mode" 600 "$(inside 'stat -c %a /data/config.yaml')"
check "secret-key hashed in the saved config" 1 "$(inside 'grep -c "secret-key: .\$2" /data/config.yaml || true')"
check "files on the volume holding the plaintext secret" 0 "$(inside "grep -rlF -- '$secret' /data | wc -l | tr -d ' '")"
check "no previous config after the first boot" absent "$(inside 'test -e /data/config.yaml.prev && echo present || echo absent')"
say "files on the volume: $(inside 'cd /data && find . -maxdepth 2 | sort | tr "\n" " "')"

say "== the public name's keyless OAuth callbacks (known public surface; no sign-in pending)"
cb="http://127.0.0.1:$port"
cb_body='{"provider":"anthropic","state":"none","code":"none"}'
check "GET /v0/management/oauth-callback" "404 unknown or expired state" "$(answer "$cb/v0/management/oauth-callback?provider=anthropic&state=none&code=none")"
check "POST /v0/management/oauth-callback" "404 unknown or expired state" "$(answer -X POST -H 'Content-Type: application/json' -d "$cb_body" "$cb/v0/management/oauth-callback")"
check "GET /v8/management/oauth/callback" "404 unknown or expired state" "$(answer "$cb/v8/management/oauth/callback?provider=anthropic&state=none&code=none")"
check "POST /v8/management/oauth/callback" "404 unknown or expired state" "$(answer -X POST -H 'Content-Type: application/json' -d "$cb_body" "$cb/v8/management/oauth/callback")"
for provider in anthropic codex antigravity; do
  check "GET /$provider/callback (a page that changes nothing)" 200 "$(code "$cb/$provider/callback?state=none&code=none")"
done
for path in /callback /devin/callback; do
  check "GET $path" "400 invalid or expired OAuth callback" "$(answer "$cb$path?state=none&code=none")"
done
check "the callbacks wrote nothing to the auth dir" 0 "$(inside 'find /data/auths -maxdepth 1 -type f ! -name kv.db | wc -l | tr -d " "')"
stop

say "== second boot"
start
docker logs "$name" 2>&1 | grep 'central-hub:' || true
check "box key kept across the restart" 1 "$(inside "grep -c '$box_key' /data/config.yaml")"
check "model request with no key after restart" "$no_key" "$(model)"
check "no previous config after the second boot" absent "$(inside 'test -e /data/config.yaml.prev && echo present || echo absent')"

say "== admin.sh inside the machine"
check "admin.sh key-count" 2 "$(inside '/opt/central-hub/admin.sh key-count')"
minted=$(inside '/opt/central-hub/admin.sh key-add 2>/dev/null')
check "admin.sh key-add printed a 64-hex key" 64 "$(printf '%s' "$minted" | tr -cd '0-9a-f' | wc -c | tr -d ' ')"
check "admin.sh key-count after key-add" 3 "$(inside '/opt/central-hub/admin.sh key-count')"
check "the minted key is accepted from outside, no seat" "$no_seat" "$(model -H "Authorization: Bearer $minted")"
printf '%s\n' "$minted" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete
printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete
check "the deleted key is refused" "$bad_key" "$(model -H "Authorization: Bearer $minted")"
check "admin.sh key-count after two deletes (the guard key)" 1 "$(inside '/opt/central-hub/admin.sh key-count')"
guard=$(keys | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["api-keys"][0])')
check "admin.sh key-delete of the last key refuses" refused "$(printf '%s\n' "$guard" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete >/dev/null 2>&1 && echo deleted || echo refused)"
check "client keys after the refusal (the guard key)" 1 "$(key_count)"
printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-append
check "admin.sh key-append gave the box key back" 2 "$(inside '/opt/central-hub/admin.sh key-count')"
check "the box key given back is accepted, no seat" "$no_seat" "$(model -H "Authorization: Bearer $box_key")"
# The hub deletes every entry equal to the value: with the box key listed
# twice and no other key, key-delete must refuse.
printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-append
printf '%s\n' "$guard" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete
check "client keys with the guard key deleted (the box key twice)" 2 "$(key_count)"
check "admin.sh key-delete refuses when only copies of the key would remain" refused "$(printf '%s\n' "$box_key" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete >/dev/null 2>&1 && echo deleted || echo refused)"
check "client keys after the refusal" 2 "$(key_count)"
check "model request with no key after the refusal" "$no_key" "$(model)"
stop

say "== refused starts"
refused "MANAGEMENT_PASSWORD in the environment" -e MANAGEMENT_PASSWORD=x
refused "a store selector in the environment" -e PGSTORE_DSN=x
# The entrypoint has handed the data dir to the image's user hub, so on a Linux
# host with rootful Docker this shell's user may not write it: a container that
# mounts the same dir writes the fixture, as root. A failed write is a FAIL
# (the refused row then fails too), not the end of the run.
check "the .env fixture written through a container" written "$(docker run --rm --user 0:0 -v "$work/data:/data" --entrypoint sh "$image" -c 'printf "MANAGEMENT_PASSWORD=x\n" > /data/.env && echo written')"
refused "a .env on the volume"

say "== $checks checks, $fails failed"
if [ "$fails" -ne 0 ]; then
  exit 1
fi
