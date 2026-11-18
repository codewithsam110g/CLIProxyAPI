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

## Configuration endpoints

All paths below are relative to `/v8/management`.

| Path | Methods | Description |
| --- | --- | --- |
| `/config` | GET, PUT, PATCH | Read, replace, or merge the complete configuration as JSON. |
| `/config.yaml` | GET, PUT | Read or replace the complete configuration as YAML. |
| `/config/<section>/<field>` | GET, PUT, PATCH, DELETE | Read or modify a section or field using its path in the v8 tree. |

GET renders the persisted configuration in the v8 layout without migrating the
file or adding omitted runtime defaults. Successful v8 configuration writes save
the latest layout; reads and rejected writes leave the file unchanged.
Historical v8 paths and request bodies remain accepted as aliases.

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
| `/config/routing/session-quota` | Session-balanced quota reserves and polling (fork extension), for example `{"short-window-reserve-percent":5}`. |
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

## Operational endpoints

All paths below are relative to `/v8/management`. Request and response bodies
retain the corresponding business operation's fields.

| Path | Methods | Description |
| --- | --- | --- |
| `/config/upstream/<provider>` | GET, PUT, PATCH, DELETE | Manage shared provider settings. |
| `/server/latest-version` | GET | Get latest release information. |
| `/requests/api-call` | POST | Make an authenticated upstream call. |
| `/routing/cooldown/reset` | POST | Clear credential cooldown. |
| `/routing/sessions` | GET | Session-balanced routing snapshot (fork extension). |
| `/routing/sessions/move` | POST | Request a deferred account move with expected binding generation (fork extension). |
| `/routing/accounts/drain` | POST | Stop/resume new assignments to an account (fork extension). |
| `/routing/accounts/refresh-quota` | POST | Poll Claude/Codex usage now for one account or all (fork extension). |
| `/routing/model-definitions/<channel>` | GET | Get model definitions. |
| `/observability/logs` | GET, DELETE | Read or clear application logs. |
| `/observability/logs/errors` | GET | List error-log files. |
| `/observability/logs/errors/<name>` | GET | Download an error-log file. |
| `/observability/logs/requests/<id>` | GET | Get a request log. |
| `/observability/usage/api-keys` | GET | Get API-key usage. |
| `/observability/usage/queue` | GET | Get queued usage events. |
| `/credentials` | GET, POST, DELETE | List, upload, or delete credential files. |
| `/credentials/models` | GET | Get credential models. |
| `/credentials/download` | GET | Download a credential file. |
| `/credentials/status` | PATCH | Change credential status. |
| `/credentials/fields` | PATCH | Change credential fields. |
| `/credentials/refresh` | POST | Refresh credentials. |
| `/oauth/import?provider=vertex` | POST | Import a Vertex service account using a multipart `file` upload. |
| `/oauth/auth-url?provider=<provider>` | GET | Start built-in or plugin OAuth. |
| `/oauth/siwc/bind` | POST | Start SIWC binding to an existing file-backed Codex OAuth credential. |
| `/oauth/siwc/status` | GET | Read local SIWC credential status (`off`, `valid`, or `invalid`). |
| `/oauth/status?state=<state>` | GET | Get login status. |
| `/oauth/session?state=<state>` | DELETE | Cancel a login session. |
| `/oauth/callback` | GET, POST | Submit an OAuth callback. |
| `/plugins` | GET | List installed plugins. |
| `/plugins/<id>` | DELETE | Delete a plugin. |
| `/plugins/store` | GET | List the plugin store. |
| `/plugins/store/<id>/install` | POST | Install or update a plugin. |
| `/plugins/<id>/quota` | GET, POST, DELETE | Read, fetch, or reset plugin quota. |

## OAuth

The login URL is shared by all providers. Set the required `provider` query
parameter to `claude`, `codex`, `antigravity`, `kimi`, `kimi-ai`, `xai`, `devin`,
`meta`, or a registered plugin provider ID. For example:

```http
GET /v8/management/oauth/auth-url?provider=codex
Authorization: Bearer <management-key>
```

Keep any provider-specific login parameters in the query string. The login
response includes the authorization URL and a session `state`. Use that state
for status queries and cancellation.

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

The v0 callback and credential-list contracts are unchanged. SIWC activation,
unbinding, and standalone SIWC credential creation are not separate management
operations in this release.

## v0 compatibility

The `/v0/management` endpoints keep their original paths and payloads, including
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

## Session-balanced routing extension

These routes share the v8 management authentication boundary.

### Configuration

`routing.session-quota` is read and written like any other config group (`GET`/`PUT`/`PATCH`/`DELETE` on `/config/routing/session-quota` or one of its fields) and is applied on save without a restart. It applies only while `routing.strategy` is `session-balanced`.

| Key | Type | Default | Meaning |
| --- | --- | --- | --- |
| `short-window-reserve-percent` | number, 0 to 50 | `5` | Stop an account once its short window (Claude 5-hour, Codex primary) has this much or less remaining. |
| `long-window-reserve-percent` | number, 0 to 50 | `2` | The same for the long window (Claude 7-day, Codex secondary). |
| `poll-interval` | duration string | `"5m"` | How often the proxy polls Claude and Codex usage. `"0"` disables background polling. Otherwise at least `"1m"`. |

An absent key means its default; `DELETE` on a field returns it to the default. A reserve of `0` is valid and means "stop only when the window is used up". Out-of-range reserves, an unparsable `poll-interval` and one between `0` and `1m` are rejected: a write returns 422 and leaves the file unchanged, and loading a config file that contains one fails. Unknown keys under `session-quota` are rejected by v8 validation.

### Snapshot

`GET /routing/sessions` returns `enabled`, `sessions`, `accounts`, the polling and reserve settings in force, and optional `state_error`. Disabled mode returns `enabled:false`, empty arrays, `quota_poll_interval_seconds: 0` and the configured reserves. Snapshot data contains routing metadata and canonical token counters, never provider credentials.

```json
{
  "enabled": true,
  "quota_poll_interval_seconds": 300,
  "short_window_reserve_percent": 5,
  "long_window_reserve_percent": 2,
  "accounts": [
    {
      "id": "codex-user@example.com",
      "label": "user@example.com",
      "provider": "codex",
      "disabled": false,
      "draining": false,
      "recent_sessions": 2,
      "remaining_percent": 3,
      "observed_at": "2026-10-22T08:15:03.412Z",
      "quota_stopped": true,
      "quota_exhausted": false,
      "quota_stop_reason": "5-hour window at 3% remaining (reserve 5%)",
      "windows": [
        {"kind": "short", "label": "5-hour", "remaining_percent": 3, "reset_at": "2026-10-22T10:30:00Z", "reserve_percent": 5, "stopped": true},
        {"kind": "long", "label": "weekly", "remaining_percent": 61, "reset_at": "2026-10-25T00:00:00Z", "reserve_percent": 2, "stopped": false}
      ],
      "last_poll_at": "2026-10-22T08:15:03Z",
      "last_poll_success_at": "2026-10-22T08:15:03Z",
      "last_poll_error": ""
    }
  ],
  "sessions": []
}
```

- `remaining_percent` (account) is the smallest remaining percentage across the fresh windows, or `null` when the observation is missing or older than five minutes. Within a window, `remaining_percent` follows the same rule and is also `null` once the window's `reset_at` has passed.
- `windows` lists the account's Claude/Codex windows, short first. It holds a window while the latest observation includes it or a stop on it is still held (a stop outlives the observation that caused it, so such a window shows `stopped: true` with `remaining_percent: null`). Before any observation an OAuth account lists both windows with `remaining_percent: null` and `stopped: false`. API-key accounts and other providers list `[]`.
- `kind` is `short` or `long`. `label` is `5-hour`, `weekly`, or `monthly` (a Codex long window the provider reports as about a month long). A Codex window is classified by its reported length when present, so a plan that reports only a weekly window as "primary" is a `long` window with the long reserve.
- `reset_at` is RFC 3339 UTC, or `""` when unknown or already passed. `reserve_percent` is the reserve applied to that window now.
- `quota_exhausted` is true for a provider-enforced stop (confirmed quota or a window at 0% remaining). `quota_stopped && !quota_exhausted` means the account is inside its reserve: it is used only when every compatible account is in reserve.
- `quota_stopped` and `quota_stop_reason` describe all stops on the account. Reasons read `5-hour window at 3% remaining (reserve 5%)`, `weekly window at 1% remaining (reserve 2%)`, `confirmed credential quota` or `confirmed quota exhaustion`; several are joined with `; `.
- `last_poll_at` is when the latest poll attempt finished, `last_poll_success_at` when the latest successful one did, and `last_poll_error` a short classification of the latest failed attempt such as `HTTP 401`, `HTTP 429`, `token refresh failed`, `request failed` or `unparseable response` (it never contains a token or response body; `""` after a success). Unpolled accounts have `""` for all three.

A window at or below its reserve stops the account for new assignments and moves its pinned conversations on their next safe request, as long as another compatible account is outside its reserve. Reserves are soft: when every compatible account is inside its reserve, conversations stay on their account and new ones go to the account with the most room; only exhausted accounts (`quota_exhausted`) are never used. Stops survive stale or missing observations until the window reaches its reported reset or a newer fresh observation shows it above that window's reserve. Raising a reserve stops accounts already inside it immediately. Lowering one releases a stop only when a fresh observation confirms the window is above the lower reserve (with polling enabled, the proxy polls right away when a reserve changes). A poll failure never stops or releases an account.

### Refresh

`POST /routing/accounts/refresh-quota` polls provider usage now and waits for the result. The body is `{"auth_id":"account-id"}` for one account, or `{}` (or empty) for every Claude and Codex OAuth account that can be polled. It returns 409 when session-balanced is not enabled, 404 for an unknown `auth_id`, 400 for an `auth_id` that cannot be polled (not a Claude/Codex OAuth credential, disabled, or terminally unauthorized) or a malformed body, and 503 if quota polling is unavailable.

```json
{"status": "ok", "coalesced_auth_ids": ["codex-user@example.com"], "accounts": [ /* the updated account entries, as in the snapshot */ ]}
```

An account whose poll finished less than 15 seconds ago is not polled again; its id is listed in `coalesced_auth_ids` and its entry reports that poll's outcome. An account already being polled is joined rather than polled twice. A failed poll still returns 200: read `last_poll_error` on the entry.

### Controls

`POST /routing/accounts/drain` accepts `{"auth_id":"account-id","draining":true}`. The boolean is required, including when resuming with false. Existing sessions keep their account.

`POST /routing/sessions/move` accepts `{"id":"binding-id","auth_id":"target-id","expected_generation":1}`. The target must be compatible, available and non-draining. The response reports pending status; migration happens only on a subsequent safe request. Stale generations and incompatible targets return 409. Missing/invalid fields return 400. Mutation endpoints return 409 when session-balanced is not enabled.

See [fork policy](../FORK.md) for persistence, failure classification, polling and continuation constraints.

## Read-only portal access API

The v8 management portal supports named, owner-managed viewers. All endpoints below are under `/v8/management/portal` and require management to be available; remote requests follow the management remote-access policy. Responses use `Cache-Control: no-store`. Errors have the form `{"error":{"code":"...","message":"..."}}`.

The owner uses the existing management credential. A viewer uses only `X-Portal-Session`; it is not an inference key or management key. A request containing both viewer and owner credential headers is rejected. Viewer headers are permitted only on `GET /session`, `GET /status`, and `POST /logout`; all other paths and methods reject them. Login takes no credential headers. CORS preflight remains available.

- `POST /login`: `{username,password}` returns `{session_token,expires_at,principal}`. Incorrect credentials return `portal_authentication_failed`; throttling returns `portal_login_throttled` with `Retry-After`.
- `GET /session`: owner or viewer returns `{principal,expires_at}`. The owner expiry is null. The principal contains `id`, `username`, `role`, and server-assigned `capabilities`.
- `POST /logout`: viewer only; revokes that session and returns 204.
- `GET /status`: owner or viewer returns server time, availability, truncation and up to 256 safe account rows. Each row contains an opaque ID, a portal alias or generic label, a provider category, availability, nullable model count, and quota windows with nullable values and freshness. Reads do not refresh providers or reconcile quota state. Missing state returns `portal_unavailable`.
- Owner only: `GET /users`, `POST /users` with `{username,password}`, `PATCH /users/:id` with `{enabled}`, `PUT /users/:id/password` with `{password}`, and `DELETE /users/:id`. User responses contain only ID, username, enabled state, creation/update times and active-session count. Password reset, disable and deletion revoke existing sessions.
- Owner only: `GET /account-labels` lists account references with private auth IDs and administrative labels, and `PUT /account-labels/:id` with `{label}` sets or clears an alias visible to viewers. Labels are limited to 64 printable characters.

Usernames normalize to lowercase ASCII and passwords must contain 12–72 UTF-8 bytes. Sessions expire after eight hours; only token digests are stored. State is protected beside the configured YAML file, outside the provider auth directory, with one server owner and a durable write marker. A missing config path, unsafe storage location, unsupported platform, corrupt state, uncertain write, or competing owner makes portal access unavailable without disabling ordinary owner management. An interrupted write marker requires an operator to inspect and recover the state before portal access can resume; do not delete it blindly.

Clients may retain a viewer token in tab-scoped session storage for reload continuity. Session storage is accessible to JavaScript running in the page and does not protect against XSS. Never put viewer passwords, session tokens or management credentials in URLs or logs. Viewer mode must not fetch the full owner configuration or privileged APIs.
