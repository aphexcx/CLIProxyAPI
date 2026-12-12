# Central hub on Fly

This folder deploys the fork as a **central hub**: one hub that other hubs (a
box's own hub) call as a Claude API-key upstream, with the box's own client key
of this hub as the upstream key. It adds no Go code: it runs the fork's
published release, the same binary a box runs.

It lives in `deploy/central-hub/` so that the fork's own deploy assets stay
apart from upstream's root `Dockerfile` and compose files, and merges from
upstream never touch it.

## Files

| File | What it does |
|---|---|
| `Dockerfile` | Installs the release `linux-<commit>` by sha256 (build arguments `CLIPROXYAPI_COMMIT`, `CLIPROXYAPI_SHA256_amd64`, `CLIPROXYAPI_SHA256_arm64`; the defaults are the release the boxes pin). A later pin moves both ends: the commit and the two lines of that release's `checksums.txt`. The image adds `python3-yaml` (the config check) and `curl` (the admin road), and runs the hub as the unprivileged user `hub`. |
| `fly.toml` | One app, one machine, one volume at `/data`, never stopped or suspended, the model port (8317 behind Fly's HTTPS) as the only service, a `/healthz` check, restart always. The app and region are placeholders. |
| `entrypoint.sh` | The boot: when started as root, hands the volume to `hub` and drops to it; runs `hubconfig.py`; then runs the hub from `/data` with no secret in its environment. |
| `hubconfig.py` | Renders the config at the first boot, manages the outside group's block at every boot, and refuses a config the hub must not start on. |
| `config.template.yaml` | The first-boot config. |
| `outside-group.template.yaml` | The one block the entrypoint owns. |
| `admin.sh` | The admin road, run inside the machine. |
| `entrypoint_test.go` | Tests of the entrypoint (below). |
| `testtools/` | `standin.py`, a stand-in Claude Messages upstream with failure modes; `local_proof.py`, a two-hub proof on loopback; `container-smoke.sh`, a smoke test of the built image. |

## Secrets and settings (names only)

| Name | Kind | Use |
|---|---|---|
| `CENTRAL_HUB_MANAGEMENT_SECRET` | Fly secret, required | The management key, rendered at the first boot only, at most 72 bytes (the hub hashes it with bcrypt in place at its first start; a longer one is refused before anything is written). The admin road reads it from the machine's environment. |
| `CENTRAL_HUB_OUTSIDE_BASE_URL` | Fly secret, optional | The outside group's endpoint. |
| `CENTRAL_HUB_OUTSIDE_API_KEY` | Fly secret, optional | The outside group's key. |
| `CENTRAL_HUB_OUTSIDE_PREFIX` | setting, default `outside` | The outside group's model prefix: one segment of letters, digits, `.`, `_` and `-`, not starting with `claude`. The hub drops a prefix that holds a slash and publishes a model unprefixed when the prefix equals its id; either would let an ordinary request reach the outside group, so boot refuses both. It also marks the group as the entrypoint's own. |
| `CENTRAL_HUB_OUTSIDE_PRIORITY` | setting, default `1` | The outside group's priority: an integer the hub reads into 64 bits. |

Set secrets from a file or stdin, never on a command line:
`fly secrets import --app <app> --stage < <a 0600 file of NAME=VALUE lines>`.

`MANAGEMENT_PASSWORD` must never be set: it turns remote management on, and the
entrypoint refuses to start when it is present. Nothing but `/data/config.yaml`
configures the hub: the entrypoint also refuses to start when `/data/.env`
exists (the hub loads `./.env` at its start, and runs from `/data`) or when a
store or control-plane selector is in the environment (`HOME_JWT`, or any
`PGSTORE_*`, `GITSTORE_*` or `OBJECTSTORE_*` name, in either case).

## What boot does

On the volume: `/data/config.yaml` (0600), `/data/config.yaml.prev`,
`/data/auths/` (the seats, the hub's `kv.db`, and `logs/`, where the hub
keeps its error logs).

- **First boot** (no `config.yaml`): render the template with the management
  secret, a random 64-hex **guard key** and the auth dir, add the outside group
  when both its secrets are set, parse the whole and pass it through the gate,
  then write it 0600 in one write, with no `config.yaml.prev`. With no
  management secret, a secret over 72 bytes, or a template that does not
  parse, nothing is written and the hub does not start. An outside group that
  cannot be added is left out and the log says so.
- **Every later boot:** the saved config is the source. Box keys and seats are
  changed through management, and the hub saves them itself; boot never
  touches them. Boot owns one top-level block, `api-keys`, which on this hub
  holds only the outside group: it writes the block when both outside secrets
  are set and removes it when they are not (one alone counts as none). It
  manages the block only while `api-keys` holds nothing but groups with the
  outside prefix in a v8 config, so it can never remove anything it did not
  write. Each candidate is parsed and compared with the saved file (equal
  outside `api-keys`) before it replaces it, and the saved file is kept as
  `config.yaml.prev`, except while the saved file still holds the management
  secret unhashed (the hub never started on it): then no copy is kept, so no
  plaintext secret outlives the hub's first start. A candidate that fails
  leaves the saved file in place; the hub starts on it and the log says so.
- **The gate:** the hub does not start on a config that turns remote
  management on, trusts forwarded client-IP headers, mentions
  `MANAGEMENT_PASSWORD`, or has no client key.

**The guard key.** With an empty client-key list the hub authenticates no one
and serves every caller (`sdk/access/manager.go` passes a request through when
no access provider is registered, and `internal/access/config_access/provider.go`
unregisters the provider when the list is empty). The guard key keeps the
list non-empty while no box holds a key. Never delete it, and never PUT the
key list (a PUT replaces the whole list).

## The public name

The model routes, only with a client key. Management shares the port but
answers loopback callers only (`allow-remote: false`), only with the
secret, and forwarded client-IP headers are never trusted
(`trusted-proxies: []`), so no caller through Fly's proxy is loopback. There
is no reverse proxy in the machine. The control panel is off.

**Known public surface: the OAuth callbacks.** Fly forwards the whole port,
and the hub registers its sign-in callbacks outside the loopback and secret
checks, so they answer any caller on the public name with no key:

- management's callbacks, GET and POST: `/v0/management/oauth-callback` and
  `/v8/management/oauth/callback` (while management is on, that is while a
  management secret is set);
- the providers' redirect targets on the model port, GET: `/anthropic/callback`,
  `/codex/callback`, `/antigravity/callback`, `/callback` and
  `/devin/callback`.

Each acts only on a sign-in pending with the same state, and only management
on loopback can start one; with no sign-in pending they answer an error or a
page that changes nothing. A sign-in is open to a caller who learns its state
while it is pending. Closing these routes needs a change in the hub (Fly's
`http_service` has no path filter). `testtools/container-smoke.sh` asserts
today's answers of every one of them.

## The admin road

One road: a command run inside the machine, against 127.0.0.1, with the
management secret read from the machine's own environment.

```sh
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-count'
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-add'     # prints the new key once
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-delete' < <0600 file holding the key>
fly ssh console --app <app> -C '/opt/central-hub/admin.sh key-append' < <0600 file holding the key>
fly ssh console --app <app> -C '/opt/central-hub/admin.sh get /v0/management/anthropic-auth-url'
```

`key-add` appends with PATCH `{old, new}` (never PUT) and reads back that the
count went up by one. `key-delete` and `key-append` read the key from stdin,
never from the command line. The hub deletes every entry equal to the key
(after trimming), so `key-delete` counts the usable keys that would remain
and refuses when none would.
`get`, `post`, `put`, `patch` and `delete` reach any management path (a PUT replaces a
whole list). `fly proxy` is not an admin road: through it a caller is not
loopback, and management refuses it.

## Tests

```sh
CENTRAL_HUB_PYTHON=<python3 with PyYAML> go test ./deploy/central-hub/
```

The Go test runs `entrypoint.sh` in a temporary data directory, as the machine
does at boot, and reads the result with the hub's own config loader and saver:
first boot (0600, values, guard key, one write, no plaintext secret left after
the hub's start), a second boot after the hub's own save (byte for byte), the
outside block following the secrets, the prefix and priority rules, a
template that does not parse, the refusals of other config sources, and the
gate. It also runs `admin.sh key-delete` against a curl stand-in. It skips
when no Python with PyYAML is found.

`container-smoke.sh` prints one PASS or FAIL line per check and exits 1 when
any check fails.

```sh
docker build --platform linux/amd64 -t central-hub:local deploy/central-hub
sh deploy/central-hub/testtools/container-smoke.sh central-hub:local <empty dir>
python3 deploy/central-hub/testtools/local_proof.py --hub-bin <cli-proxy-api> --work <new dir> \
  --yaml-python <python3 with PyYAML> [--claude <claude>]
```

The local proof uses no network beyond loopback and no real key.

## Not in this folder

No timeouts after the TLS handshake, no per-key meter or cap, and no fixed
error body for an outside group's failures: those are hub changes.
