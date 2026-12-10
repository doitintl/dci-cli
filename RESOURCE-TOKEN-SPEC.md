# Design spec: `dci auth token`, short-lived bearer tokens for DCI-protected resources

Status: **draft for CLI owner review**, not implemented. Written 2026-12-07,
updated 2026-12-10 with the CLI owners' decisions on Q1 to Q6 (§15) and
the proposed answer to Q7: use the existing DCI CLI release process. Two phases. **Phase 1** ships once the CLI
owners approve the spec and auth-service has deployed doiteng/omni#74691
plus two small additions (§10.1). **Phase 2** is a long-term target that
waits on decisions only core-services can make (§10.2); it is not approved.
`DCI_API_KEY_FILE` (§6) was approved on its own and ships first, as a
separate PR (§12 R0). Until phase 1 ships and customers have moved, the
existing helpers stay in use (§13).

Audited at commit `67ff800` of this repo, and against the console
authorization server (omni `services/auth-service`) on `dev` and on
omni#74691 at head `5024bae0bd8`. The 2026-12-10 update re-checked
`dciConfigDir`, `ensureConfig`, `writeConfig` (main.go), the search synonyms
(command_search.go) and hidden-command handling in the catalog
(command_catalog.go) at the same commit. Every claim about existing code
cites the function and file it comes from.

Scope: one generic command that prints a short-lived, audience-bound bearer
token for any resource that DCI's authorization server protects, so coding
clients (Claude Code, Codex, SDK scripts) can call a DCI-protected gateway
or API without a product-specific fork of this CLI. The first consumer is
the private `dci-flex` helper (doiteng/taskonomics-infrastructure#216),
which overlays its own PKCE login, token cache and service-account exchange
onto a pinned fork of this CLI and ships as a separately signed and
notarized binary. This spec moves the generic part of that work here and
leaves the CLI with no Flex or MCP knowledge.

```
dci auth token --resource <url> [--scope <s>]... [--login]
```

---

## 1. Summary

### 1.1 Phases

| | Phase 1 (ship first) | Phase 2 (long-term target) |
|---|---|---|
| Human path | Per-resource PKCE login, once per resource, `--login` (§4) | Exchange the `dci login` session (RFC 8693), no second login (§5) |
| Service accounts | Exchange a console-iam service-account token (§6) | Same, plus personal DCI API keys as subjects |
| Stored per resource | Rotating refresh token (30-day session) plus the access token | Only the access token; phase 2 deletes the phase 1 refresh tokens |
| auth-service needs | omni#74691 deployed, plus P1 and P2 (§10.1) | A1 to A8 and the core-services decisions D1 to D5 (§10.2) |
| Command surface | `dci auth token --resource R [--scope S] [--login]` | Unchanged; `--login` is still needed for resources that stay on the phase 1 flow (§5.3) |

### 1.2 Decisions

| # | Decision | Choice | § |
|---|---|---|---|
| T1 | Command | `dci auth token --resource <url>` prints the token and nothing else on stdout; prompts and errors go to stderr; exit codes from the error contract | §3 |
| T2 | Phase 1 human path | Per-resource authorization-code login with PKCE on a random loopback port, built on `login_page.go`; helper calls refresh it and never open a browser | §4 |
| T3 | Phase 2 human path | Exchange the existing `dci login` session for a resource token; removes the per-resource refresh token | §5 |
| T4 | Service accounts | `DCI_API_KEY` (as today) plus a new CLI-wide `DCI_API_KEY_FILE`, shipped first in its own PR; the key is the exchange subject, never sent to the resource | §6 |
| T5 | Scopes and endpoints | Scopes from the resource's protected-resource metadata (RFC 9728), endpoints from the issuer's metadata (RFC 8414); one generic client ID; no product knowledge in the CLI | §7 |
| T6 | Trust | Credentials only ever go to the issuer `dci login` already uses, and only for a resource whose metadata names that issuer | §7.3 |
| T7 | Cache | One file per issuer, resource and identity under the CLI cache dir, serialized with `github.com/gofrs/flock`, atomic writes | §8 |
| T8 | Renewal | Print a token, cached or fresh, only while ≥135 s remain (a 120 s client cache plus 15 s skew); fail rather than serve a token that cannot outlive the client's cache | §3.3 |
| T9 | Logout | `dci logout` revokes and deletes every per-resource session for the configured issuer | §9 |
| T10 | AI federation | Keep the `provided` vend path separate; share subject lookup and lifetime arithmetic only | §11 |
| T11 | Rollout | `DCI_API_KEY_FILE` first; then `token` as a hidden subcommand of a visible `auth` group, server-gated with no env flag, until the first gateway works with it on prod | §12 |
| T12 | Migration | `dci-flex` and the fork's `dci gateway credential` stay in use until phase 1 ships and customers have moved; they are removed only then | §13 |

## 2. Current state (verified)

### 2.1 What `dci login` is

- **Profile.** `writeConfig` (main.go) writes a restish
  `oauth-authorization-code` profile: authorize URL
  `https://console.doit.com/sign-in/oauth`, client ID `cli`, token URL
  `https://console.doit.com/api/auth/token`, no scopes.
- **Flow.** `authorizationCodeTokenSource.Token` (login_page.go) runs PKCE
  S256 against that profile with the fixed redirect `http://localhost:8484`
  (`getRedirectURL`), manual code paste on a TTY when the browser cannot
  reach the callback, and the branded success/error pages.
- **Token.** The cached access token (`dci:default.token` in restish's
  `cache.json` under `restishCacheDir()`) is an **HS256** JWT with
  `iss: "doit"`, `aud: "cmp"`, a one-hour lifetime, and user plus Doer claims
  (`cachedTokenClaims`, main.go). The refresh token sits next to it in
  `dci:default.refresh`. auth-service's legacy `refresh_token` branch
  (`authGenerateAccessToken.ts`) returns the same refresh token, so the
  session refresh token does not rotate.
- **Logout.** `dci logout` (registerAuthCommands, main.go) clears the four
  cache keys locally. There is no server-side revocation of the `cli`
  session.
- **API keys.** `DCI_API_KEY` is injected into the same cache slot as a
  never-expiring Bearer (`applyAPIKeyAuth`, main.go). It is the only way the
  CLI configures a non-interactive identity today; personal API keys and
  console-iam service-account tokens both go in that variable.

Two consequences:

1. The session token is a broad, symmetric-key credential for the whole
   console API. A resource server cannot verify it without the signing
   secret, and handing it to one would hand over the whole API. It must
   never be sent to a resource. (The `dci gateway credential` command in the
   `doiteng/dci-cli` fork that #216 pins does exactly that; §13 plans its
   retirement once customers have moved.)
2. The fixed `localhost:8484` callback is shared by every `dci login`. A
   per-resource login cannot depend on it.

### 2.2 What auth-service on `dev` supports

- **Token exchange exists, in the other direction.** The only
  `urn:ietf:params:oauth:grant-type:token-exchange` branch
  (`authGenerateAccessToken.ts`) requires the MCP server's confidential
  client (`isTokenExchangeClientAuthenticated`), accepts only an
  audience-bound MCP access token carrying `mcp:tools` as the subject
  (`exchangeMcpAccessTokenForUpstreamToken`), and issues a legacy `cmp`
  token. It widens an MCP token into a console token for a trusted server.
- **Issuer metadata exists.** `oauthAuthorizationServerMetadata` serves
  RFC 8414 metadata at `/.well-known/oauth-authorization-server`
  (authorization, token and revocation endpoints, `resource_indicators_supported`,
  public clients with `token_endpoint_auth_methods_supported: ["none"]`),
  routed to auth-service by the console load balancer and the Cloudflare
  console hosting rules.

Nothing on `dev` accepts the `dci login` session as an exchange subject.

### 2.3 What omni#74691 adds

omni#74691 (`feat(auth): issue scoped Flex inference credentials`, head
`5024bae0bd8`) moves resource-token issuance behind a registry in
`services/auth-service/src/resourceServers/`:

- **`ResourceServer` (types.ts)** declares how to parse and resolve a
  resource, its scopes and the permission each requires, the access-token
  lifetime, optional offline access (session lifetime and refresh-token
  prefix), the claims to mint, consent labels, an optional metadata route,
  and **one `humanClient` and one `workloadClient`**, each with its own
  client ID. `RESOURCE_SERVERS` (registry.ts) lists them; Flex (flex.ts) is
  the only entry and the only file that knows Flex.
- **Human grants (humanSession.ts).** Authorization code with S256 PKCE,
  redirect restricted by the client's rule (`isLoopbackCallback`:
  `http://127.0.0.1:<port>/callback`), consent through the console consent
  page, then rotating refresh tokens bound to one resource and one client,
  with replay detection: presenting a superseded refresh token deletes the
  whole session. The session has a fixed end (30 days for Flex). Revocation
  of the refresh token through `/api/oauth/revoke` deletes the session.
- **Workload exchange (accessToken.ts).** Token exchange whose subject is a
  console-iam service-account token (`verifyServiceAccountToken`); the
  account's customer must match the resource's, and it must hold the
  scopes' permissions.
- **Minting.** ES256 `at+jwt` with `iss` = the console issuer, `aud` = the
  resource URL, `client_id` = the requesting client, at most the server's
  `accessTokenSeconds` (300 for Flex) and never past the session or account
  expiry.
- **Metadata (resourceServerRoutes.ts).** `{resource,
  authorization_servers, scopes_supported, bearer_methods_supported}`
  served at each server's `metadata.path` under `/api/auth` (for Flex,
  `/api/auth/flex/resources/:customerId/:gatewayId`), not at the RFC 9728
  well-known location.

**Verdict.** The protocol phase 1 needs is all there and generic. Two things
are product-shaped: requests are routed to a resource server **by client
ID** (`resourceClientRoute`, lookup.ts), so a generic CLI would have to
carry each product's client IDs; and metadata lives at a per-product path.
P1 and P2 (§10.1) fix exactly those two.

### 2.4 Behaviour from #216 that must be kept

From the overlay (`flex_credential.go`, `flex_service.go`, `flex_platform.go`)
and its review thread:

| Behaviour | Where it lands here |
|---|---|
| Random IPv4 loopback port (`127.0.0.1:0`, path `/callback`), exact `Host` check | §4.2 |
| One-shot `state` match, S256 PKCE, `code`/`error` validation, `no-store` and `no-referrer` on the callback | §4.2 |
| Refresh serialized per resource by a file lock; lock waits bounded to 5 s and never held across a browser wait | §4.3, §8.2 |
| Re-login revokes the previous refresh token first; a failed revoke keeps the file for a retry | §4.4 |
| `invalid_grant` deletes the rejected credential and asks for a login, no retry loop | §4.3 |
| Service-account token read from a file (16 KiB cap), cache keyed by resource and file and invalidated when the file's contents change; the cache never contains the key | §6 |
| Read-only or ephemeral cache dir: service accounts exchange directly and still print a token | §8.4 |
| Renew at 135 s remaining against a 120 s client cache; fail on a renewal error rather than serve a nearly expired token | §3.3 |
| Strict response checks: `token_type` Bearer, bounded `expires_in`, granted scope, no whitespace in the token | §3.4 |
| Resource tokens never shared across resources | §8.1 |

## 3. Command contract

### 3.1 Surface

```
dci auth token --resource <url> [--scope <s>]... [--login] [--min-validity <duration>] [--output json]
```

- `--resource` (required): the resource's canonical URL, used verbatim as
  the RFC 8707 `resource` parameter and as the cache key. Must be an
  absolute `https` URL with no userinfo, query or fragment, at most 2048
  bytes. No normalization: a trailing slash is a different resource, and
  metadata must echo the exact string (§7.1).
- `--scope` (repeatable): request a subset of the resource's
  `scopes_supported`. Omitted: request the full advertised set.
- `--login` (human path): run the per-resource browser login from a
  terminal, store the session, and print nothing on stdout. Without it, the
  command never opens a browser. In phase 2 it is still how a user creates
  or replaces the session for a resource that stays on the phase 1 flow
  (§5.3); for a resource reachable by exchange it reports that no separate
  login is needed.
- `--min-validity` (default `135s`): the shortest remaining lifetime of any
  token the command prints, whether from cache or freshly issued. Clients
  with a different cache interval set it to their interval plus 15 s.
- `--output json`: prints `{"access_token", "token_type", "expires_at",
  "scope"}` for scripts that schedule their own renewal. The default output
  is the bare token followed by one newline.

The per-resource login is a flag on `token`, not a `dci auth login
--resource R` subcommand (Q2): one command per resource, and `--login` is
still needed in phase 2 for resources that stay on the phase 1 flow.

**`auth` becomes its own command (Q1).** Today `auth` is an **alias of
`login`** (`registerAuthCommands`, main.go).

- `"auth"` is removed from `login`'s `Aliases`; `"init"` stays.
- `dci auth` with no subcommand behaves exactly like `dci login` today:
  same flags, output and exit codes, so scripts that type `dci auth` today
  keep working. The visible differences are help text: `login` no longer
  lists `auth` among its aliases, and because the group is runnable and
  visible, `dci commands --json` gains an `auth` entry with login's flags
  (`localCatalogEntries`, command_catalog.go). `token` never appears there
  (§12 R1).
- `token` is its only subcommand. This change adds no `dci auth login`,
  `dci auth logout` or `dci auth status`.
- `command_search.go` keeps its `"auth": {"login", "validate"}` synonym
  unchanged; `token` is not added to it.
- The group is added to the lockdown allowlist next to `login` and
  `logout`.
- Not a top-level `dci token`: a top-level name could collide with API
  command names generated from the OpenAPI spec.

**Early dispatch.** Like the overlay's `main.go` hunk, `dci auth token` is
recognized in `main()` before `run()`. A credential helper runs every two
minutes per client, so it must not load the OpenAPI spec, start the update
check or name-cache refresh, print onboarding, or touch customer context. It
reads `apis.json` for the issuer (§7.3) and its own cache files directly.
It finds `apis.json` through `dciConfigDir()` (main.go), which honors
`DCI_CONFIG_DIR`, never through `os.UserConfigDir()` directly. It ignores
`DCI_API_BASE_URL`, which changes only the API base, never the login issuer
(Q6). Bare `dci auth` is not early-dispatched; it goes through `run()` like
`dci login`.

**Never inside `dci ai`.** The early dispatch skips `run()` and with it
`guardAISessionChild` (ai_tools.go), so it checks for itself: with
`DCI_AI_SESSION_CHILD=1` (`aiSessionChildEnvName`) it refuses with exit 2
and prints nothing on stdout, so neither a model tool call nor a slash
command can bring a bearer token into the conversation. `auth` is also
added to `aiDeniedCommands` (ai_tools.go), which today lists `login` but
not `auth`.

**Which path.** With `DCI_API_KEY` or `DCI_API_KEY_FILE` set, the command
uses the service-account exchange (§6) and refuses `--login`. A
`DCI_API_KEY_FILE` that cannot be used fails the command (§6); it never
falls through to the human path. Otherwise it
uses the human path (§4 in phase 1, §5 in phase 2). The command never
switches identity on its own after a key is rejected: a developer who keeps
a personal key exported and wants the human path unsets both variables for
the client and for `--login`, and the refusal says exactly that.

### 3.2 Output, prompts and exit codes

stdout carries the token and nothing else, on success only. Everything else
goes to stderr. Codes come from `error_contract.go`:

| Exit | Constant | When | stderr |
|---|---|---|---|
| 0 | `exitSuccess` | token printed, or `--login` succeeded | nothing on success of a helper call |
| 2 | `exitUsage` | bad flags or resource URL | usage line |
| 10 | `exitAuthentication` | no session for this resource, refresh or subject rejected (`invalid_grant`), or `DCI_API_KEY_FILE` unusable (§6) | `Run dci auth token --resource <url> --login, then retry.` (phase 2: `Run dci login`; service accounts: the `DCI_API_KEY` variant; an unusable key file: the §6 message) |
| 11 | `exitAuthorization` | issuer refused this resource or scope (`invalid_target`, `invalid_scope`, `access_denied`, `unauthorized_client`), or metadata names another issuer | which of the two, naming the resource |
| 40 | `exitServer` | issuer 5xx or `temporarily_unavailable`, malformed response, lock timeout | one line, no response body |
| 41 | `exitNetwork` | issuer or metadata unreachable | one line |
| 50 | `exitRateLimited` | HTTP 429 or `too_many_requests` | one line |

Error text never includes a token, code, verifier or subject.

### 3.3 Renewal margin

Resource tokens live at most 300 s for the first resource server. Both
target clients cache the helper's output: Claude Code for
`CLAUDE_CODE_API_KEY_HELPER_TTL_MS`, Codex for `auth.refresh_interval_ms`,
both set to `120000`. The command prints a cached token only while at least
`--min-validity` (135 s) remains, so the client's copy never outlives the
token. Otherwise it renews: refresh in phase 1, exchange in phase 2 and for
service accounts.

A failed renewal is a failure even if the old token has a few seconds left.
This keeps #216's decision: a nearly expired token handed to a client that
caches it for two minutes turns a transient issuer outage into two minutes
of 401s after the issuer recovers. Claude Code also re-runs the helper on a
401, so failing fast is the cheaper error. (This is the opposite of the
in-process `provided` source, which can serve a stale token until hard
expiry because nothing caches it; §11.)

The same floor applies to a freshly issued token. When the issuer caps the
lifetime below `--min-validity` because the phase 1 session or the service
account is about to expire, the command prints nothing and exits 10 with the
instruction for that identity (`--login`, or replace the key). Any rotated
refresh token that came with the response is still stored first (§4.3), so
the failure never costs the session.

### 3.4 Response checks

From the overlay's `flexExchange`, generalized: HTTP 200, `token_type`
Bearer (case-insensitive), `issued_token_type` access token when present,
`0 < expires_in ≤ 3600` (the CLI does not hard-code a product's 300 s cap),
`access_token` non-empty without whitespace, at most 16 KiB, and a `scope`
that, when present, is a subset of the requested scopes for an exchange, or
covers every requested scope for a phase 1 refresh (which carries the
session's granted scope, §4.3). A human-path
response must carry a new `refresh_token` in phase 1 (the issuer rotates on
every grant); any other response's `refresh_token` is discarded. Bodies are
read through a 64 KiB limit. Redirects are not followed on any request.

### 3.5 Client configuration

Claude Code (`settings.json`):

```json
{
  "apiKeyHelper": "/opt/homebrew/bin/dci auth token --resource https://console.doit.com/flex/gateways/example-tenant/example-gateway",
  "env": { "CLAUDE_CODE_API_KEY_HELPER_TTL_MS": "120000" }
}
```

Codex (`config.toml`, the provider shape #216 validated):

```toml
[model_providers.example-gateway.auth]
command = "/opt/homebrew/bin/dci"
args = ["auth", "token", "--resource", "https://console.doit.com/flex/gateways/example-tenant/example-gateway"]
refresh_interval_ms = 120000
```

Absolute paths, because desktop-launched clients often lack the shell's
`PATH`. The resource URL is an example; each resource publishes its own.
Any MCP client with a bearer-token helper hook uses the same command. In
phase 1 a human runs `dci auth token --resource <url> --login` once per
resource from a terminal before starting the client.

## 4. Phase 1 human path: per-resource PKCE login

### 4.1 Why phase 1 is a second login

It is the flow omni#74691 already implements and the one #216 already
uses, so the CLI can ship it without any auth-service design decision. The cost is a browser login per resource and a stored refresh
token per resource, both of which phase 2 removes (§5).

### 4.2 Login (`--login`)

Built on `login_page.go`, not beside it:

- `authorizationCodeTokenSource` gains a loopback mode: listen on
  `127.0.0.1:0` (IPv4 only), redirect `http://127.0.0.1:<port>/callback`,
  reject any other `Host` or path, require exactly one `state` equal to the
  generated one and exactly one `code`, treat an `error` parameter as a
  denial, answer a second callback with 409, and send
  `Cache-Control: no-store` and `Referrer-Policy: no-referrer`. The branded
  success and error pages and the manual paste path carry over. `dci login`
  keeps `localhost:8484` unchanged.
- The authorization request goes to the issuer's `authorization_endpoint`
  (§7.2) with `response_type=code`, the generic CLI client ID (P1),
  `resource`, `scope` = the requested scopes (`--scope`, or every advertised
  scope) plus `offline_access`, a 43-character `state`, and an S256
  `code_challenge`. The user sees the
  console consent page, which names the resource and its scopes.
- Before opening the browser the command reads the entry's `generation`
  under the entry lock, then releases the lock. The browser wait is bounded
  (four minutes, as in #216) and holds no lock (§8.2).
- The code is redeemed at the `token_endpoint` with `code_verifier` and the
  same `redirect_uri`. The new session is then committed under the entry
  lock, after re-reading the entry:
  - `generation` unchanged: revoke the stored refresh token, if any, at the
    `revocation_endpoint`; store the new refresh token, granted scope and
    access token; increment `generation`.
  - `generation` changed (another `--login` committed, or `dci logout` ran,
    while this one waited): do not store the new session. Revoke the new
    refresh token and exit 10 asking the user to run `--login` again, so a
    login started before a logout cannot bring a session back.
  - A refresh token the command holds but cannot revoke (old or new) is
    never dropped: it goes into the entry's `pending_revocation` list, which
    every later `--login` and `dci logout` retries. No live session handle
    is ever lost, which keeps #216's rule that a failed revoke must leave a
    way to retry.

### 4.3 Helper calls

1. Lock the entry. Re-read it (another helper may have renewed it).
2. Access token with ≥ `--min-validity` left: print it.
3. Otherwise refresh with the stored refresh token and `resource`. The
   refresh grant in omni#74691 takes no `scope`, so the new token carries
   the session's granted scope; a `--scope` that is not a subset of it exits
   11 with the `--login --scope` instruction. The issuer rotates the refresh
   token on every refresh and **deletes the session if a superseded one is
   ever presented**, so refreshes must be serialized per entry, and the new
   refresh token is written atomically before the access token is printed. If that write fails after a
   successful refresh, the command exits 40 and tells the user to log in
   again, because the only valid refresh token was not saved.
4. `invalid_grant` (session ended, revoked, replayed, or past its fixed
   30-day end): delete the entry, exit 10 with the `--login` instruction, and
   do not retry.
5. No entry: exit 10 with the same instruction. Never open a browser.

### 4.4 State

A phase 1 human entry holds the per-resource refresh token: a renewable
credential for that one resource and its granted scopes, mode 0600, until the
issuer's fixed session end. This is the one long-lived credential phase 1
adds beyond what `dci login` stores. It is scoped to one audience, rotates
on use, and is revocable server-side; phase 2 deletes it (§5.3).

## 5. Phase 2 human path: exchange the `dci login` session (RFC 8693)

### 5.1 Request

```
POST <token_endpoint>
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
client_id=<generic CLI client>
subject_token=<dci:default.token>
subject_token_type=urn:ietf:params:oauth:token-type:access_token
requested_token_type=urn:ietf:params:oauth:token-type:access_token
resource=<--resource>
scope=<discovered or --scope>
```

The response is a token for that one resource and scope set, nothing to
store but itself. No browser, no second consent, and no new long-lived
state: the `dci login` refresh token stays the only renewal handle.

Why it is the target:

1. **One login.** A second per-resource login asks users to authenticate the
   same identity again to the same issuer.
2. **Nothing long-lived added.** Phase 1's per-resource refresh tokens go
   away.
3. **No callback in the hot path.** Exchanges are plain POSTs that work over
   SSH, in containers and in CI.
4. **One code path for humans and service accounts.** Only the subject
   differs (§6).

The trade: the exchange skips the consent screen. That is acceptable only
for first-party resources the registry marks as exchangeable (D2).

### 5.2 Subject acquisition

1. Read `dci:default.token`, `.type`, `.expires`, `.refresh` from
   `cache.json` in `realCacheDir()` (main.go), the persistent directory
   even under `DCI_API_BASE_URL`; profile `default`.
2. If the session token has more than 60 s left, use it.
3. Otherwise refresh it with the stored refresh token against the profile's
   token URL, under the session lock (§8.2), then re-read: another helper
   may have refreshed it while this one waited. The write-back happens
   under the same lock and only if `cache.json` still holds the refresh
   token this helper used, so a `dci logout` or `dci login` that ran during
   the request is never undone by a stale snapshot. `invalid_grant` exits
   10 and leaves `cache.json` as it is, because `dci login` owns it.
4. No usable session (none, or its refresh rejected): if a phase 1 entry
   exists for this resource, use it as in §4.3. Only when neither path can
   produce a token does the command exit 10 (`Run dci login`, or `--login`
   for a resource that stays on the phase 1 flow).

Doers need no customer context here: the resource URL carries any tenancy,
and the token endpoint does not sit behind the console API's
customer-context middleware (unlike the AI vend endpoint, §11).

### 5.3 Moving from phase 1

The command surface does not change; client configurations keep working.

- **Cleanup.** Phase 1 and phase 2 entries have different keys (§8.1).
  After a phase 2 exchange for a resource succeeds, the command looks up
  that resource's phase 1 entry explicitly, takes its lock, revokes its
  refresh token and deletes the credential. If the revoke fails, the entry
  is kept, so a later `dci logout` still holds the handle it needs to
  revoke the live session.
- **Fallback.** A resource or issuer that refuses the exchange
  (`unsupported_grant_type`, `invalid_request` on the subject, or a
  resource not marked exchangeable) keeps the phase 1 behaviour for that
  resource, so phase 2 can roll out resource by resource. The same happens
  when there is no usable `dci login` session but a phase 1 entry exists
  (§5.2 step 4).
- **Identity.** `dci login` and `dci logout` also clear phase 2 entries for
  their issuer (§9), and
  the phase 2 key carries the session's identity (§8.1) so a token minted
  for one user is never printed for another.

## 6. Service accounts (both phases)

The CLI keeps configuring non-interactive identities the way it does now,
and adds a file form for rotation without restarting the client:

- `DCI_API_KEY`: unchanged; a nonempty value wins and the CLI does not open
  `DCI_API_KEY_FILE`.
- `DCI_API_KEY_FILE` (new, CLI-wide, approved as Q3): a path to a file
  holding the same token. An empty path value is treated as unset. Read a
  configured file once per invocation with a 16 KiB raw-byte limit (the
  mark below counts toward it), remove one leading UTF-8 byte-order mark
  (`EF BB BF`, as Windows editors write it) if present, then trim
  whitespace. This replaces #216's `DCI_FLEX_SERVICE_ACCOUNT_TOKEN_FILE`.

One resolver returns the key and the variable it came from, and every place
that reads `DCI_API_KEY` today calls it instead of `os.Getenv`:
`applyAPIKeyAuth` and `authSource` (main.go), the `login` and `logout`
guards (`registerAuthCommands`), the `status` session lines,
`invocation_preflight.go`, `open_command.go`, `name_completion.go` and the
hints in `error_contract.go`. Diagnostics name the variable that supplied
the key, so a file-only setup is never mistaken for an OAuth login.

**An unusable key file is an error, never a fallback.** If
`DCI_API_KEY_FILE` names a file that cannot be read, is empty after
normalization, or is larger than 16 KiB, commands other than help, version,
and shell completion fail before any request with exit 10 and a diagnostic
naming the variable and reason. Diagnostics never contain file contents.
Help, version and completion (including the shell's hidden completion
commands) stay usable, but retain the failed credential resolution and
cannot use cached OAuth or any other identity; completion also starts no
background name refresh. Help is recognized before flags are parsed, so
the CLI requires an unambiguous help request. A help-looking flag value
(`--filter --help`), a help flag after `--`, or help canceled by
`--help=false` does not count. All other invocations, including
`dci auth token` and the detached refresh children, fail as above. A failed key-file rotation must not make a
service-account invocation run as whoever last signed in.
`dci login` (and bare `dci auth`) and `dci logout` refuse with a nonempty
key-file path configured, as they do with `DCI_API_KEY`.

**Shipped first, on its own (§12 R0).** `DCI_API_KEY_FILE` is
user-visible and works without `auth token`, so it lands as a separate PR
before `auth token`: a `feat:` commit, a CHANGELOG entry and a README
mention. `auth token` then only consumes the resolver.

With either set, `dci auth token` sends the key as `subject_token` in a
token exchange to the issuer's `token_endpoint`, with the generic CLI
client ID (P1), `resource` and `scope`. In phase 1 the issuer accepts only
console-iam service-account tokens (`verifyServiceAccountToken` in
omni#74691) whose customer matches the resource and which hold the scopes'
permissions. Anything else gets `invalid_grant`, which also covers an
expired or revoked key, so the CLI cannot tell a personal key from a dead
one. It reports one general message (exit 10): the issuer rejected the key
in `DCI_API_KEY` (or `DCI_API_KEY_FILE`); use an active service-account
token with access to this resource, or unset both variables to use your own
login. Phase 2 may also accept personal API keys (D4).

The key never leaves the CLI except to the issuer's token endpoint, and the
cache stores only its SHA-256 fingerprint (§8.1). Rotating the file changes
the fingerprint, so the next call exchanges again. With no writable cache
the command exchanges on every call and still exits 0 (§8.4).

## 7. Discovery and trust

### 7.1 Resource metadata (RFC 9728)

For `--resource https://host/path`, the CLI fetches
`https://host/.well-known/oauth-protected-resource/path` (RFC 9728 §3.1,
path inserted after the well-known segment), with no credentials, a 5 s
timeout, no redirects and a 64 KiB limit. It requires:

- `resource` equal to `--resource` byte for byte (RFC 9728 §3.3);
- `authorization_servers` containing the DCI issuer (§7.3);
- `scopes_supported` non-empty; `--scope` values must be members of it.

The document is cached in the resource's metadata file (§8.1) for its
`Cache-Control: max-age`, capped at one hour, and is fetched only when the
command has to request or renew a token. A 404 means the resource is not DCI-protected, or P2 has
not shipped: exit 11 with that sentence, which is also the rollout gate's
error (§12). Serving this document at the well-known path is P2.

The CLI reads nothing else from it. Product names, scope meanings and
gateway shapes stay on the server, so a new resource needs a registry entry
in auth-service, not a CLI release.

### 7.2 Issuer metadata (RFC 8414)

The CLI fetches `<issuer>/.well-known/oauth-authorization-server`, which
auth-service already serves (§2.2), requires `issuer` to equal the trusted
issuer, and takes `authorization_endpoint`, `token_endpoint` and
`revocation_endpoint` from it, each required to be on the issuer's origin.
Cached in the metadata file for its `max-age`, capped at one hour.

### 7.3 Trust rule

The trusted issuer is the origin of `auth.params.token_url` in the
`default` profile of the `dci login` configuration: the `apis.json` in
`dciConfigDir()`, which honors `DCI_CONFIG_DIR` (§3.1). Today that is
`https://console.doit.com`. Because the early dispatch skips
`ensureConfig`, `apis.json` may not exist (a fresh CI runner, a container
with no home directory, a read-only filesystem). Then the issuer is the
origin of the production token URL constant `writeConfig` writes, compiled
into the binary; the command does not create `apis.json`. An
`apis.json` that exists but cannot be parsed, or has no token URL, is an
error (exit 2 with its path), never silently replaced by the default, and a
value from a resource is never used as the issuer. The CLI sends
service-account keys, refresh tokens, and in phase 2 the session token,
only to that issuer's endpoints, and only for a resource whose metadata
lists that issuer. A resource that names any other authorization server is
refused with exit 11, and its metadata is never used to pick an endpoint. A
hostile or misconfigured resource can at worst make the command fail; it
cannot redirect a credential anywhere.

The generic client ID is the only OAuth constant the CLI adds. It is one
value for every resource, not a per-product list.

The issuer is never derived from `DCI_API_BASE_URL`, and `dci auth token`
ignores that variable: today it changes only the API base, never the login
issuer, and that stays as is. A non-production issuer comes only from a
`DCI_CONFIG_DIR` whose `apis.json` names it (Q6, §12 R2); there is no
separate environment variable or flag for it.

## 8. Cache

### 8.1 Layout

```
<realCacheDir()>/resource-tokens/
  <hex sha256(entry key)>.json      0600
  <hex sha256(entry key)>.lock      0600
  meta-<hex sha256(resource)>.json  0600
```

directory 0700, always under `realCacheDir()` (main.go), never under the
temporary directory `applyAPIBaseOverride` points `DCI_CACHE_DIR` at for a
`DCI_API_BASE_URL` invocation, so the early-dispatched helper, `dci login`
and `dci logout` all see the same files.

**Entry key**: the NUL-separated issuer origin, `resource`, and identity.
Identity is the literal `human` for phase 1 (the session is the identity);
the `iss` and `sub` claims of the `dci login` session token for phase 2,
read without verification and used only to partition the cache, so the key
survives the hourly session refresh; and the SHA-256 of the key for service
accounts. Scopes are not part of the key, so a scope change on the server or
a `--scope` in the client config never hides an existing phase 1 session.

Because the key includes the issuer origin, sessions for different issuers
can share one directory: a pilot running against the dev issuer through its
own `DCI_CONFIG_DIR` (§12 R2) and the same user's production setup both
use `realCacheDir()/resource-tokens/` without ever reading or overwriting
each other's entries.

**Entry file**: the `issuer` origin and `resource` in clear (so logout can
tell which issuer an entry belongs to, §9), `generation`,
`pending_revocation` (§4.2), for phase 1 the
`refresh_token` and the session's `granted_scope`, and an `access_tokens`
map keyed by the requested-scope marker: the sorted `--scope` values as
given on the command line, or `*` when `--scope` is omitted. A helper call
can therefore find its cached token from its own arguments, without first
fetching metadata. Each access token keeps its own `scope` and `expires_at`.
The file never holds a service-account key, the `dci login` session token or
its refresh token.

**Metadata file**: the resource's RFC 9728 document and the issuer's
RFC 8414 document with their expiry (§7). It holds no credentials and is
needed only when the command has to request or renew a token.

Different resources or identities never share an entry, which covers #216's
"shared credential across resources" test.

**Pruning.** Service-account and phase 2 entries are disposable. Whenever
the command writes to the directory it deletes such entries (JSON only,
under their locks) whose newest access token expired more than an hour
ago, so key rotation leaves no lasting files.

### 8.2 Locking

- Each entry is serialized by a file lock on its `.lock` file, using
  `github.com/gofrs/flock` (as #216 does) as a new direct dependency at its
  latest stable release (Q5). There is no in-repo `flock`/`LockFileEx`
  wrapper; the library covers Unix and Windows.
- Phase 2 session refresh (§5.2) is serialized by a lock next to
  `cache.json` in `realCacheDir()`. `dci login`, `dci logout` and the
  `DCI_API_BASE_URL` override's write-back of `cache.json` take the same
  lock, and the helper writes back only if the refresh token it used is
  still the one on disk (§5.2). Data commands that refresh through restish
  internally do not take it; that is unchanged from today, and the legacy
  session refresh token does not rotate, so such a race can lose a refresh
  but cannot revive a logged-out session through the helper.
- Waits are bounded to 5 s with 100 ms polling, implemented as
  `TryLockContext` with a 100 ms retry delay under a context with a 5 s
  deadline; on timeout, exit 40 with
  "another dci credential operation is running; retry shortly". After
  acquiring the lock the command re-reads the entry before renewing, so N
  concurrent helpers produce one refresh or exchange. In phase 1 this is a
  correctness requirement, not an optimization (§4.3).
- No lock is held across a browser wait. `--login` takes the lock to read
  `generation` and again to commit (§4.2).
- Lock files and the directory are never deleted. Removing a `.lock` file
  while a helper holds or waits on it would let a second helper lock a new
  file and replay a rotating refresh token. Logout and pruning delete only
  JSON files, each under its own entry lock.

### 8.3 Writes and damage

Writes go to a temp file in the same directory, then `rename`. A file that
does not parse is treated as a miss and overwritten when it can only have
held a disposable token (service accounts, phase 2). A damaged phase 1
human entry is reported with its path and the recovery command
(`--login`), as #216 does after review.

### 8.4 Read-only and ephemeral environments

Service accounts: if the cache directory cannot be created, locked or
written (`EACCES`, `EROFS`, no home directory), the command exchanges,
prints the token and exits 0 without caching, as #216's service path does.
Every call then costs one exchange, which the issuer's per-account rate
limit has to allow. Phase 1 humans need a writable cache, because the
rotating refresh token must be saved; without one `--login` fails before it
opens the browser.

## 9. Logout and revocation

- `dci logout` goes through every entry in `realCacheDir()/resource-tokens/`
  (§8.1), so it works the same under `DCI_API_BASE_URL`. It acts only on
  entries whose `issuer` is the trusted issuer of the current configuration
  (§7.3), because the trust rule never sends a credential to any other
  issuer. Entries for another issuer (a dev pilot sharing the directory,
  §8.1) are left alone, and logout says how many it skipped and that they
  are cleared by running `dci logout` with that issuer's `DCI_CONFIG_DIR`.
  Under each entry's lock it revokes the phase 1 refresh token and every
  token in
  `pending_revocation` at the issuer's `revocation_endpoint`, increments
  `generation` (so an in-flight `--login` cannot commit, §4.2), and removes
  the credentials from the JSON. Refresh tokens whose revoke failed stay in
  `pending_revocation` for the next logout, and the command says so. The
  `.lock` files and the directory stay (§8.2).
- `dci auth token --resource R --login` revokes the previous session for
  that resource when it commits (§4.2).
- Outstanding access tokens expire on their own within five minutes. If
  auth-service accepts RFC 7009 revocation of access tokens by `jti` (A6),
  `dci logout` also revokes cached unexpired ones best-effort.
- Revoking the user, the service account, the permission or the resource on
  the server stops renewals at once.
- Phase 2: `dci login` and `dci logout` also delete exchanged-token entries
  for the current issuer, under their locks.
- `dci logout` with `DCI_API_KEY` set still refuses, as today; with only
  `DCI_API_KEY_FILE` set it refuses the same way, naming that variable (§6).

## 10. What auth-service and resources have to support

### 10.1 Phase 1: beyond omni#74691

Phase 1 is gated on omni#74691 being deployed, plus these two, each sized
for one small auth-service PR. Neither needs a core-services design
decision.

- **P1. A generic CLI client, routed by resource.** Register one first-party
  public client ID for this CLI (proposed `dci-cli`; reusing `cli`, the
  legacy `/sign-in/oauth` client, is possible but mixes the two flows) that
  is accepted for **every** registered resource server, for both the human
  grants and the workload exchange:
  - For the generic ID, the lookup (lookup.ts) finds the one server whose
    `parseResource` accepts the request's `resource`, then picks the client
    by endpoint:
    - authorize (`oauthAuthorize.ts`) and consent (`oauthPending.ts`,
      `oauthDecision.ts`, which call `humanClientRoute` with the cookie's
      client ID) always take the human client; they have no `grant_type`,
      and the resource is in the request or the authorization-request
      cookie;
    - the token endpoint (`authGenerateAccessToken.ts`, through
      `resourceClientRoute`) takes the human client for
      `authorization_code` and `refresh_token` and the workload client for
      token exchange.
  - Revocation for the generic ID finds the server from the stored session's
    `resource` instead of from the client ID.
  - Its redirect rule is `isLoopbackCallback`; its consent name is the CLI's
    product name; it gets an `auto_approved` entry in the client ACL that
    `isUsableForAuthorize` checks.
  - A registry test that no two servers' `parseResource` accept the same
    URL, so routing by resource is unambiguous.
  - `taskonomics-flex-cli` and `taskonomics-flex-service` keep working
    unchanged for `dci-flex` until it is retired (§13).
- **P2. RFC 9728 metadata at the well-known path.** Serve the existing
  `resourceMetadata` body at
  `/.well-known/oauth-protected-resource/<resource path>` for every server
  with `metadata`, generated from `parseResource` (for Flex,
  `/.well-known/oauth-protected-resource/flex/gateways/:customerId/:gatewayId`),
  keeping the current `/api/auth/flex/resources/...` route. Add the
  `/.well-known/oauth-protected-resource/*` prefix next to
  `/.well-known/oauth-authorization-server` in the console load balancer
  path rules (`infra/envs/{dev,prod,personal}`) and the Cloudflare console
  hosting rules (`infra/services/cloudflare/console-hosting`). P2 covers
  resources on the console host, which includes every resource the Flex
  server registers today.

Resources (gateways), phase 1: a resource registered on any other HTTPS
origin must serve, or proxy to auth-service, its own
`/.well-known/oauth-protected-resource/<path>` on that origin, because the
CLI fetches metadata from the resource's origin and follows no redirects
(§7.1). accept access tokens whose `client_id` claim
is the generic ID, if the verifier checks that claim at all; verify `iss`,
`aud` = own canonical URL, `scope`, signature against the issuer's JWKS,
and expiry; optionally answer 401 with `WWW-Authenticate: Bearer
resource_metadata=…` (RFC 9728 §5).

### 10.2 Phase 2: exchanging the `dci login` session

Phase 2 needs these. Items marked **decision** are for core-services to
decide before anyone builds them; the rest follow from the decisions.

- **A1.** Accept `grant_type=token-exchange` from the generic public client
  (P1) without client authentication, with `subject_token_type` access
  token, `resource` and `scope`. Issue the same audience-bound token the
  registry already mints, and no refresh token. Return
  `issued_token_type`, `token_type`, `expires_in`, `scope`
  (RFC 8693 §2.2.1) with `Cache-Control: no-store`.
- **A2 (decision D1).** Accept the legacy `cmp` session token issued to
  `cli` as a subject. It is HS256 with a shared secret, has no client
  binding, no `jti` and no server-side revocation, and lives an hour, so
  any holder of a console session could mint resource tokens for every
  exchangeable resource the user may use. Options: (a) accept it as is,
  verified with the key that signs it, plus user checks (not disabled, not
  a secondary account, no impersonation or presentation mode); (b) first
  move `dci login` to an asymmetric, revocable session token with a client
  claim, and accept only that; (c) accept it only when it carries a new
  claim marking it as issued to `cli`. This is the decision phase 2 hinges
  on.
- **A3 (decision D2).** Which resources may be reached by exchange without
  the consent screen: a per-server registry flag, defaulting to off.
- **A4 (decision D3).** Token exchange from a public client without client
  authentication. RFC 8693 allows it; today auth-service only allows
  exchange from authenticated or resource-specific clients.
- **A5 (decision D4).** Whether personal DCI API keys, not only console-iam
  service-account tokens, are accepted as subjects.
- **A6.** Optional: RFC 7009 revocation of exchanged access tokens by `jti`.
- **A7 (decision D5).** Refuse audience-bound tokens as subjects from the
  CLI client, so resource tokens cannot be chained into other resources.
- **A8.** Errors per RFC 6749 §5.2 and RFC 8693 §2.2.2, rate limits keyed by
  (subject, resource) that allow one exchange per client per two minutes,
  and an audit event per exchange naming subject, resource and scope, as the
  registry's workload exchange already emits.

Phase 2 removes the per-resource refresh token phase 1 stores (§5.3).

## 11. Relation to AI federation's `provided` path

**Keep separate; share two helpers.** AI-FEDERATION-SPEC §4.5 vends an
Anthropic-minted `sk-ant-oat01-…` token from `POST /auth/ai/token` to the
in-process `dci ai` session (`fetchAIProvidedToken`, ai_credentials.go).
Replacing it with `dci auth token` does not fit:

- **Different issuer and token class.** Anthropic issues the provided token
  through server-side workload identity federation; auth-service issues
  resource tokens. Anthropic is not a DCI-protected resource with RFC 9728
  metadata, and pretending otherwise would put product knowledge into the
  generic command.
- **Different consumer and failure policy.** `dci ai` holds the token in
  memory and correctly serves it until hard expiry when a re-vend fails
  (`aiProvidedTokenSource.token`); a helper whose output a client caches
  must fail instead (§3.3).
- **Different endpoint contract.** The vend endpoint sits behind the
  console API's employee middleware and needs a customer context for Doers
  (`aiProvidedEndpoint`); the token endpoint does not.

Shared: subject lookup (the cached bearer, `DCI_API_KEY`, and now
`DCI_API_KEY_FILE`) moves into one function both paths call, and the
lifetime arithmetic (refresh-at, hard expiry, margin) becomes one helper
parameterized by policy.

If Anthropic access later moves behind a DCI gateway, `dci ai` would become
an ordinary resource-token consumer and `provided` could retire; that is a
separate decision for AI-FEDERATION-SPEC.

## 12. Rollout

The CLI is public, so nothing user-visible about resource tokens ships
before the server side works. Only the pieces that work on their own ship
visibly earlier: `DCI_API_KEY_FILE` (R0) and the `auth` command, which
behaves exactly like `dci login` (R1).

First, independent of `auth token`:

0. **R0, `DCI_API_KEY_FILE`.** Approved on its own (Q3) and shipped as a
   separate PR before any `auth token` code: the resolver and its call
   sites, the unusable-file error and the no-fallback rule (§6), tests for
   precedence (`DCI_API_KEY` wins and the file is not opened), each failure
   (unreadable, empty after normalization, over 16 KiB) at more than one
   call site, a blank path variable, a UTF-8 BOM, rotation across
   invocations, and diagnostics naming the variable. Test that help,
   version and completion still run with an invalid path, that with a
   seeded OAuth session they send no request carrying it, and that a
   help-looking flag value or an operand after `--` still fails. A `feat:` commit,
   a CHANGELOG entry and a README mention. It needs no server change.

Phase 1:

1. **R1, CLI behind a hidden subcommand (Q4).** Once the CLI owners
   approve this spec, the `auth` command (§3.1) ships visible, and its
   `token` subcommand ships `Hidden: true`; the hidden flag is on `token`
   only, never on the group. `token` is left out of `dci commands --json`,
   the Help Center reference, curated command docs, completion, the
   README, `command_search.go` and the bundled skill (`skills/dci-cli/`). No
   env flag: the server is the gate. Until P1 and P2 are deployed, every
   call ends in a metadata 404 or `unauthorized_client`, reported as "this
   resource is not available for DCI tokens yet" (exit 11). A test asserts
   that `token` is hidden and missing from `dci commands --json`; R4
   removes that test. No CHANGELOG or README text mentions `token` before
   R4.
2. **R2, dev.** omni#74691, P1 and P2 on dev; pilot users configure the
   hidden command against a dev gateway through `DCI_CONFIG_DIR` (Q6), with
   no new environment variable or flag. Point `DCI_CONFIG_DIR` at a
   directory whose `apis.json` sets the `default` profile's
   `authorize_url` and `token_url` to the dev console. `dci.base` must stay
   a valid `https` URL: `ensureConfig` (main.go) rewrites the whole file
   with production values if it is not, which would silently drop the dev
   issuer. `<dev-console-host>` is a placeholder:

   ```json
   {
     "$schema": "https://rest.sh/schemas/apis.json",
     "dci": {
       "base": "https://api.doit.com",
       "profiles": {
         "default": {
           "auth": {
             "name": "oauth-authorization-code",
             "params": {
               "authorize_url": "https://<dev-console-host>/sign-in/oauth",
               "client_id": "cli",
               "token_url": "https://<dev-console-host>/api/auth/token"
             }
           }
         }
       },
       "tls": {}
     }
   }
   ```

   ```sh
   export DCI_CONFIG_DIR="$HOME/.config/dci-dev"   # holds the apis.json above
   dci login
   dci auth token --resource "https://<dev-console-host>/<resource-path>" --login
   ```

   Run `dci login` and `dci auth token` with the same `DCI_CONFIG_DIR`,
   including in the client's helper configuration (for example
   `DCI_CONFIG_DIR=… /opt/homebrew/bin/dci auth token …` as Claude Code's
   `apiKeyHelper`, or `command = "/usr/bin/env"` with
   `DCI_CONFIG_DIR=…` as the first argument for Codex). Resource tokens for
   dev and prod share `realCacheDir()/resource-tokens/` safely (§8.1).
   The `dci login` session is different: `cache.json` lives in the cache
   directory, not the config directory, and its keys do not include the
   issuer, so a `dci login` under the dev `DCI_CONFIG_DIR` replaces the
   user's production `dci login` session. Phase 1 does not use that
   session (§4); a pilot who wants to keep both also sets a separate
   `DCI_CACHE_DIR` for the dev setup.
3. **R3, prod.** The same on prod. `dci-flex` users start moving to
   `dci auth token`; both work side by side (§13).
4. **R4, GA.** Unhide, add a README section and
   `command-docs/auth-token.yaml`, delete the hidden-command test from R1,
   and make the release a minor version bump as a notable milestone
   (AGENTS.md versioning; the `auth` group itself is already visible since
   R1).

Phase 2, after core-services decides D1 to D5 and A1 to A8 ship: a CLI
release tries the exchange first and falls back to the phase 1 flow per
resource (§5.3). No client configuration changes.

Tests (with R1): port #216's suite to a fake issuer and fake metadata
server: login with state and PKCE checks on a random port, refresh rotation
written before printing, a concurrent-helper test proving one refresh,
re-login revoking first, `invalid_grant` exit 10 without retry, wrong-issuer
metadata refused before any credential is sent, resource and identity
isolation, key-file rotation, read-only cache for service accounts,
`dci logout` revoking and clearing (also under `DCI_API_BASE_URL`), a
`--login` that loses to a concurrent logout not committing, refusal under
`DCI_AI_SESSION_CHILD=1`, a missing `apis.json` falling back to the
compiled-in issuer, the issuer read from `apis.json` under `DCI_CONFIG_DIR`
and unaffected by `DCI_API_BASE_URL`, `dci logout` leaving another issuer's
entries alone, a fresh token below `--min-validity` refused, stdout
containing exactly one token line. For the `auth` command: bare `dci auth`
matches `dci login` in flags, output and exit codes; `login` no longer has
the `auth` alias but keeps `init`; `token` is hidden and missing from
`dci commands --json` (removed at R4). One e2e run of the real binary under
a helper-like caller with no TTY.

## 13. Migration from `dci-flex`

### 13.1 Until phase 1 ships, nothing changes

CLI owner approval and the auth-service work are expected to take a while.
Until `dci auth token` is available on prod and customers have moved to
it, the private `dci-flex` helper from doiteng/taskonomics-infrastructure#216,
its release pipeline, its client IDs, and the `doiteng/dci-cli` fork's
`dci gateway credential` stay in use and supported. Nothing below is
removed as part of this spec or the change that implements it.

### 13.2 Command mapping

| `dci-flex` (#216) | `dci` |
|---|---|
| `dci-flex login --resource R` | `dci auth token --resource R --login` (phase 1, and in phase 2 for resources still on the phase 1 flow) |
| `dci-flex credential --resource R` | `dci auth token --resource R` |
| `dci-flex logout --resource R` | `dci logout` |
| `DCI_FLEX_RESOURCE` | `--resource` in the client config (no env equivalent) |
| `DCI_FLEX_SERVICE_ACCOUNT_TOKEN_FILE` | `DCI_API_KEY_FILE` |
| client IDs `taskonomics-flex-cli`, `taskonomics-flex-service` | the generic CLI client (P1); the Flex IDs keep working for `dci-flex` |
| `<cache>/flex/…` | `<cache>/resource-tokens/…`; users run `dci-flex logout` once before uninstalling to revoke the old session |
| `dci-flex` binary from internal releases | `dci` from Homebrew, Scoop, WinGet, `.deb`/`.rpm` or `install.sh` |

### 13.3 Removed after customers have moved

Only once every `dci-flex` and `dci gateway credential` user has switched,
in a separate cleanup, these are removed:

- `.github/workflows/flex-cli-release.yml` and the `flex-cli-v*` tags,
  their protection rules and the `flex-cli-release` environment.
- `tools/local-stack/dci-cli/`: `build.sh`, `command.patch`,
  `notarize.sh`, `overlay/*.go`, `standalone/main.go`, `README.md`.
- The `FLEX_APPLE_*` signing and notarization secrets and variables, the
  Developer ID certificate use, and the Sigstore bundle distribution.
- The pin on the `doiteng/dci-cli` fork, and that fork's
  `dci gateway credential` and `__gateway-login`. They print the broad
  session token to the client, which is why they should not outlive the
  migration.
- In auth-service, the Flex server's `humanClient` and `workloadClient`
  IDs, once no `dci-flex` session remains.

Kept on the Flex side: the gateway's token verification, its registry entry
and metadata, and its client configuration snippets (§3.5).

## 14. Non-goals

- Printing the `dci login` session token or an API key for a client.
  `dci auth token` requires `--resource`; there is no form that returns the
  broad token.
- A generic OAuth client for third-party authorization servers. The command
  talks to one issuer, the one `dci login` already trusts (§7.3).
- Product knowledge: no Flex, MCP or gateway URL patterns, scope names,
  client IDs per product, or lifetimes in the CLI.
- Resources that require per-user consent at exchange time (phase 2).
- Storing any credential in the OS keychain (the CLI keeps restish's file
  cache model).
- Device-code login (RFC 8628) for headless humans; the manual paste path
  from `login_page.go` covers phase 1, and phase 2 needs no browser.
- Proxying model or API traffic through the CLI.
- Changing what `dci login` issues (unless core-services picks D1 option
  (b)), or the `provided` AI path (§11).
- A separately signed, notarized or attested binary.

## 15. Open questions

For the CLI owners. Q1 to Q6 were decided in the CLI owner review on
2026-12-10 ([PR comment](https://github.com/doitintl/dci-cli/pull/219#issuecomment-7590512370));
Q7 has a proposed answer for this review.

1. **`dci auth` as a group. Resolved: `dci auth token`.** `auth` becomes its
   own command; with no subcommand it behaves exactly like `dci login`.
   `"auth"` leaves `login`'s aliases, `"init"` stays; no `dci auth login`,
   `logout` or `status` in this change; the `command_search.go` synonym is
   unchanged. Not `dci token`, which could collide with generated API
   command names. (§3.1)
2. **`--login` flag or subcommand. Resolved: `dci auth token --resource R
   --login`**, no `dci auth login --resource R`. Reason: one command per
   resource, and `--login` is still needed in phase 2 for resources that
   stay on the phase 1 flow (§3.1, §5.3, §13.2).
3. **`DCI_API_KEY_FILE` scope. Resolved: CLI-wide**, through the single
   resolver; `DCI_API_KEY` wins. The [follow-up review on #221](https://github.com/doitintl/dci-cli/pull/221#pullrequestreview-6284262165)
   clarified that a blank path value is unset, a leading UTF-8 BOM is
   accepted, and help, version and completion remain usable with an
   unusable file without falling back to OAuth. It ships first as its
   own PR with a `feat:` commit, CHANGELOG and README. (§6, §12 R0)
4. **Gating. Resolved: hidden and server-gated, no env flag.** `Hidden:
   true` on `token` only; the `auth` group is visible. `token` is also left
   out of `command_search.go` and `skills/dci-cli/`, with a test that it is
   hidden and missing from `dci commands --json`, removed at R4. (§12 R1)
5. **Dependency. Resolved: `github.com/gofrs/flock`**, latest stable
   release, as a new direct dependency; no in-repo wrapper; the bounded
   wait uses `TryLockContext`. (§8.2)
6. **Dev issuer. Resolved: `DCI_CONFIG_DIR`**, with no new environment
   variable or flag. The issuer comes from `apis.json` in `dciConfigDir()`,
   never from `DCI_API_BASE_URL`, which `dci auth token` ignores. (§3.1,
   §7.3, §8.1, §12 R2)
7. **macOS signing (proposed: no change).** Use the standard DCI CLI
   release process without a separate Apple signing or notarization step.
   The signed and notarized disk image in #216 was for its standalone
   helper. Only revisit this if a customer or managed-device requirement
   applies to the standard CLI release.

For auth-service (phase 1): the generic client ID in P1, `dci-cli` or `cli`.

For core-services (phase 2): D1 to D5 in §10.2, D1 first.

## 16. References

- RFC 6749 (OAuth 2.0), RFC 7009 (revocation), RFC 7636 (PKCE), RFC 8252
  (native apps, loopback redirects), RFC 8414 (authorization server
  metadata), RFC 8693 (token exchange), RFC 8707 (resource indicators),
  RFC 9728 (protected resource metadata).
- AI-FEDERATION-SPEC.md §4.5 and §5, ai_credentials.go.
- login_page.go, main.go (`writeConfig`, `ensureConfig`, `dciConfigDir`,
  `registerAuthCommands`, `applyAPIKeyAuth`, `restishCacheDir`,
  `realCacheDir`), error_contract.go, command_search.go, command_catalog.go
  (`localCatalogEntries` skips hidden subcommands).
- CLI owner decisions on Q1 to Q6:
  https://github.com/doitintl/dci-cli/pull/219#issuecomment-7590512370
- doiteng/omni#74691 (`services/auth-service/src/resourceServers/`).
- doiteng/taskonomics-infrastructure#216 and its review thread.
