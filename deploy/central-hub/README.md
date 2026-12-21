# Central hub on Fly

This folder deploys the fork as a **central hub**: one hub that other hubs (a
box's own hub) call as an upstream, each with that box's own client key of
this hub. It adds no Go code: it runs the fork's published release, the same
binary a box runs, behind a small door of its own. (A fix this folder needs
from the hub itself lands in the fork's source and reaches this hub with the
next release the `Dockerfile` pins; see "Not in this folder".)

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
| `Dockerfile` | Installs the release `linux-<commit>` by sha256 (build arguments `CLIPROXYAPI_COMMIT`, `CLIPROXYAPI_SHA256_amd64`, `CLIPROXYAPI_SHA256_arm64`; the defaults are the release the boxes pin, `linux-7b17c7d5`, which carries the per-key meter, monthly cap, allowed groups and label). A later pin moves both ends: the commit and the two lines of that release's `checksums.txt`. The image adds `python3-yaml` (the config check), `python3-aiohttp` (the door), `python3-cryptography` (the sealed enrollment) and `curl` (by hand only: the admin road never puts the secret on a command line), and runs everything as the unprivileged user `hub`. |
| `fly.toml` | One app, one machine, one volume at `/data`, never stopped or suspended, the door's port (8080 behind Fly's HTTPS) as the only service, a `/healthz` check, restart always. The app, region and public origin are placeholders, and the door's routes default to none. |
| `entrypoint.sh` | The boot: when started as root, hands the volume to `hub` and drops to it; runs `hubconfig.py`; then runs `supervise.py`. |
| `supervise.py` | Runs the hub (no secret in its environment) and the door; when either ends, stops the other and exits, so Fly restarts the machine and boot checks everything again. A process still running `CENTRAL_HUB_STOP_GRACE_SECONDS` (default 8) after its SIGTERM is killed. |
| `hubconfig.py` | Renders the config at the first boot, writes the outside group from the enrollment at every boot, checks the door's routes, and refuses a config the hub must not start on. The door and the admin road import it. |
| `door.py` | The public listener (below), and the egress guard the outside group calls out through. |
| `enter.html` | The enrollment page the door serves while an invitation is open. |
| `hubadmin.py` | The admin road's commands, run through `admin.sh`. |
| `admin.sh` | The admin road, run inside the machine; every command runs in `hubadmin.py`. |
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
| `CENTRAL_HUB_ENROLL_REFUSED_DOMAINS` | setting, optional | Comma-separated domains an enrollment may not name (this hub's own name and `localhost` are always refused). The egress guard refuses them too. |
| `CENTRAL_HUB_EGRESS_PORT` | setting, default `8318` | The door's egress guard's port on loopback (below, "The egress guard"): neither the door's port nor the hub's. A change takes effect at the next boot, which moves the outside group's proxy address to the new port and logs one line saying so. |
| `CENTRAL_HUB_STOP_GRACE_SECONDS` | setting, default `8` | How long the supervisor waits after SIGTERM before it kills a process that has not stopped. |
| `CENTRAL_HUB_EGRESS_LOOPBACK_HOSTS` | test setting, never on Fly | Names the egress guard lets reach a loopback address, still on port 443 only (nothing of this machine listens there): the door proof's stand-in endpoint runs on loopback. |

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
`/data/outside.json` (the enrollment, 0600), `/data/box-keys.json` (0600: for
each label `key-issue` used, the SHA-256 of its key, and the key itself only
while a revoke of it waits for the running hub to refuse it), and the door's
`/data/door-access.log`, `/data/invitation.json` and `/data/admin.lock`. No
error logs and no request logs: the config turns error logs off
(`disable-error-logs: true`), because the hub forces one on any API error even
with `request-log` off, and it keeps the prompt and the upstream address; and
`request-log` stays off, for the same reason. Every file boot and the admin
road write goes through a temporary file of its own (created exclusively,
never through a name planted in the folder), replaces its target in one
rename, and the folder is synced after it; boot removes what an interrupted
write left. Started as root, the entrypoint hands only the volume's own
directory to `hub`, never recursively: a file put on the volume as root stays
root's, and boot cannot read or replace it.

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
  enrollment cannot be applied (`outside.json` is not a regular file of the
  hub's user of mode 0600 exactly, or does not parse, or the outside settings
  do not pass:
  `CENTRAL_HUB_OUTSIDE_MODELS` unset or invalid, the prefix, the priority, a
  template that does not parse), boot **removes** the outside group, the hub
  starts without it, and the log says `outside group not applied: <why>`. Boot
  manages the block only while `api-keys` holds, in a v8 config, at most one
  group, and that group is the one boot writes: the outside prefix, the name
  `outside`, only the fields the templates write, and one key (its proxy, when
  it names one, the egress guard). The prefix alone proves nothing. When
  `api-keys` holds anything else (a hand-added group, a second group or a
  second key under the outside prefix, or the outside group under another
  prefix after `CENTRAL_HUB_OUTSIDE_PREFIX` changed), boot **refuses to start**
  before it writes anything, the config and its previous copy both left as
  they are: it may neither remove nor serve a credential it cannot prove it
  wrote. A config whose block the line-based cut cannot take out (the whole
  file written as one JSON object, say) is refused the same way, never started
  with the group still in it. To change the prefix, run `admin.sh
  outside-remove` first (the group goes under the old prefix), then deploy the
  new prefix and open a new invitation.
- **The previous copy** is cut free of any outside group at every boot, even
  one that changes nothing in `config.yaml` (a copy an earlier build left), or
  removed when the cut cannot take the group out.
- **The gate:** the hub does not start on a config that turns remote
  management on, trusts forwarded client-IP headers, mentions
  `MANAGEMENT_PASSWORD`, has no client key, listens anywhere but loopback (or
  on the door's or the egress guard's port), leaves error logs on, turns
  request logging on, or holds a top-level field outside the v8 layout (the
  hub still reads the old spellings, `codex-api-key`, `request-log`,
  `api-key-policies` and the rest, past what boot owns and checks; the hub's
  own v8 check refuses them too).
- **The usage ledger** (`config.yaml.client-key-usage`, the hub's own meter):
  the hub reads it once at its start, and a ledger it cannot read (not a
  regular file, not JSON, another version, or rows it cannot decode) it sets
  aside and counts from zero, so every cap would open again. Boot reads it as
  the hub's decoder does: field names in any case (Go's matching, the Kelvin
  sign and the long s included), every repeat of a field, numbers that fit
  their Go types (no NaN or infinity, no overflow), and it never waits on a
  FIFO in its place. While any client key carries a monthly cap, boot refuses
  to start when the ledger is missing, unreadable or of an unknown version,
  with one fixed line: `refusing to start
  the hub: a client key carries a monthly cap and the usage ledger
  (config.yaml.client-key-usage) is missing, unreadable or of an unknown
  version ...`. While no key carries a cap, boot starts an empty ledger when
  there is none, so once a cap exists a missing ledger is a lost one. Recovery
  is explicit and by hand on the volume (a MAYOR step; the machine does not
  start): put back a copy of the ledger, or, to let every capped key's month
  count from zero again, write `{"version":1,"rows":[]}` in its place (0600,
  the hub's user).

**Upgrading a volume.** Boot refuses a config this folder's earlier builds
wrote until it is corrected by hand on the volume (a MAYOR step, as the hub's
user, before the new image is deployed; the machine does not start until
then):

- a volume the first build of this folder (no door) prepared has
  `server.host: ""`: set it to `"127.0.0.1"`. Its box keys have no label and
  no cap, so the door refuses them: delete each (`admin.sh key-delete`, the key
  on stdin) and issue its box a new one (`key-issue`);
- a config rendered before the error-log switch existed lacks
  `observability.logs.disable-error-logs: true`: add it (and keep
  `request-log: false`);
- a box key issued with a cap before boot started the empty ledger, and never
  used, has no ledger behind it: write `{"version":1,"rows":[]}` in its place
  (0600) only when no capped key has served a call since the hub's ledger was
  lost, else put back the ledger;
- the outside group gains its egress proxy at the next boot on its own.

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
- matches a route on the path exactly as sent (an encoded spelling of a route
  is not that route); a query is dropped and never reaches the hub;
- passes a POST on a named route only with a client key that is in the hub's
  key list and has a policy with a label, at least one allowed group and a
  monthly cap on every model of each of them (a token or cost cap of the group
  itself: a cap on some models only, `model-tokens`, leaves the others
  uncapped at the hub) (401 or 403 otherwise; the door reads the hub's saved
  config, under the hub's own file lock so never half of a write, refusing a
  file that names a key twice, so a revoked key is refused from the moment the
  revoke is saved), only while that config keeps the hub's error and request
  logs off (503 otherwise: a management change can turn them on while the hub
  runs), only when it is streamed, and only for a named model, which it
  rewrites to the name the hub serves. A request for an outside model passes
  only on the outside format's own route (Responses on `/v1/responses`, Chat
  on `/v1/chat/completions`, Messages on `/v1/messages`), so the hub never
  translates an outside stream: a translation can turn an error event the
  endpoint sends into a clean end before the door sees it. What is an outside
  model is read from the saved config's outside group (its prefix in any case,
  a key's own prefix too, and, where an unprefixed name could reach it, its
  model names), with `CENTRAL_HUB_OUTSIDE_PREFIX` added, so a changed setting
  never turns the saved group into an ordinary destination. A group with no
  model list (Messages with `CENTRAL_HUB_OUTSIDE_MODELS` unset) serves the
  hub's own catalog, which the door cannot list: without
  `force-model-prefix: true`, every unprefixed name is then an outside model.
  The route must be the native one of both the enrollment's format and the
  saved group's provider;
- builds the hub request's headers itself (the bearer, the content type,
  `Accept`, and only the headers the route names), and rebuilds every event of
  the answer: comments, keep-alives, `id` and `retry` lines are dropped, and
  an event's data passes as re-serialized JSON. Lines end at CR LF, LF or a
  bare CR, as in SSE. Each event is read whole (every line up to the empty
  line that ends it; a line of spaces does not) and checked before any of it
  is forwarded, so a name or a field that comes last still counts;
- ends the answer with one fixed error event when the stream carries an error
  event (`error`, `response.failed`, `response.error`), a name its data does not
  bear out, data that is not JSON, an error in the data at any depth (an
  `error` member that is not null, an empty object or string included; a
  `failed` or `error` status; an `error` finish reason), on `/v1/messages` any
  event name or data type the Messages stream does not document
  (`message_start`, `content_block_start`, `content_block_delta`,
  `content_block_stop`, `message_delta`, `message_stop`, `ping`), the
  outside endpoint's host (in any case; it stands for the whole address) or
  key in any string or key, or in the text a box joins across events in one
  channel (below), a line or an event over 16 MB, a `[DONE]` on Responses or Messages, or no terminal event
  (`response.completed`, `response.incomplete` or `response.done` on
  Responses, `[DONE]` after a finish reason on Chat, `message_stop` on
  Messages; the hub writes Chat's `[DONE]` itself when an endpoint's stream
  ends without one, cut or not). On Responses and Chat, data of another type,
  or of none, passes without a name and never counts as the end. A hub
  answer that is not a 200 stream becomes `Inference unavailable` with its
  status, except the cap's own 429, which keeps its words, its reset and
  `Retry-After`;
- follows the text a box's client joins, channel by channel: a channel is the
  event's own position (a Messages block's `index`; a Responses item's
  `output_index`, and its item id, then a part's `content_index` or
  `summary_index`; a Chat choice's `index` and each tool call's `index`, read
  from the object, never from its place in a list) and the member joined there.
  A block's, part's or item's start member begins its channel (a
  `content_block_start`'s text or thinking, a `content_part.added` or
  `output_item.added` part's text, a function call's arguments), each delta
  extends it, and its end retires it (`content_block_stop`; a Responses
  `.done` event; a choice's finish reason). An open channel whose text ends
  with the start of the host or the key (at least four of its characters)
  holds back its event and every one after it until the next piece shows it
  is not one: then they pass together; if it is, none of them passes, and the
  answer ends with the fixed error. A channel that has ended never holds
  anything back. What the door keeps across all channels is bounded (16 MB,
  each channel counted at 64 characters beside its text); past it, and past
  16 MB held back, the answer ends with the fixed error;
- writes one access line to `/data/door-access.log` (0600, rotated at 5 MB):
  the time, a route word, the key's label, the door's status, the hub's status,
  bytes, milliseconds and two fixed words, `why` (the refusal's class) and `end`
  (how the stream ended). It never holds a key, a header, a body, an address or
  the raw path. Read it with `fly ssh console -C 'tail -n 40 /data/door-access.log'`.

The door sets no timeout once the hub has accepted the connection (the
repository's rule): a hung outside endpoint holds a box's answer until the
box's own client gives up. When the box leaves, the door's call to the hub
closes at once, before the hub's answer or during it, and the hub cancels its
call to the endpoint.

**The egress guard.** The door also listens on `127.0.0.1:8318`
(`CENTRAL_HUB_EGRESS_PORT`), and the outside group's key names it as its
`proxy-url`: every connection the hub makes for the outside group, each
redirect and each new DNS answer included, goes through it. It takes only
`CONNECT <name>:443`, for a name that is not a refused domain and resolves to
global unicast addresses only, and connects to an address it checked; anything
else is a 403 and no connection. Every address of the answer must pass: not
multicast, reserved, unspecified, loopback, link-local or private, not in a
NAT64 prefix (`64:ff9b::/96`, `64:ff9b:1::/48`) or IPv4-translated IPv6
(`::ffff:0:0:0/96`), and an IPv6 address that embeds an IPv4 one (mapped, 6to4,
Teredo) passes only when that IPv4 address passes too. The enrollment's save
judges its address by the same function, so the public-address check holds for
every call, not only at the save. It logs nothing and sets no timeout.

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
`api-keys` holds anything but the one group it writes, with its one key, so
the hub never serves a second Codex API-key group (which would join
`codex-api-key`) beside the outside one. The Responses and Chat groups are never retried by the hub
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
   invitation supersedes the old one; none opens once an endpoint is enrolled,
   and none while any box key allows an outside group: a key names the group
   enrolled when it was issued, and a new endpoint would otherwise serve it at
   once, before anyone compared the check. The refusal names each label to
   `key-revoke` first; issue new keys once the new enrollment's check is
   confirmed.
   **The link never enters a transcript or a log:** the operator runs
   `sh deploy/central-hub/invite.sh <app>` on their own Mac, which runs the
   command through `fly ssh console`, keeps only the line shaped as the link,
   puts it on the clipboard with `pbcopy` and prints one fixed line. The link
   then goes from the clipboard into the one message that carries it to the
   endpoint's holder, and the clipboard is cleared.
2. The page holds a fresh RSA key of the door's (made at the door's start, kept
   in memory only). The browser encrypts the three values with a new AES-GCM
   key, wraps that key to the door's, and posts only ciphertext, with the
   link's proof as a bearer (`Authorization: Bearer <proof>`, in that form
   only); the proof leaves the address bar at once. The page
   is served with a strict content security policy, no referrer and no cache.
3. The door opens the values and checks them: an `https` address on port 443
   with no user, query or fragment, whose name resolves to global unicast
   addresses only (the egress guard's rule, by the same function) and is not a
   refused domain; a key of 8 to 4096 printable characters;
   one of the three formats; and that the group renders for this hub's
   settings. Then, under the admin lock, it checks the invitation again (and
   that no box key allows an outside group: else nothing is saved, the page
   says the service is not ready, and the link stays open), writes
   `outside.json`, deletes the invitation (the link closes on save; the folder
   is synced after each, so a power cut neither loses the save nor brings the
   link back), and puts the group into the running hub through management.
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
management secret read from the machine's own environment and sent from
`hubadmin.py`'s own memory, never on a command line. Started as root (as `fly
ssh console` is), `admin.sh` runs as the hub's user.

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
  (If-Match), and reads back that both are gone. The label's key is the one its
  policy names, or the one `key-issue` recorded for it in `box-keys.json` (a
  management write may have removed its policy while the key serves). When
  the label does not name one key alone (two policies carry it, its policy
  names another key than the recorded one, or the recorded key's policy now
  carries another label), nothing is revoked: the refusal names the label and
  the count, and the operator settles it by hand. A
  policy whose key an older road deleted alone is removed the same way and
  never blocks another command. The door refuses the key at once (it reads the
  saved file); `revoked` is printed only once the running hub refuses it too
  (within 20 seconds; else `unavailable`, exit 3, and the revoke stays
  pending: the next `key-revoke` or `key-status` of the label asks the running
  hub again, and a `key-issue` of the label waits for it). An absent label
  succeeds.
- **`key-status LABEL`** prints `active` (the label's policy names a listed
  key), `revoked` (no listed key is the label's, and the running hub refuses
  its key: asked again now while a revoke is pending, or confirmed by the
  revoke) or `unavailable` (management did not answer, the state does not
  read consistent, a label never issued here, more than one key answering to
  it, a key issued as the label that still serves without its policy, or a
  key removed by a management write that no revoke confirmed);
  **`unavailable` never certifies a revocation**. Then the label's
  month-to-date use, one line per group and model, against its cap. Keys
  issued before `box-keys.json` existed have no record: while their policy
  stands, status and revoke follow it (`active`, then `revoked` once a revoke
  here is confirmed); a label whose key was revoked or deleted before the
  record existed reads `unavailable`.
- A `key-issue` whose change the hub did not answer leaves no record and
  prints no key: the hub may have saved it, so `key-status LABEL` tells
  (`active`: run `key-revoke LABEL`).
- Every change of the named commands above and below (keys, the enrollment,
  the outside group) takes `/data/admin.lock`, **waiting at most five
  seconds** for another change or an enrollment, then refuses plainly (`busy
  ...; nothing changed; retry`, exit 75). The generic `post`, `put`, `patch`
  and `delete` take no lock and no ETag: they are management's own writes, as
  they come. No stream holds the lock: the hub takes key changes without a
  restart.
- `invite`, `outside-status`, `outside-apply` and `outside-remove` are the
  enrollment's (above). `outside-apply` reads the enrollment under the lock;
  when another group stands in the hub, it takes that one out first and waits
  until the running hub has dropped it, so `live` always means the enrolled
  group (every model it names listed), never the old one's names.
- `key-count`; `key-delete` deletes a key with no label (one an earlier build
  issued), read from stdin, in one guarded change, never the last usable key;
  it refuses a labelled key (`key-revoke` removes its policy with it).
- `get <path>` prints a management answer with every credential as
  `<redacted>`, whatever its shape (a bare list, string or object included):
  any field named for a credential, and by value at every depth every client
  key and policy key (the guard key among them), the management secret and its
  stored hash, and the enrollment's values. An answer that is not JSON
  (`config.yaml`, text) is refused with a pointer to `reveal`: its credentials
  cannot be told apart field by field. `reveal <path>` prints any answer in
  the clear, with a warning. `post`, `put`, `patch` (stdin as JSON) and
  `delete` (a PUT replaces a whole list) print their answers the same way.
  `fly proxy` is not an admin road: through
  it a caller is not loopback, and the door refuses every management path
  anyway.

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
or key (an inherited previous copy included), that a later boot never starts
on a previous outside group (the enrollment removed with the prefix changed,
an enrollment not exactly 0600, the model list unset, a group under another
prefix, a config written as one JSON object) and never rewrites anything
before refusing a second group or key under the prefix, that request logging
and legacy top-level fields are refused, that a capped key never starts on a
ledger the hub's own meter cannot read and always on one it can (each fixture
checked against that meter), that no FIFO hangs boot, that a planted
temporary name is never written through, that a key holding a template marker
is written as saved, that the outside group calls out through the egress
guard, and that root hands over only the volume's own directory. It checks
that `admin.sh` never puts the secret on a command line. `door_test.go` runs
`testtools/test_door.py`, and checks the supervisor: a child that ends, and a
child that ignores SIGTERM, in either order and on a stop. Both skip when no
such Python is found.

`test_door.py` talks to the door only over HTTP, against a fake hub, so the same
cases run against `blind_door.py` (a door that forwards everything): with
`DOOR_UNDER_TEST=blind` the door's cases fail. It also drives the admin road
(`hubadmin.py`) against a fake management API whose running state can lag its
saved file, the egress guard, and the door proof's enrollment fixture.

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

The hub's own Codex executor reads each upstream event whole (an SSE event's
fields take effect when it ends): an error name anywhere in an event, before
or after its data, with no data, or on a non-terminal, makes it an error, and
a terminal's whole event (an empty data line in it included) is read before
anything commits it, so such an event is one failure, never a clean end or a
use counted as a success. The stream (with and without bootstrap buffering),
the non-stream call and its compaction path, and both image readers read the
same way. That fix is in the fork's source (`internal/runtime/executor`); this
hub runs it once the `Dockerfile` pins a release that carries it (the
`Dockerfile` here is unchanged). Until then the pinned release ends such a
stream on its terminal before the door can see the name.
