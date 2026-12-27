#!/bin/sh
# Container smoke test of the central hub image, on this machine only: the
# first boot, the door as the one published port (as Fly publishes only the
# door), the key check at the door, management and every sign-in callback
# refused on the public port, the hub listening on loopback only, the admin
# road inside the container on 127.0.0.1, box keys issued and revoked by
# label and kept across a restart, the enrollment page, and refused starts.
# Dummy values only.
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
checks=0
fails=0
refusals=0

mkdir -p "$work/data"
umask 077
# The door passes one route and one model; nothing is enrolled, so no outside group exists.
{
  printf 'CENTRAL_HUB_MANAGEMENT_SECRET=%s\n' "$secret"
  printf 'CENTRAL_HUB_PUBLIC_URL=http://127.0.0.1:%s\n' "$port"
  printf '%s\n' 'CENTRAL_HUB_DOOR_ROUTES={"/v1/messages":{"models":{"claude-sonnet-5-5":"claude-sonnet-5-5"},"headers":["anthropic-version"]}}'
} > "$work/env"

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
admin() { docker exec "$name" /opt/central-hub/admin.sh "$@"; }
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
  docker run -d --rm --name "$name" -p "127.0.0.1:$port:8080" --env-file "$work/env" -v "$work/data:/data" "$image" >/dev/null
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
body='{"model":"claude-sonnet-5-5","stream":true,"max_tokens":16,"messages":[{"role":"user","content":"hi"}]}'
model() { answer -X POST -H 'Content-Type: application/json' "$@" -d "$body" "http://127.0.0.1:$port/v1/messages"; }
# A key the door passes while no seat is signed in: the hub answers that no
# credential serves the model, and the door gives its own words.
no_seat='400 Inference unavailable'
refused_key='401 Request refused'
not_found='404 Not found'
# Which addresses listen on a port inside the container (from /proc/net).
listening() {
  inside "python3 -I -c '
import socket, struct, sys
port = int(sys.argv[1])
found = set()
for name, family in ((\"/proc/net/tcp\", socket.AF_INET), (\"/proc/net/tcp6\", socket.AF_INET6)):
    for line in open(name).read().splitlines()[1:]:
        local, state = line.split()[1], line.split()[3]
        addr, hexport = local.split(\":\")
        if state != \"0A\" or int(hexport, 16) != port:
            continue
        raw = bytes.fromhex(addr)
        raw = b\"\".join(raw[i:i + 4][::-1] for i in range(0, len(raw), 4))
        found.add(socket.inet_ntop(family, raw))
print(\" \".join(sorted(found)) or \"none\")' $1"
}

say "== first boot"
start
docker logs "$name" 2>&1 | grep 'central-hub' || true
check "healthz through the door" 200 "$(code "http://127.0.0.1:$port/healthz")"
check "the hub listens on loopback only" 127.0.0.1 "$(listening 8317)"
check "the door is the port published" 0.0.0.0 "$(listening 8080)"
check "model request with no key" "$refused_key" "$(model)"
check "model request with a wrong key" "$refused_key" "$(model -H 'Authorization: Bearer wrong')"
check "management from outside, right secret" "$not_found" "$(answer -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v0/management/api-keys")"
check "management from outside, v8 route" "$not_found" "$(answer -H "Authorization: Bearer $secret" "http://127.0.0.1:$port/v8/management/config")"
check "control panel route" "$not_found" "$(answer "http://127.0.0.1:$port/management.html")"
check "model list from outside" "$not_found" "$(answer "http://127.0.0.1:$port/v1/models")"
check "management inside on 127.0.0.1, secret from the environment" 200 "$(inside 'curl -s -o /dev/null -w "%{http_code}" -H "Authorization: Bearer $CENTRAL_HUB_MANAGEMENT_SECRET" http://127.0.0.1:8317/v0/management/api-keys')"
check "management inside on 127.0.0.1, no secret" 401 "$(inside 'curl -s -o /dev/null -w "%{http_code}" http://127.0.0.1:8317/v0/management/api-keys')"
check "client keys at first boot (the guard key)" 1 "$(key_count)"
guard=$(keys | python3 -I -c 'import json, sys; print(json.load(sys.stdin)["api-keys"][0])')
check "the guard key (no label, no cap) is refused at the door" "$refused_key" "$(model -H "Authorization: Bearer $guard")"
box_key=$(admin key-issue smoke-box 1000 claude-oauth 2>/dev/null)
check "admin.sh key-issue printed a 48-character key" 48 "$(printf '%s' "$box_key" | tr -cd 'A-Za-z0-9_-' | wc -c | tr -d ' ')"
check "client keys after key-issue" 2 "$(key_count)"
check "the issued key passes the door and reaches the hub, no seat" "$no_seat" "$(model -H "Authorization: Bearer $box_key")"
check "model auto at the door" "400 Model not served" "$(answer -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $box_key" -d '{"model":"auto","stream":true}' "http://127.0.0.1:$port/v1/messages")"
check "a request that is not streamed" "400 Streamed requests only" "$(answer -X POST -H 'Content-Type: application/json' -H "Authorization: Bearer $box_key" -d '{"model":"claude-sonnet-5-5"}' "http://127.0.0.1:$port/v1/messages")"
check "the supervisor runs as the user hub" "$(inside 'id -u hub')" "$(inside "awk '/^Uid:/ {print \$2}' /proc/1/status")"
check "the hub runs as the user hub" "$(inside 'id -u hub')" "$(inside "for s in /proc/[0-9]*/status; do awk '/^Name:/ {n=\$2} /^Uid:/ {if (n == \"cli-proxy-api\") print \$2}' \$s; done | head -1")"
check "config mode" 600 "$(inside 'stat -c %a /data/config.yaml')"
check "secret-key hashed in the saved config" 1 "$(inside 'grep -c "secret-key: .\$2" /data/config.yaml || true')"
check "files on the volume holding the plaintext secret" 0 "$(inside "grep -rlF -- '$secret' /data | wc -l | tr -d ' '")"
check "no previous config after the first boot" absent "$(inside 'test -e /data/config.yaml.prev && echo present || echo absent')"
check "the door's access log holds no key" 0 "$(inside "grep -cF -- '$box_key' /data/door-access.log || true")"
say "files on the volume: $(inside 'cd /data && find . -maxdepth 2 | sort | tr "\n" " "')"

say "== the sign-in callbacks are not on the public port (no sign-in pending)"
cb="http://127.0.0.1:$port"
cb_body='{"provider":"anthropic","state":"none","code":"none"}'
check "GET /v0/management/oauth-callback" "$not_found" "$(answer "$cb/v0/management/oauth-callback?provider=anthropic&state=none&code=none")"
check "POST /v0/management/oauth-callback" "$not_found" "$(answer -X POST -H 'Content-Type: application/json' -d "$cb_body" "$cb/v0/management/oauth-callback")"
check "GET /v8/management/oauth/callback" "$not_found" "$(answer "$cb/v8/management/oauth/callback?provider=anthropic&state=none&code=none")"
check "POST /v8/management/oauth/callback" "$not_found" "$(answer -X POST -H 'Content-Type: application/json' -d "$cb_body" "$cb/v8/management/oauth/callback")"
for path in /anthropic/callback /codex/callback /antigravity/callback /callback /devin/callback; do
  check "GET $path" "$not_found" "$(answer "$cb$path?state=none&code=none")"
done
check "the callbacks wrote nothing to the auth dir" 0 "$(inside 'find /data/auths -maxdepth 1 -type f ! -name kv.db | wc -l | tr -d " "')"
check "inside the machine the hub's own callback still answers (sign-in stays an admin act)" 200 "$(inside 'curl -s -o /dev/null -w "%{http_code}" "http://127.0.0.1:8317/anthropic/callback?state=none&code=none"')"

say "== the enrollment page"
check "no page while no invitation is open" 410 "$(code "$cb/enter")"
link=$(admin invite 2>/dev/null)
check "admin.sh invite printed a link of the public origin" "http://127.0.0.1:$port/enter#" "$(printf '%s' "$link" | cut -c1-$((${#cb} + 7)))"
check "the page while the invitation is open" 200 "$(code "$cb/enter")"
check "the page's content security policy" 1 "$(curl -s -D - -o /dev/null "$cb/enter" | grep -ci "content-security-policy: default-src 'none'")"
check "a save with no proof" 410 "$(code -X POST -H "Origin: $cb" -H 'Content-Type: application/json' -d '{}' "$cb/enter")"
check "outside-status before any save" "not enrolled" "$(admin outside-status 2>/dev/null)"
stop

say "== second boot"
start
docker logs "$name" 2>&1 | grep 'central-hub' || true
check "the issued key's label kept across the restart" 1 "$(inside "grep -c 'label: \"smoke-box\"' /data/config.yaml")"
check "the issued key passes the door after the restart" "$no_seat" "$(model -H "Authorization: Bearer $box_key")"
check "model request with no key after restart" "$refused_key" "$(model)"
check "no previous config after the second boot" absent "$(inside 'test -e /data/config.yaml.prev && echo present || echo absent')"

say "== the admin road inside the machine"
check "admin.sh key-count" 2 "$(admin key-count)"
check "admin.sh key-status of the issued key" active "$(admin key-status smoke-box | head -1)"
second=$(admin key-issue smoke-two 1000 claude-oauth 2>/dev/null)
check "a second key-issue" 3 "$(admin key-count)"
check "a label in use is refused" refused "$(admin key-issue smoke-two 5 claude-oauth >/dev/null 2>&1 && echo issued || echo refused)"
check "a group that is neither outside nor a seat group is refused" refused "$(admin key-issue smoke-three 5 codex-api-key >/dev/null 2>&1 && echo issued || echo refused)"
check "the outside group cannot be allowed before an enrollment" refused "$(admin key-issue smoke-three 5 outside >/dev/null 2>&1 && echo issued || echo refused)"
check "admin.sh key-revoke" revoked "$(admin key-revoke smoke-box)"
check "the revoked key is refused at the door at once" "$refused_key" "$(model -H "Authorization: Bearer $box_key")"
check "admin.sh key-status of the revoked label" revoked "$(admin key-status smoke-box | head -1)"
check "admin.sh key-revoke of an absent label" absent "$(admin key-revoke smoke-box)"
check "the second key is unaffected" "$no_seat" "$(model -H "Authorization: Bearer $second")"
check "admin.sh key-revoke of the second key" revoked "$(admin key-revoke smoke-two)"
check "client keys after both revokes (the guard key)" 1 "$(key_count)"
check "admin.sh key-delete of the last key refuses" refused "$(printf '%s\n' "$guard" | docker exec -i "$name" /opt/central-hub/admin.sh key-delete >/dev/null 2>&1 && echo deleted || echo refused)"
check "client keys after the refusal (the guard key)" 1 "$(key_count)"
# On a real volume (Fly's) every file is the hub's; a bind mount on Docker Desktop shows one owner for all.
check "files the admin road wrote have the config's owner" 0 "$(inside 'find /data -maxdepth 1 -mindepth 1 ! -user "$(stat -c %U /data/config.yaml)" | wc -l | tr -d " "')"
stop

say "== refused starts"
refused "MANAGEMENT_PASSWORD in the environment" -e MANAGEMENT_PASSWORD=x
refused "a store selector in the environment" -e PGSTORE_DSN=x
refused "a retired outside secret in the environment" -e CENTRAL_HUB_OUTSIDE_API_KEY=x
refused "door routes that would pass model auto" -e 'CENTRAL_HUB_DOOR_ROUTES={"/v1/responses":{"models":{"auto":"auto"}}}'
refused "door routes naming a management path" -e 'CENTRAL_HUB_DOOR_ROUTES={"/v0/management/config":{"models":{"m":"m"}}}'
# The entrypoint has handed the data dir to the image's user hub, so on a Linux
# host with rootful Docker this shell's user may not write it: a container that
# mounts the same dir writes the fixture, as that user (never root, in a folder
# another user holds), and only as a new file (noclobber: no name planted there
# is written through). A failed write is a FAIL (the refused row then fails
# too), not the end of the run.
check "the .env fixture written through a container" written "$(docker run --rm --user hub -v "$work/data:/data" --entrypoint sh "$image" -c 'set -C; printf "MANAGEMENT_PASSWORD=x\n" > /data/.env && echo written')"
refused "a .env on the volume"

say "== $checks checks, $fails failed"
if [ "$fails" -ne 0 ]; then
  exit 1
fi
