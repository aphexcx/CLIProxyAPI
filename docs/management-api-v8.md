# v8 Management API

The base path is `/v8/management`. Configuration endpoints follow the structure in
[config.example.yaml](../config.example.yaml); operational endpoints are grouped
by function. The existing `/v0/management` API remains supported. Its reference is
available in the [management API guide](https://help.router-for.me/management/api).

## Access

The v8 endpoints use the same management key and remote-access policy as v0.
Send `Authorization: Bearer <management-key>` or `X-Management-Key: <management-key>`.
OAuth callbacks validate a pending login state and do not require a management-key
header. Home mode disables local management endpoints for both versions.

Authenticated management responses include `X-CPA-SERVER-ID` when an identity
is available, including on v0 routes that use the management key. Cross-origin
clients can read the header. Authentication failures, CORS preflights, OAuth
callbacks without key authentication, and non-management routes do not expose it.

`GET /v8/management/server/server-id` returns the active server identity:

```json
{"server-id":"20fb88e4-73ab-44db-b5b5-4e7120ba3368"}
```

The endpoint and its header use the same authenticated request snapshot. The
identity is distinct from the Home node identifier: Home config updates do not
replace the local runtime identity.

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. Pass `?raw=true` on GET to read the exact stored file bytes untouched. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Pass `raw=true` (or `raw=1`) to
`GET /config.yaml` to return the exact stored configuration file bytes without
v8 projection, migration, comment rewriting, or YAML re-encoding. Successful v8
configuration writes save the latest layout; reads and rejected writes leave the
file unchanged. Historical v8 paths and request bodies remain accepted as
aliases.

`server.server-id` is a nonzero, hyphenated UUID. Successful v8 writes trim and
lowercase an explicit UUID. If the resulting identity is missing, null, blank,
or invalid, the write saves a fresh UUIDv4. For example, deleting
`/config/server/server-id` rotates the identity, while an unrelated PATCH keeps
an existing valid ID. Include the current ID when using a full replacement if
clients should continue to see the same deployment. Successful writes return
`status`, `config-version`, and the saved `server-id`; the response header matches
the saved value. A read-only configuration without an explicit ID can show its
process-local ID in the read view without persisting it. Set an explicit UUID
if a read-only deployment needs the same ID across restarts.

Only the first YAML document supplies runtime settings. JSON and path writes
preserve the remaining documents byte-for-byte; YAML PUT replaces the complete
stream and preserves the trailing documents supplied in that request. Invalid
YAML in any document rejects the write without modifying the file.

Configuration GET responses and successful writes return a strong `ETag` for
the exact stored bytes. Use it as `If-Match` to guard against lost updates. A
stale conditional write returns `412 Precondition Failed`; an unconditional
write whose file snapshot changes during processing returns `409 Conflict`.
Re-read the configuration before retrying either response.

JSON writes accept the value directly, without a `{ "value": ... }` envelope.
PUT replaces its target. PATCH merges objects and replaces lists and scalars.
Scalar field updates retain existing comments; complete replacements use the submitted document.
DELETE removes a field. Paths identify mapping keys, not array indexes; replace
an entire list to change its entries. Optional per-key `null` overrides inherit
the corresponding group value. Legacy field names are rejected by v8 writes.

| Example path | Value or purpose |
| --- | --- |
| `/config/access/api-keys` | Client authentication keys, for example `["client-key"]`. |
| `/config/api-keys` | All upstream provider groups. |
| `/config/api-keys/codex` | Codex upstream groups. |
| `/config/client/codex/optimize-multi-agent-v2` | Boolean, default `false`; applies to Codex clients across OAuth and API-key routes. |
| `/config/observability/logs/debug` | A boolean, for example `true`. |
| `/config/routing/retry/request-retry` | A number, for example `0`. |
| `/config/plugins/configs/<id>` | A plugin configuration object. |

For example, `PATCH /v8/management/config` with this body disables additional
request retries while preserving other settings:

```json
{
  "routing": {
    "retry": {
      "request-retry": 0
    }
  }
}
```

JSON reads omit TURN usernames and credentials under
`oauth.providers.codex.live-media-relay.ice-servers`; YAML reads include them.
The Home-owned revision fields
`credentials.concurrency.lifecycle-config-revision`,
`credentials.concurrency.observation-barrier-revision`, and `plugins.auth-revision`
cannot be changed through these endpoints.

### Weighted routing with session affinity

Set `routing.strategy` to `weighted-round-robin` to use per-credential integer
`weight` values (default `1`, maximum `1000000`; non-positive values are excluded).
With `routing.session-affinity` enabled, sticky requests, parent inheritance,
Guardian selections, and LCP matches also consume weighted credits without moving
existing bindings. New or reselected sessions favor under-served credentials
within the same eligible credential set. For example, with weights `3:1`, four
sticky requests to the second credential can be compensated by twelve new
requests to the first when both remain eligible.

Different priority tiers, transport preferences, and retry/cooldown candidate
sets keep separate credits; returning to a set resumes its retained credits.
Pinned requests account against the eligible pool before pinning, within the
pinned credential's priority tier and transport class, even when session affinity
is disabled. Pinned and ordinary requests share the same weighted credits. A
lower-priority binding never shifts the request ratio among higher-priority credentials.

Settled credits are capped at ±32 times the eligible pool total, so request
ratios are approximate rather than guaranteed. While reservations are in flight,
committed balances can temporarily exceed the cap; their pending offsets remain
intact until the pool settles, including when the last reservation rolls back. Sticky requests still use their binding at
the cap, but stop adding compensation when their full credit delta cannot fit.
New sessions continue repaying debt and earning credit, so excessive sticky
traffic does not starve smaller-weight peers.

Credits are local to the CPA process and reset on restart, selector replacement,
or bounded pool-cache eviction. Concurrent selections see pending credit; local
selection/binding success confirms it, while failure releases it. In Home mode,
scheduling and credit accounting remain owned by Home. With matching CPA and Home
versions, retained WebSocket responses (including Codex duplex successors) report
`home_selection.reused` through usage so Home can charge later turns without
redispatching or acquiring another concurrency slot. The scheduling model is
carried separately from the upstream model. First-turn primary usage does not
charge again. Split additional-model billing records (such as image usage) carry
`home_selection.additional` and never add scheduling charges, even when they have
independent execution IDs. Each reused execution is charged once through primary
usage; redelivery of that execution ID is deduplicated.
Compensation arrives after completion and uses Home's current eligible
pool and API-key permissions, so it remains approximate. Old peers ignore the
optional metadata; missing usage cannot compensate a reused turn.

### Codex multi-agent configuration migration

`client.codex.optimize-multi-agent-v2` is the sole runtime setting. Loading older
YAML accepts `providers.codex.optimize-multi-agent-v2`,
`oauth.providers.codex.optimize-multi-agent-v2`, and the flat
`codex.optimize-multi-agent-v2` path. The client path always wins conflicts,
including explicit `false` or `null`. If it is absent, the historical OAuth path
wins over `providers`, which wins over the flat path.

These aliases now have client-wide semantics, not OAuth-only scope. Loading does
not rewrite legacy-only settings; normalization removes aliases conflicting with
the client path. A successful v8 write migrates the aliases while preserving their
comments. Historical API paths remain usable. Home configuration publishers
need matching client schema support before emitting the new path; older YAML
payloads remain readable.

### Claude OAuth quota guard

`/config/upstream/claude/quota` accepts the following configuration. Changes
apply on reload; the guard is disabled by default.

```yaml
upstream:
  claude:
    quota:
      enabled: false # Enable usage reads and per-model holds.
      poll-interval: "1m" # Minimum 1m per enabled OAuth seat, with jitter and staggered launches.
      cap-percent: 100 # Default utilization threshold for governed model windows.
      window-caps: {} # Optional display-name caps, for example Fable: 99.
      model-windows: # Map usage display names to upstream model IDs.
        Fable: [claude-fable-5-1]
      priority-at-reset: false # Add quota_rank to the stored routing priority.
```

`five_hour` and `seven_day` are observation-only: they cannot appear in
`model-windows`, and their `window-caps` overrides cannot be below 100. The guard
never disables a credential. Keep `model-level-cooling: false` to preserve
account-wide handling of upstream 5h/7d rejections, subject to the usage
reconciliation rule below.

Response headers also update the enabled guard. The paired
`anthropic-ratelimit-unified-{5h,7d,7d_oi}-utilization` and `-reset` fields map
to `five_hour`, `seven_day`, and `Fable`, respectively. Utilization is converted
from a fraction to percent; the window's own reset supplies its deadline.
Only `model-windows` mappings can hold models (by default, `Fable` holds
`claude-fable-5-1`). Missing or invalid pairs, status flags, the generic unified
reset, and `Retry-After` cannot invent a usage observation. Polls and headers
share per-window timestamps: older or repeated observations cannot re-arm a
cleared hold.

Claude and Codex quota cooldowns (`quota` and `credential_quota`) are advisory.
A poll or response observation newer than the 429 releases them when the
reported windows show room: Claude's account and configured model windows,
bounded by configured caps; Codex's reported main and additional windows,
including reported usable credits. Observations must remain within two
polling intervals. A successful full usage read treats absent or null windows
as room and removes windows omitted by that read; partial response headers
retain other windows. A missing reset does not discard reported utilization,
and an expired reset reports room. Malformed windows fail the read. Older or
stale observations cannot release a cooldown, and poll failures do not
manufacture recovery evidence. Empty
reads use their request start to fence failures that occurred while in flight.
The cleared state is persisted and published to selection and
`GET /v8/management/credentials` together, so the panel's `cooldowns` listing
also clears without a status PATCH. Restore and selection enforce the same rule.

Until usage contradicts a quota failure, its reported retry/reset bounds the
hold, including a shorter replacement reset. Without a reported reset, a fixed
10-second probe interval applies; these providers do not use the exponential
quota backoff ladder. A 429 schedules a usage read at the next permitted
per-seat polling slot. This does not bypass the one-minute polling budget.
Independent 401/403, transient failures, forced cooldown rules, and `quota_cap`
holds retain their existing behavior.

A usage read never renews a Claude sign-in itself, but two refused checks (401)
in a row, at least a minute apart, start one renewal, once until the account
recovers or signs in anew.

`GET /v8/management/credentials` adds `quota.windows`, keyed by `five_hour`,
`seven_day`, and each model-window display name (such as `Fable`). Each value has
`utilization`, `resets_at`, and `observed_at`. These observations and the
top-level `quota_rank` (0 or 1) are runtime-only. `priority` remains the configured
file priority; selection uses their sum. One eligible seat receives rank 1,
ordered by its earliest usable governed reset, then seven-day reset and filename.
Stale windows whose reset has passed are not ranked until a fresh usage read.

For Claude OAuth seats, `quota.fable_reserve` includes `reserved`, `since` (the start
of the current observed reserve, or null), `reason`, `week_left_percent`,
`fable_left_percent`, `week_left_threshold_percent`, and `margin_threshold_percent`.
The remaining percentages are null when either measurement is missing or stale.
The default reserve begins at 20% or less of the week remaining when Fable has
at least 20 percentage points more left and both resets are over an hour away.
Set either threshold to zero to disable it. A seat must have a ready Fable model.
New and warm non-Fable requests move to another ready seat when possible.
If all ready seats are reserved, routing retains the original pool and logs
`fable_reserve_fallback`.

With the quota guard enabled, `quota.week_requests` counts successful `fable`
and `non_fable` generation requests observed by this process since its start
or the last observed weekly reset. Token-count calls are excluded. Usage polls
and response headers that first show a rollover log the preceding available
utilization and reset times, unused Fable percentage, and, at a weekly rollover,
the two request counts. These in-memory measurements start with deployment.

Guard holds appear in `cooldowns[]` with scope `model` and reason `quota_cap`.
They expire at `resets_at`; `/routing/cooldown/reset` clears them immediately,
and a later usage poll may restore a hold if the window remains full.
`routing.cooldown.save-cooldown-status: true` persists holds across restarts;
usage observations and ranks are never written to auth files.

### Paused credentials

`PATCH /credentials/status` with `"disabled": true` pauses a credential until
something says otherwise. The pause is the `disabled` key of the credential file.

- An upload under the same name, or another program's write of the file, keeps the
  pause when its JSON has no `disabled` key. The hub adds the key to the new file.
- JSON with `"disabled": false` turns the credential on. A file that the hub saved
  while the credential was on has that key, so a copy taken before the pause ends it.
- A delete ends the pause with the credential. So does a file without the key that is
  put in place while the hub is stopped.

This holds for every file whose credential is off, also when the hub switched it off
itself. A file that a plugin expands into several credentials counts as paused only when
all of them are off.

When the pause or its end cannot be saved, the status PATCH answers 500 and the credential
stays as it was. A Git, Postgres or object store writes its local copy first; when only the
remote save failed, the hub can still take the change in from that copy.

The credential's `note` can tell people why it is off and on whose word. Set it with
`PATCH /credentials/fields`, also while the credential is paused:

```json
{"name": "claude-seat.json", "note": "Off: another assistant runs on it. On the owner's word."}
```

The note is stored in the credential file, so it survives a restart. When it cannot be
saved, this call still answers 200 and the note lasts until the restart. A credential that
a plugin expanded from its file takes no note; the call answers 409. The panel shows the
whole note on the card of a credential that is off, in the compact view too.

Nothing clears the note when the credential is switched on, the panel's switch included.
That is left to whoever wrote it. An upload replaces the note with the rest of the file.

Every entry of `GET /v8/management/credentials` has a `switched_on` field. It is `null`,
or it states when the credential was last switched from off to on, and by which call:

```json
{"at": "2026-12-31T09:00:00Z", "call": "PATCH /v8/management/credentials/status"}
```

`call` is the method and path of the management call, without its query. The panel uses
the v8 path. `call` is empty when no management call did it, for example when another
program wrote the file. It can also be empty for a moment while an upload is still
running; the path then follows under the same `at`. The field is kept in memory, so it is
`null` after a restart, and for a credential that was deleted and added again. A pause, or
a later change of a credential that is on already, leaves it as it is. The v0 list does
not have it.

### Refused credentials

Every entry of `GET /v8/management/credentials` has a `refusal` field. It is
`null`, or it states that the provider refuses requests on the account and has
answered none since:

```json
{
  "reason": "forbidden",
  "http_status": 403,
  "since": "2026-12-25T07:00:00Z",
  "models": ["claude-opus-5-6"]
}
```

| Key | Meaning |
| --- | --- |
| `reason` | The word for the status: `unauthorized` (401), `payment_required` (402) or `forbidden` (403). |
| `http_status` | The status of the newest refused request. |
| `since` | When the first refused request failed, in UTC. Later refusals do not move it. |
| `models` | The models refused since then, each once, sorted, named as in `cooldowns`. Empty when the request named no model. |

- **Set** by the first request the provider answers with 401, 402 or 403. It is not
  set by a Cloudflare challenge, a model the account cannot use, a request-scoped or
  transport error, a 401 of an alternate token or one the hub could not classify, a
  failed token renewal or usage poll, or any other status. A credit-balance error
  that comes as a 400 does not set it, although `cooldowns` calls it
  `payment_required`. A 401 some providers' code raises before sending, because the
  credential has no token or no base URL, does set it. For a credential whose group
  is marked `outside`, the hub replaces the provider's text before it classes the
  error, so there a 403 for a Cloudflare challenge or for a request's content sets
  `forbidden`, and a credit-balance error sets `payment_required`. Such a credential
  comes from the configuration and has no file, so this list has no entry for it.
- **Changed** by a later refusal with another status: `reason` and `http_status`
  follow the newest one.
- **Ended** by a completed answer to a request on the credential, on any model, or by
  a new sign-in. An answer to a request sent before the latest refusal does not end
  it, nor does one the hub does not recognize as a completed generation, such as a
  token count, an answer it sees cut at the token limit, a stream it sees end with no
  terminal event, an image, audio or video result, or a Muse Code relay call. An
  automatic renewal, `/routing/cooldown/reset`, disabling the credential and a usage
  poll do not end it.

This differs from `cooldowns`, which lists running timers only: the cooldown of a
refused model ends after 30 minutes, the refusal does not. The field reports; it
never decides whether a credential is used. It carries no provider text.

The refusal is kept in memory, so a restart ends it, unless
`routing.cooldown.save-cooldown-status: true` saves it with the cooldowns. A restored
refusal ends like any other. A sign-in the saved state could not record, because the
server was stopped or saving was off, does not remove it: it then stands until the
next completed answer.

Under a parent hub (CLIProxyAPIHome) the field is `null`, as `cooldowns` is. The v0
list does not have it.

### Claude seat reserve

A Claude seat can keep part of its own quota back from the pool. Set
`quota_window_caps` on the seat with `PATCH /credentials/fields`; it is stored in
the seat file, so it survives a restart:

```json
{"name": "claude-seat.json", "quota_window_caps": {"Fable": 80, "seven_day": 70}}
```

Each key is `five_hour`, `seven_day` or a `model-windows` display name; each value
is greater than 0 and at most 100. `null` removes the ceilings. At every pick the
seat is held for a window's models once that window's reported utilization reaches
its ceiling: a model window (`Fable`) holds only the models mapped to it, while
`five_hour` and `seven_day` hold every model. A held seat is refused like a seat in
cooldown, so when every other seat is out the request gets a 429 with the reset
time; it never fails over to the reserve. A window with no figure (for example
before the first usage read after a restart), a figure older than three poll
intervals, or a figure from a window that has already reset holds the seat until a
fresh read arrives, and the log says so (`claude quota: reserve stale`). The
reserve needs `upstream.claude.quota.enabled: true`: without usage reads every
capped window stays held. A seat held at a `seven_day` ceiling is not a target for
any placement, including the Opus preference for Fable-held seats.

`POST /claude/reserve-override` lifts the ceilings for a bounded time:

```json
{"auth_index": "...", "credential_generation": "...", "by": "who, on whose word", "reason": "optional", "until": "optional RFC 3339", "windows": ["optional subset"]}
```

`credential_generation` must match the seat as the caller read it (409 otherwise)
and `by` is required. The override lifts every ceiling unless `windows` names some,
until `until`, which must be after now and no later than the first reset among the
lifted ceilings; without `until` it runs to that reset, and when no window reports a
reset it is bounded by one day. The record (`by`, `at`, `until`, `reason`) is stored
in the seat file as `quota_caps_override`, which `PATCH /credentials/fields` refuses
to write. `DELETE /claude/reserve-override` with the same `auth_index`,
`credential_generation` and `by` ends it now. Both log the change
(`claude quota: reserve override on` / `off`); an override reaching its end is
logged once as `claude quota: reserve override expired`.

`GET /credentials` adds `quota_reserve` to a seat with ceilings: each window's
`cap`, `utilization`, `observed_at`, `resets_at`, `state` (`open`, `held`, `stale`
or `lifted`) and `all_models`, the `held` windows, `lifted`, and the `override`.
The quota page shows it on the seat's card, with a Lift control (confirmed first)
and End now while lifted.

### Client-key policies

`access.api-key-policies` holds optional rules per client key, keyed by the key
itself: a `label`, the `allowed-groups` the key may use, and `monthly-caps` per
group (`usd` the upstream reported, `tokens` per model, `model-tokens` per named
model). A key without an entry keeps every group and has no cap. Because the
policies are a map, one key's entry is added with
`PATCH /config/access/api-key-policies` and removed with
`DELETE /config/access/api-key-policies/<key>`, and neither touches another key.
A named group is a Claude API-key group, `api-keys.claude[].name`. API keys of
every other provider form `<provider>-api-key` whatever their group's name, and
OAuth credentials form `<provider>-oauth`.

A group a key may not use is never a candidate for its requests. A group on
which the key has reached a cap is left out until the UTC month turns; when no
other group can serve, the key is answered `429` with
`monthly cap reached; resets at <time>` and `Retry-After`. The hub keeps the
use per key (by SHA-256, never in clear), group, model and UTC day in
`<config>.client-key-usage` beside the configuration file, so a restart keeps
the month. `GET /observability/usage/client-keys` returns:

```json
{
  "month": "2026-12",
  "resets_at": "2027-01-01T00:00:00Z",
  "warn_share": 0.8,
  "rows": [
    {
      "label": "machine-1", "key_id": "3f1c0e9a7b21", "group": "outside-a", "model": "claude-sonnet-4-5",
      "requests": 12, "input_tokens": 4100, "output_tokens": 900, "cache_read_tokens": 0, "cache_write_tokens": 0,
      "cost_usd": 0, "cost_reports": 0, "group_cost_usd": 0, "cap_tokens": 6000,
      "share_used": 0.83, "warn": true, "cap_reached": false
    }
  ]
}
```

The hub also logs one warning per key, group, limit and month when a key
passes 80 percent of a cap.

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/server/server-id` | GET | Get the active deployment UUID. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. |
| `/routing/session-affinity` | DELETE | Release session-affinity bindings for one `session_id` or one credential (`auth_index` / `name`). |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/client-keys` | GET | Get each client key's month-to-date use per credential group and model, its caps, the share used and the 80 percent `warn` mark (see Client-key policies). |
| `/observability/claude-cache` | GET | Get today's and yesterday's Claude cache writes (five minutes, one hour) and reads per client, and whether `claude-header-defaults.one-hour-cache` is on. In memory; resets on restart. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/credentials/verify` | POST | Run an operator-triggered, account-pinned inference verification using an isolated session and minimal 1-token prompt. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET, POST | Start built-in or plugin OAuth (supports `name`/`auth_index` for targeted credential recovery and optional `verify` opt-in). |
| `/oauth/siwc/bind` | POST | Start SIWC binding to an existing file-backed Codex OAuth credential. |
| `/oauth/siwc/status` | GET | Read local SIWC credential status (`off`, `valid`, or `invalid`). |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/plugins` | GET | List installed plugins (registered entries include runtime `priority`, `fused`, `artifact_sha256`, `runtime_generation`, and active `management_routes`; disabled or fused plugins advertise empty `management_routes`). |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugin-routes/<id>/<subpath>` | GET, POST, PUT, PATCH, DELETE, HEAD | Atomically invoke a plugin-owned management route (`/v0/management/<subpath>`) using a dedicated prefix isolated from core `/v8/management/*`, `/v0/management/*`, and `<provider>-auth-url`; requires `X-CPA-Plugin-Generation` (per-process monotonic positive integer with random startup offset) and accepts optional `X-CPA-Plugin-SHA256` (64-char hex digest, recommended to verify binary identity across restarts). (`OPTIONS` is handled by global CORS preflight.) |
| `/plugins/store` | GET | List the plugin store (supports optional `?refresh=true` to bypass cached release checks). |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

## Credential model aliases

`POST /credentials` and `PATCH /credentials/fields` accept `model_aliases` as an
array of objects or `null`. The canonical field takes precedence over the legacy
`model-aliases` spelling. For example, `[{"name":"upstream","alias":"public","force-mapping":true}]`
routes `public` to `upstream`. Use JSON booleans for `fork`, `force-mapping` and
`openapi`. Invalid types and nested alias patches are rejected before saving
the credential. Patching the field with `[]` or `null` clears the override.
Aliases in `models`, plugin defaults and global rules can still apply.

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`, `xai`, `devin`,
`copilot`, `meta`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. To target recovery
at a specific existing credential, pass `name` (or `auth_index`) via query parameter
or POST JSON body; authenticating a different account will be rejected rather than
overwriting or clearing the target credential's recovery state. By default, post-login
inference verification is not executed automatically to avoid unexpected token
consumption; operators may explicitly opt in by passing `verify: true` (and optional
`verify_model`) when starting the targeted login, or trigger verification explicitly
after adoption via `POST /v8/management/credentials/verify` (`{"name":"<file>","model":"<optional-model>"}`).
The login response includes the authorization URL and a session `state` (plus `target_auth_id`
when targeted). Use that state for status queries and cancellation.

For Claude (`provider=claude`, also accepted as `anthropic`), `redirect=code`
selects `https://platform.claude.com/oauth/code/callback`, which displays a
copyable `CODE#STATE`. This supports a hub reached through a relay where the
customer's localhost callback cannot be served. Omitting `redirect`, passing an
empty string, or using `redirect=localhost` keeps the existing
`http://localhost:54545/callback` redirect. The response includes
`"redirect":"code"` or `"redirect":"localhost"`, and the subsequent token exchange
uses the same redirect as the authorization URL.

For POST, put `provider` and `redirect` in the JSON body:

```http
POST /v8/management/oauth/auth-url
Authorization: Bearer <management-key>
Content-Type: application/json

{"provider":"claude","redirect":"code"}
```

The legacy `GET /v0/management/anthropic-auth-url?redirect=code` accepts the same
option. Other redirect values return HTTP 400 with
`{"error":"redirect must be code or localhost"}`; a non-string JSON value also
returns 400. Combining `redirect=code` with `is_webui=true` returns HTTP 400 because
the localhost callback forwarder is not used for the code page. Other providers
ignore this option. The CLI and device login flows retain their existing behavior.
Submit the copied value with the returned state, for example
`{"provider":"anthropic","code":"CODE#STATE","state":"STATE"}` to the callback
endpoint, then poll login status as usual.

Callbacks accept `provider`, `state`, `code`, and `error` as GET query parameters
or POST JSON fields. POST also accepts `redirect_url` containing the complete
callback URL. If `provider` is omitted, it is inferred from the pending state;
an explicit provider must match that state. Poll until the status is `ok` or
`error`; `wait` means the login is still pending. Callback acceptance alone does
not mean credential exchange and persistence have completed.

Import uses `POST /v8/management/oauth/import?provider=vertex`. The `provider`
query parameter is required; Vertex is currently the supported import provider.

### Sign in with ChatGPT (SIWC) binding

SIWC is a second credential partition of an existing Codex credential, not a new
provider. This flow is available only in standalone CPA with local file-backed
Codex OAuth credentials. Home mode and non-file storage backends are not supported.

Start a binding with management authentication:

```http
POST /v8/management/oauth/siwc/bind
Authorization: Bearer <management-key>
Content-Type: application/json

{"name":"codex-example.json"}
```

`name` identifies an existing managed credential by its ID or file name; it is not
an arbitrary filesystem path. The credential must contain nonempty outer Codex
access and refresh tokens. A successful start returns:

```json
{
  "status": "ok",
  "url": "https://auth.openai.com/api/accounts/authorize?...",
  "state": "<random-state>",
  "flow": "siwc_bind",
  "expires_in": 300
}
```

Opening the returned URL starts authorization. Its redirect URI is fixed to
`http://127.0.0.1:1455/auth/callback`. This endpoint does not start a listener on
port 1455: for remote deployments, paste the complete URL from the browser address
bar, even if the loopback page cannot be reached, and submit it to the server:

```http
POST /v8/management/oauth/callback
Content-Type: application/json

{"provider":"codex","redirect_url":"http://127.0.0.1:1455/auth/callback?state=<state>&code=<code>&client_id=<issued-client-id>"}
```

The v8 callback also accepts `state`, `code`, and `client_id` directly as POST JSON
fields or GET query parameters. SIWC requires the **issued** `client_id` from the
callback; the authorization URL's `dynamic_agent_client` is not a substitute.
Error callbacks can supply `error` instead of `code` and `client_id`. Conflicting
parameters are rejected. The target, PKCE verifier, device ID, and redirect URI
are retained on the server and cannot be changed by a callback. Callback values
are handed directly to the SIWC session rather than written to legacy callback
files. Neither callbacks nor status responses return tokens.

Poll `GET /oauth/status?state=<state>` until `ok` or `error`. `wait` means binding
has not completed, including while tokens are being exchanged. Success means the
new `siwc` partition and `use_siwc=true` have been saved and published to the auth
manager. Other credential fields are retained. Rebinding explicitly replaces the
SIWC partition and reuses a valid existing device ID.

`DELETE /oauth/session?state=<state>` cancels a pending binding. Cancellation that
wins the commit gate prevents saving a late token response; cancellation after
commit returns `cancelled:false`. Duplicate callbacks and a second pending binding
for the same credential return `409`. Missing targets return `404`; ineligible
targets and incomplete callbacks return `400`. Deleting or replacing the target
through the v8 credential API invalidates its pending binding. An old server
returns `404` for the start endpoint; clients must not fall back to ordinary Codex
login. Sessions are process-local, expire after five minutes, and do not survive
restart; deployments with multiple independent instances require session affinity.

Query local SIWC status for a Codex credential with `GET /v8/management/oauth/siwc/status?name=<name>` (or `?auth_index=<auth_index>`). The endpoint reads local credentials and runtime rejection state without triggering refresh or upstream verification requests, and returns `{"status": "off" | "valid" | "invalid"}`.

For Codex entries, `GET /credentials` includes these non-secret summary fields:

| Field | Type | Meaning |
| --- | --- | --- |
| `siwc_bind_supported` | boolean | This credential is eligible for the binding flow. Missing means unsupported. |
| `use_siwc` | boolean | Requests are configured to use the nested SIWC credential. |
| `siwc_status` | string | Local SIWC status: `off`, `valid`, or `invalid`. |
| `siwc_bound` | boolean | SIWC access token, refresh token, and issued client ID are present; not a live validity check. |
| `siwc_expires_at` | optional RFC3339 string | Stored SIWC expiration, when available. |
| `access_token_expires_at` | optional RFC3339 string | Active access token expiration deadline, when available. |
| `next_refresh_after` | optional RFC3339 string | Next scheduled automatic refresh check, when in the future. |
| `requires_sign_in` | boolean | Automatic renewal failed with a terminal grant rejection and independent sign-in is required. For Claude, "Refresh token not found or invalid" is terminal only when Claude repeats it two minutes or more after the first time, because a renewal lost to a second renewer gets the same words. A renewal by hand of an account whose calls are already refused is stricter: there any refused grant is terminal at once. |
| `renewal_state` | string | Renewal lifecycle state: `sign_in_required`, `expired_sign_in_required`, `retry_scheduled`, `awaiting_first_renewal`, or `renewal_verified`. |
| `recovery_stage` | string | Post-login runtime adoption and verification stage: `sign_in_required`, `quota_blocked`, `loaded`, `inference_verified`, or `renewal_verified`. |
| `adopted` | boolean | Whether the current credential version is loaded in the running auth manager. |
| `inference_verified` | boolean | Whether the current credential version has completed an inference response. |
| `renewal_verified` | boolean | Whether the current credential version has completed an automatic refresh cycle. |
| `refresh_error` | optional object | Sanitized last refresh failure (`code`, `message`, `http_status`) with no tokens, codes, or URLs. |
| `next_action` | optional string | Required operator recovery action (`sign_in` when `requires_sign_in` is true). |
| `recovery_hint` | optional string | Operator guidance explaining instance-scoped OAuth recovery when `requires_sign_in` is true. |
| `renewal_event` | optional object | Deduplicated structured event (`renewal_sign_in_required`) for terminal renewal failures. |

The v0 callback and credential-list contracts are unchanged. SIWC activation,
unbinding, and standalone SIWC credential creation are not separate management
operations in this release.

## Session affinity release

Release session-affinity bindings without restarting the server or interrupting
in-flight requests:

- Release one session:
  ```http
  DELETE /v8/management/routing/session-affinity?session_id=<session_id>
  Authorization: Bearer <management-key>
  ```
- Release every binding held by one credential (by `auth_index` or `name`):
  ```http
  DELETE /v8/management/routing/session-affinity?auth_index=<auth_index>
  Authorization: Bearer <management-key>
  ```
  ```http
  DELETE /v8/management/routing/session-affinity?name=<credential_name>
  Authorization: Bearer <management-key>
  ```

Parameter rules and response semantics:

- `session_id` and credential selectors (`auth_index` / `name`) are mutually
  exclusive. Passing neither or both returns `400 Bad Request`.
- In credential mode, an unknown credential returns `404 Not Found`.
- Releasing a session (or credential) with no active bindings is idempotent and
  returns `200 OK` with `"removed": 0`.
- When `routing.session-affinity` is disabled, the endpoint returns `200 OK`
  with `"active": false` and `"removed": 0` (credential lookup still validates
  that the target exists).
- Requests already in flight are unaffected and cannot restore a released
  binding; subsequent requests for released sessions re-select under current
  priorities.

## v0 compatibility

The `/v0/management` endpoints keep their original paths and payloads. In
particular, `GET /v0/management/config` does not add `server-id` to its JSON.
Existing contracts include
provider-specific OAuth login URLs, callbacks, status queries, and cancellation.
For example, `GET /v0/management/codex-auth-url` and
`GET /v8/management/oauth/auth-url?provider=codex` start the same login flow.

Legacy flat configuration endpoints such as `/debug`, `/request-retry`, and
`/codex-api-key` exist under `/v0/management` only.
`/v0/management/api-keys` continues to manage client authentication keys; the v8
equivalent is `/v8/management/config/access/api-keys`.

Legacy-only configuration files keep their layout until a successful v8
configuration write. When both layouts specify a field, the new field takes
precedence and its legacy equivalent is removed. V0 setters keep legacy-only
files in their original layout; existing v8 files are saved in the latest v8
layout. `PUT /v0/management/config.yaml` still replaces the complete file and
accepts legacy, new, or mixed layouts, normalizing v8 documents on save.

Plugin OAuth uses the shared v8 login endpoint. Other plugin-defined HTTP
extensions retain their declared `/v0/management` routes.
