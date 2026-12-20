# Central hub on Fly

This folder deploys the fork as a **central hub**: one hub that other hubs (a
box's own hub) call as an upstream, each with that box's own client key of
this hub. It adds no Go code: it runs the fork's published release, the same
binary a box runs, behind a small door of its own.

It lives in `deploy/central-hub/` so that the fork's own deploy assets stay
apart from upstream's root `Dockerfile` and compose files, and merges from
upstream never touch it.

The machine runs two processes. The **hub** listens on `127.0.0.1:8317` only.
The **door** (`door.py`) is the one public listener: it passes to the hub only
streamed requests on the routes and for the models a setting names, with a
client key that carries a label and a cap, and it serves the one-time
enrollment page through which the outside endpoint's address and key reach
the volume without passing through anyone's hands.

## Files

| File | What it does |
|---|---|
| `Dockerfile` | Installs the release `linux-<commit>` by sha256 (build arguments `CLIPROXYAPI_COMMIT`, `CLIPROXYAPI_SHA256_amd64`, `CLIPROXYAPI_SHA256_arm64`; the defaults are the release the boxes pin, `linux-7b17c7d5`, which carries the per-key meter, monthly cap, allowed groups and label). A later pin moves both ends: the commit and the two lines of that release's `checksums.txt`. The image adds `python3-yaml` (the config check), `python3-aiohttp` (the door), `python3-cryptography` (the sealed enrollment) and `curl` (the admin road), and runs everything as the unprivileged user `hub`. |
| `fly.toml` | One app, one machine, one volume at `/data`, never stopped or suspended, the door's port (8080 behind Fly's HTTPS) as the only service, a `/healthz` check, restart always. The app, region and public origin are placeholders, and the door's routes default to none. |
| `entrypoint.sh` | The boot: when started as root, hands the volume to `hub` and drops to it; runs `hubconfig.py`; then runs `supervise.py`. |
| `supervise.py` | Runs the hub (no secret in its environment) and the door; when either ends, stops the other and exits, so Fly restarts the machine and boot checks everything again. |
| `hubconfig.py` | Renders the config at the first boot, writes the outside group from the enrollment at every boot, checks the door's routes, and refuses a config the hub must not start on. The door and the admin road import it. |
| `door.py` | The public listener (below). |
| `enter.html` | The enrollment page the door serves while an invitation is open. |
| `hubadmin.py` | The admin road's key and enrollment commands, run through `admin.sh`. |
| `admin.sh` | The admin road, run inside the machine. |
| `invite.sh` | Run on the operator's own Mac: opens an invitation and puts its link on the clipboard, never on the screen. Not in the image. |
| `config.template.yaml` | The first-boot config. |
| `outside-group.template.yaml`, `outside-group.responses.template.yaml`, `outside-group.chat.template.yaml` | The one block the entrypoint owns, in each API format. |
| `entrypoint_test.go`, `door_test.go` | Tests (below). |
| `testtools/` | `standin.py`, a stand-in upstream in each format with failure modes; `test_door.py`, the door's tests, with `blind_door.py`, a door that forwards blindly, to show them red; `door_proof.py`, the door proof inside the image; `local_proof.py`, the two-hub proof on loopback; `container-smoke.sh`, a smoke test of the built image. |

## Secrets and settings (names only)

| Name | Kind | Use |
|---|---|---|
| `CENTRAL_HUB_MANAGEMENT_SECRET` | Fly secret, required | The management key, rendered at the first boot only, at most 72 bytes (the hub hashes it with bcrypt in place at its first start; a longer one is refused before anything is written). The admin road and the door read it from the machine's environment; the hub never gets it. |
| `CENTRAL_HUB_DOOR_ROUTES` | setting, default `{}` (nothing passes) | The routes and models the door passes, JSON: `{"<route>": {"models": {"<name a caller sends>": "<name the hub serves>"}, "headers": ["<request header passed on>"]}}`. Routes: `/v1/responses`, `/v1/chat/completions`, `/v1/messages`. A model `auto` (or `<prefix>/auto`) is refused, and so is a header the door builds itself or one that would speak for the network (`authorization`, `host`, `cookie`, `x-forwarded-*`, ...). Boot refuses a setting that does not pass. |
| `CENTRAL_HUB_PUBLIC_URL` | setting | This hub's public origin (`https://<name>`): the enrollment link, and the `Origin` a save must come from. Without it there is no enrollment. |
| `CENTRAL_HUB_OUTSIDE_PREFIX` | setting, default `outside` | The outside group's model prefix: one segment of letters, digits, `.`, `_` and `-`, not starting with `claude`, and not equal to one of the outside models. The hub drops a prefix that holds a slash and publishes a model unprefixed when the prefix equals its id; either would let an ordinary request reach the outside group, so boot refuses both. It also marks the group as the entrypoint's own. |
| `CENTRAL_HUB_OUTSIDE_MODELS` | setting | The outside endpoint's models, comma-separated; the group serves only these, behind the prefix (`<prefix>/<model>`). Required for the Responses and Chat formats; for Messages, unset means the hub's own Claude model names. |
| `CENTRAL_HUB_OUTSIDE_THINKING_LEVELS` | setting, optional | The thinking levels each outside model takes (for example `low,medium,high,xhigh`). |
| `CENTRAL_HUB_OUTSIDE_PRIORITY` | setting, default `1` | The outside group's priority: an integer the hub reads into 64 bits. |
| `CENTRAL_HUB_ENROLL_REFUSED_DOMAINS` | setting, optional | Comma-separated domains an enrollment may not name (this hub's own name and `localhost` are always refused). |

Settings go on the deploy's command line (`fly deploy --env NAME=VALUE`); set
secrets from a file or stdin, never on a command line:
`fly secrets import --app <app> --stage < <a 0600 file of NAME=VALUE lines>`.

`MANAGEMENT_PASSWORD` must never be set: it turns remote management on, and the
entrypoint refuses to start when it is present. Nothing but `/data/config.yaml`
configures the hub: the entrypoint also refuses to start when `/data/.env`
exists (the hub loads `./.env` at its start, and runs from `/data`) or when a
store or control-plane selector is in the environment (`HOME_JWT`, or any
`PGSTORE_*`, `GITSTORE_*` or `OBJECTSTORE_*` name, in either case).

**Retired:** `CENTRAL_HUB_OUTSIDE_BASE_URL` and `CENTRAL_HUB_OUTSIDE_API_KEY`.
The outside group has one source, the enrollment on the volume. With either
secret set the entrypoint refuses to start: the key would pass through an
operator's hands, and two sources could disagree.

## What boot does

On the volume: `/data/config.yaml` (0600), `/data/config.yaml.prev` (never
with an outside group in it), `/data/config.yaml.client-key-usage` (the hub's
usage ledger), `/data/auths/` (the seats and the hub's `kv.db`),
`/data/outside.json` (the enrollment, 0600), and the door's
`/data/door-access.log`, `/data/invitation.json` and `/data/admin.lock`. No
error logs: the config turns them off (`disable-error-logs: true`), because
the hub forces one on any API error even with `request-log` off, and it keeps
the prompt and the upstream address.

- **First boot** (no `config.yaml`): render the template with the management
  secret, a random 64-hex **guard key** and the auth dir, add the outside group
  when the volume holds an enrollment, parse the whole and pass it through the
  gate, then write it 0600 in one write, with no `config.yaml.prev`. With no
  management secret, a secret over 72 bytes, or a template that does not
  parse, nothing is written and the hub does not start. An outside group that
  cannot be added is left out and the log says so.
- **Every later boot:** the saved config is the source. Box keys and seats are
  changed through management, and the hub saves them itself; boot never
  touches them. Boot owns one top-level block, `api-keys`, which on this hub
  holds only the outside group: it writes the block in the enrollment's format
  when `/data/outside.json` is there (a 0600 file of the hub's user) and
  removes it when it is not. Each candidate is parsed and compared with the
  saved file (equal outside `api-keys`) before it replaces it, and the saved
  file **without its outside group** is kept as `config.yaml.prev`, so a
  replaced or removed address and key never outlive their group on the volume
  (no copy at all while the saved file still holds the management secret
  unhashed: the hub never started on it, and no plaintext secret outlives the
  hub's first start).
- **A later boot never starts on a previous outside group.** When the
  enrollment cannot be applied (`outside.json` is not a 0600 file of the
  hub's user or does not parse, or the outside settings do not pass:
  `CENTRAL_HUB_OUTSIDE_MODELS` unset or invalid, the prefix, the priority, a
  template that does not parse), boot **removes** the outside group, the hub
  starts without it, and the log says `outside group not applied: <why>`. Boot
  manages the block only while `api-keys` holds nothing but groups with the
  outside prefix in a v8 config, so it can never remove anything it did not
  write; when it holds anything else (a hand-added group, or the outside group
  under another prefix after `CENTRAL_HUB_OUTSIDE_PREFIX` changed), boot
  **refuses to start** and leaves the file as it is: it may neither remove nor
  serve a group it cannot prove it wrote. To change the prefix, run
  `admin.sh outside-remove` first (the group goes under the old prefix), then
  deploy the new prefix and open a new invitation.
- **The gate:** the hub does not start on a config that turns remote
  management on, trusts forwarded client-IP headers, mentions
  `MANAGEMENT_PASSWORD`, has no client key, listens anywhere but loopback, or
  leaves error logs on.
- **The usage ledger** (`config.yaml.client-key-usage`, the hub's own meter):
  the hub reads it once at its start, and a ledger it cannot read (not a
  regular file, not JSON, another version, or rows it cannot decode) it sets
  aside and counts from zero, so every cap would open again. While any client
  key carries a monthly cap, boot refuses to start when the ledger is missing,
  unreadable or of an unknown version, with one fixed line: `refusing to start
  the hub: a client key carries a monthly cap and the usage ledger
  (config.yaml.client-key-usage) is missing, unreadable or of an unknown
  version ...`. While no key carries a cap, boot starts an empty ledger when
  there is none, so once a cap exists a missing ledger is a lost one. Recovery
  is explicit and by hand on the volume (a MAYOR step; the machine does not
  start): put back a copy of the ledger, or, to let every capped key's month
  count from zero again, write `{"version":1,"rows":[]}` in its place (0600,
  the hub's user).

**The guard key.** With an empty client-key list the hub authenticates no one
and serves every caller (`sdk/access/manager.go` passes a request through when
no access provider is registered, and `internal/access/config_access/provider.go`
unregisters the provider when the list is empty). The guard key keeps the
list non-empty while no box holds a key. It has no label and no cap, so the
door refuses it. Never delete it, and never PUT the key list (a PUT replaces
the whole list).

## The door

The door listens on port 8080, the only port Fly forwards. For each request it:

- answers `/healthz` (GET) from the hub's own `/healthz`, and `/enter` (the
  enrollment page) itself; every other path, method or route not named in
  `CENTRAL_HUB_DOOR_ROUTES` is a 404 and never reaches the hub. That covers
  every management path (each caller the door passes arrives at the hub from
  loopback), the control panel, the model list, and the sign-in callbacks
  (`/v0/management/oauth-callback`, `/v8/management/oauth/callback`,
  `/anthropic/callback`, `/codex/callback`, `/antigravity/callback`,
  `/callback`, `/devin/callback`): a sign-in runs on the admin road inside the
  machine only;
- passes a POST on a named route only with a client key that is in the hub's
  key list and has a policy with a label, at least one allowed group and a
  monthly cap on each of them (401 or 403 otherwise; the door reads the hub's
  saved config, so a revoked key is refused from the moment the revoke is
  saved), only when it is streamed, and only for a named model, which it
  rewrites to the name the hub serves. A request for an outside model passes
  only on the outside format's own route (Responses on `/v1/responses`, Chat
  on `/v1/chat/completions`, Messages on `/v1/messages`), so the hub never
  translates an outside stream: a translation can turn an error event the
  endpoint sends into a clean end before the door sees it. What is an outside
  model is read from the saved config's outside group (its prefix in any case,
  and, where an unprefixed name could reach it, its model names), with
  `CENTRAL_HUB_OUTSIDE_PREFIX` added, so a changed setting never turns the
  saved group into an ordinary destination; the route must be the native one
  of both the enrollment's format and the saved group's provider;
- builds the hub request's headers itself (the bearer, the content type,
  `Accept`, and only the headers the route names), and rebuilds every event of
  the answer: comments, keep-alives, `id` and `retry` lines are dropped, and
  an event's data passes as re-serialized JSON. Each event is read whole (every
  line up to the blank line that ends it) and checked before any of it is
  forwarded, so a name or a field that comes last still counts;
- ends the answer with one fixed error event when the stream carries an error
  event (`error`, `response.failed`, `response.error`), a name its data does not
  bear out, data that is not JSON, an error in the data at any depth (an
  `error` member that is not null, an empty object or string included; a
  `failed` or `error` status; an `error` finish reason), on `/v1/messages` any
  event name or data type the Messages stream does not document
  (`message_start`, `content_block_start`, `content_block_delta`,
  `content_block_stop`, `message_delta`, `message_stop`, `ping`), the
  outside endpoint's address, host (in any case) or key in any string or key,
  a line or an event over 16 MB, or no terminal event (`response.completed`,
  `response.incomplete` or `response.done` on Responses, `[DONE]` on Chat,
  `message_stop` on Messages). On Responses and Chat, data of another type, or
  of none, passes without a name and never counts as the end. The private
  strings are checked one event at a time. A hub answer that is not a 200
  stream becomes `Inference unavailable` with its status, except the cap's own
  429, which keeps its words, its reset and `Retry-After`;
- writes one access line to `/data/door-access.log` (0600, rotated at 5 MB):
  the time, a route word, the key's label, the door's status, the hub's status,
  bytes, milliseconds and two fixed words, `why` (the refusal's class) and `end`
  (how the stream ended). It never holds a key, a header, a body, an address or
  the raw path. Read it with `fly ssh console -C 'tail -n 40 /data/door-access.log'`.

The door sets no timeout once the hub has accepted the connection (the
repository's rule): a hung outside endpoint holds a box's answer until the
box's own client gives up.

**Our own seats later.** Seats signed in on this hub serve in their own groups
(`claude-oauth`, ...). Passing them to boxes is configuration: a
`/v1/messages` route naming the seat models and the Anthropic headers to pass
(`anthropic-version`, `anthropic-beta`), and box keys issued with that seat
group. No code change.

## The outside group

The enrollment names the endpoint's API format, and boot writes the group in
that format's own provider, each its own credential group:

| Format | Hub entry | Credential group (what a key is allowed) |
|---|---|---|
| OpenAI Responses | `api-keys.codex`, named `outside` | `codex-api-key` |
| OpenAI Chat Completions | `api-keys.openai-compatibility`, named `outside` | `openai-compatible-outside-api-key` |
| Anthropic Messages | `api-keys.claude`, named `outside` | `outside` |

No other key ever shares the outside group: boot refuses to start while
`api-keys` holds any group without the outside prefix, so the hub never
serves a second Codex API-key group (which would join `codex-api-key`) beside
the outside one. The Responses and Chat groups are never retried by the hub
on their own (`request-retry: 0`).

**What does the prefix rule's job.** The same prefix rule holds in all three
formats: the Codex and OpenAI-compatible groups take the same `prefix`, and
`force-model-prefix: true` keeps every unprefixed request off them. Two more
things now do it at once: the door passes only the names its routes list and
never `auto` (which the hub would otherwise resolve across every group,
cp-ai6x R3), and every box key names the groups it may use, so a key that is
not allowed the outside group can never reach it whatever model it asks for.

The group is not marked `outside` (the hub's own fixed error body): with the
mark, the hub drops the endpoint's error events on the Messages path, and the
door, which ends every answer that carries one with its own fixed event, would
see a clean end (cp-tbnf F2(a)). The door does that mark's work for every
format.

## The one-time enrollment

The outside endpoint's address, key and format are typed by the person who
holds them, into a page the door serves, and are saved on the volume only:
`/data/outside.json` (0600, the hub's user). They are never a Fly secret, never
printed, and never logged.

1. The operator opens an invitation inside the machine: `admin.sh invite`
   prints a 30-minute, single-use link `<public origin>/enter#<proof>`. A new
   invitation supersedes the old one; none opens once an endpoint is enrolled.
   **The link never enters a transcript or a log:** the operator runs
   `sh deploy/central-hub/invite.sh <app>` on their own Mac, which runs the
   command through `fly ssh console`, keeps only the line shaped as the link,
   puts it on the clipboard with `pbcopy` and prints one fixed line. The link
   then goes from the clipboard into the one message that carries it to the
   endpoint's holder, and the clipboard is cleared.
2. The page holds a fresh RSA key of the door's (made at the door's start, kept
   in memory only). The browser encrypts the three values with a new AES-GCM
   key, wraps that key to the door's, and posts only ciphertext, with the
   link's proof as a bearer; the proof leaves the address bar at once. The page
   is served with a strict content security policy, no referrer and no cache.
3. The door opens the values and checks them: an `https` address on port 443
   with no user, query or fragment, whose name resolves to public addresses
   only and is not a refused domain; a key of 8 to 4096 printable characters;
   one of the three formats; and that the group renders for this hub's
   settings. Then, under the admin lock, it checks the invitation again,
   writes `outside.json`, deletes the invitation (the link closes on save), and
   puts the group into the running hub through management.
4. The page tells three outcomes apart, each without the address or the key:
   **not saved** (with the field to fix; nothing was saved and the link stays
   open until it expires), **saved and serving**, and **saved, not serving yet**
   (the hub did not take it up within 20 seconds; the holder needs to do
   nothing more). A saved page shows a short **check** (`abcd-1234`, 32 bits of
   a hash of the saved values); `admin.sh outside-status` prints the same check,
   so the operator and the holder can compare it aloud and know the save was
   the holder's. A missed or different check: `admin.sh outside-remove`, then a
   new invitation.

**One source.** Boot and the live save both build the group from
`outside.json` with the same function, and nothing else writes it: the
retired secrets are refused, so the two can never disagree, and a save the hub
did not take up is written by the next boot or `admin.sh outside-apply`. A
restart of the door while the page is open needs a reload from the original
link (the page's key was the old door's).

## The admin road

One road: a command run inside the machine, against 127.0.0.1, with the
management secret read from the machine's own environment. Started as root
(as `fly ssh console` is), `admin.sh` runs as the hub's user.

```sh
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-issue <label> <tokens> outside'  # prints the key once
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-status <label>'
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-revoke <label>'
fly ssh console --app <app> -C '/opt/central-hub/admin.sh outside-status'
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-count'
fly ssh console --app <app> -C '/opt/central-hub/admin.sh get /v8/management/observability/usage/client-keys'
```

- **`key-issue LABEL TOKENS GROUP...`** mints a key (48 URL-safe characters)
  and, in one management change guarded by the config's ETag, appends it to the
  key list with its policy: the label, the groups as the only ones it may use,
  and a monthly cap of TOKENS on each (the hub's own meter: counted when each
  call finishes, per UTC month, per model; calls in flight can pass it, and a
  call whose upstream reports no usage is not counted). It reads all three
  back and only then prints the key, once. `outside` names the enrolled outside
  group at issue time (a later enrollment in another format is another group:
  keys issued before it cannot reach it until issued again); any other group
  must be a seat group, `<provider>-oauth`. A label in use is refused.
- **`key-revoke LABEL`** removes the label's key and policy in one change
  (If-Match), and reads back that both are gone. An absent label succeeds
  while the key state reads consistent. The door refuses the key at once.
- **`key-status LABEL`** prints `active`, `revoked` or `unavailable` (management
  did not answer, or the state does not read consistent); **`unavailable` never
  certifies a revocation**. Then the label's month-to-date use, one line per
  group and model, against its cap.
- Every change takes `/data/admin.lock`, **waiting at most five seconds** for
  another change or an enrollment, then refuses plainly (`busy ...; nothing
  changed; retry`, exit 75). No stream holds the lock: the hub takes key
  changes without a restart.
- `invite`, `outside-status`, `outside-apply` and `outside-remove` are the
  enrollment's (above). `key-count`, `key-delete` (a key with no label, read
  from stdin) and `get`, `post`, `put`, `patch`, `delete` (any management path; a
  PUT replaces a whole list) are as before. `fly proxy` is not an admin road:
  through it a caller is not loopback, and the door refuses every management
  path anyway.

## Tests

```sh
CENTRAL_HUB_PYTHON=<python3 with PyYAML, aiohttp and cryptography> go test ./deploy/central-hub/
```

`entrypoint_test.go` runs `entrypoint.sh` in a temporary data directory, as the
machine does at boot, and reads the result with the hub's own config loader
and saver: first boot (0600, values, loopback, guard key, one write, no
plaintext secret after the hub's start), a second boot after the hub's own
save (byte for byte), the outside block following the enrollment in each
format, the retired secrets, the prefix, model and priority rules, a private
enrollment file, a group boot did not write, the door's routes, a template
that does not parse, the refusals of other config sources, and the gate. It
drives one failed upstream call through the hub's request-logging middleware
set up from the rendered config (no error log; with the switch off, one),
checks that no file on the volume keeps a replaced or removed outside address
or key, that a later boot never starts on a previous outside group (the
enrollment removed with the prefix changed, a non-0600 enrollment, the model
list unset, a group under another prefix), and that a capped key never
starts on a ledger the hub's own meter cannot read (each fixture checked
against that meter). It also runs `admin.sh key-delete` against a curl
stand-in. `door_test.go` runs `testtools/test_door.py`. Both skip when no such
Python is found.

`test_door.py` talks to the door only over HTTP, against a fake hub, so the same
cases run against `blind_door.py` (a door that forwards everything): with
`DOOR_UNDER_TEST=blind` every case fails.

```sh
docker build --platform linux/amd64 -t central-hub:local deploy/central-hub
sh deploy/central-hub/testtools/container-smoke.sh central-hub:local <empty dir>
docker run --rm --user 0:0 --add-host standin.test:127.0.0.1 -v "$PWD/deploy/central-hub/testtools:/t:ro" \
  -v <empty dir>:/work --entrypoint python3 central-hub:local -I /t/door_proof.py --work /work
python3 deploy/central-hub/testtools/local_proof.py --hub-bin <cli-proxy-api> --work <new dir> \
  --yaml-python <python3 with PyYAML> [--claude <claude>]
```

`container-smoke.sh` and `door_proof.py` print one PASS or FAIL line per check
and exit 1 when any check fails. `door_proof.py` runs the image's own release
binary, entrypoint, door and admin road on loopback inside the container,
with a stand-in over TLS and a box hub of the same release; `local_proof.py`
records the two-hub behaviour without the door. None uses the network beyond
loopback or a real key.

## Not in this folder

No timeouts after the TLS handshake, and no cap across keys: a hard ceiling on
the outside endpoint's spend is its holder's. The door does not filter a
refusal's own text inside an otherwise well-formed Messages stream (a
`message_delta` stop explanation, cp-tbnf F2(b)).
