# Design spec: `dci auth token`, short-lived bearer tokens for DCI-protected resources

Status: **long-term target, draft for CLI owner review**, not implemented.
Written 2026-12-07. Owner approval and the auth-service work in §10 are
expected to take a while; until both land, the existing helpers stay in
use (§12).
Audited at commit `67ff800` of this repo, and against the console
authorization server (omni `services/auth-service`) on `dev` plus its
unmerged Flex issuer branch. Every claim about existing code cites the
function and file it comes from.

Scope: one generic command that prints a short-lived, audience-bound bearer
token for any resource that DCI's authorization server protects, so that
coding clients (Claude Code, Codex, SDK scripts) can call a DCI-protected
gateway or API without a second login, without a long-lived credential on
disk, and without a product-specific fork of this CLI. The first consumer
is the private `dci-flex` helper (doiteng/taskonomics-infrastructure#216),
which overlays its own PKCE login, token cache and service-account exchange
onto a pinned fork of this CLI and ships as a separately signed and
notarized binary. This spec moves the generic part of that work here and
leaves the CLI with no Flex or MCP knowledge.

```
dci auth token --resource <url> [--scope <s>]...
```

---

## 1. Summary

| # | Decision | Choice | § |
|---|---|---|---|
| T1 | Command | `dci auth token --resource <url>` prints the token and nothing else on stdout; prompts and errors go to stderr; exit codes from the error contract | §3 |
| T2 | Human path | Exchange the existing `dci login` session for an audience-bound token (RFC 8693), no second login. **Not possible today**: auth-service accepts no `cli` session token as an exchange subject. The command stays hidden until auth-service ships it | §4 |
| T3 | Fallback | Per-resource PKCE login reusing `login_page.go`, only if auth-service declines T2. It is the one design that stores a per-resource refresh token | §4.4 |
| T4 | Service accounts | `DCI_API_KEY` (as today) plus a new `DCI_API_KEY_FILE`; the key is the exchange subject, never sent to the resource | §5 |
| T5 | Scopes | Discovered from the resource's OAuth protected-resource metadata (RFC 9728); `--scope` narrows; no product knowledge in the CLI | §6 |
| T6 | Trust | The subject token only ever goes to the token endpoint of the issuer `dci login` already uses, and only for a resource whose metadata names that issuer | §6.2 |
| T7 | Cache | One file per (resource, scopes, subject fingerprint) under the CLI cache dir, `flock`-serialized, atomic writes, holds only the ≤5-minute access token | §7 |
| T8 | Renewal | Reuse a cached token only while ≥135 s remain (a 120 s client cache plus 15 s skew); fail rather than serve a token that cannot outlive the client's cache | §3.3 |
| T9 | Logout | `dci logout` and `dci login` delete every resource token; nothing to revoke server-side in the exchange design | §8 |
| T10 | AI federation | Keep the `provided` vend path separate; share subject lookup and lifetime arithmetic only | §9 |
| T11 | Rollout | Hidden command, server-gated, until auth-service and the first gateway ship | §11 |
| T12 | Migration | `dci-flex` and the fork's `dci gateway credential` stay in use until `dci auth token` ships; they are removed only after customers have moved | §12 |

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
  CLI configures a non-interactive identity today; a console-iam
  service-account token goes in the same variable.

Two consequences:

1. The session token is a broad, symmetric-key credential for the whole
   console API. A resource server cannot verify it without the signing
   secret, and handing it to one would hand over the whole API. It must
   never be sent to a resource. (The `dci gateway credential` command in the
   `doiteng/dci-cli` fork that #216 pins does exactly that; §12 plans its
   retirement once customers have moved.)
2. The fixed `localhost:8484` callback is shared by every `dci login`. A
   credential helper that runs every two minutes cannot depend on it.

### 2.2 What auth-service supports today

- **Token exchange exists, in the other direction.** The only
  `urn:ietf:params:oauth:grant-type:token-exchange` branch on `dev`
  (`authGenerateAccessToken.ts`) requires the MCP server's confidential
  client (`isTokenExchangeClientAuthenticated`), accepts only an
  audience-bound MCP access token carrying `mcp:tools` as the subject
  (`exchangeMcpAccessTokenForUpstreamToken`), and issues a legacy `cmp`
  token. It narrows nothing; it widens an MCP token into a console token for
  a trusted server.
- **Audience-bound tokens exist.** MCP and the Flex branch mint ES256
  `at+jwt` tokens with `iss` = the console issuer and `aud` = the resource
  URL (`mintFlexAccess`), at most 300 s for Flex, verifiable from the
  published JWKS, with a `jti` deny list for revocation
  (`oauthJtiDenyList.ts`).
- **The Flex branch adds two product-specific clients.** A public client
  for humans (browser consent, IPv4 loopback redirect on any port with path
  `/callback`, rotating `fxr_` refresh tokens bound to one resource), and a
  service client that exchanges a console-iam service-account token for a
  resource token. Neither accepts the `cli` session token.
- **RFC 9728-shaped metadata exists, at a private path.** The Flex branch
  serves `{resource, authorization_servers, scopes_supported,
  bearer_methods_supported}` per gateway (`flexResourceMetadata`), but not
  at the RFC 9728 well-known location.

**Verdict:** the `dci login` session cannot be an RFC 8693 subject today. The
exchange is still the right design (§4.1), because auth-service issues and
can verify that token, so accepting it is a new branch, not a new trust
relationship. §10 lists what auth-service has to add.

### 2.3 Behaviour from #216 that must be kept

From the overlay (`flex_credential.go`, `flex_service.go`, `flex_platform.go`)
and its review thread:

| Behaviour | Where it lands here |
|---|---|
| Random IPv4 loopback port (`127.0.0.1:0`, path `/callback`), exact `Host` check | §4.4, fallback only; the exchange needs no callback |
| One-shot `state` match, S256 PKCE, `code`/`error` validation, `no-store` and `no-referrer` on the callback | §4.4 |
| Refresh serialized per resource by a file lock; lock waits bounded to 5 s and never held across a browser wait | §7.2 |
| Re-login revokes the previous refresh token first; a failed revoke keeps the file for a retry | §4.4, §8 |
| `invalid_grant` deletes the rejected credential and asks for a login, no retry loop | §3.2, §7.3 |
| Service-account token read from a file (16 KiB cap), cache keyed by resource and file and invalidated when the file's contents change; the cache never contains the key | §5 |
| Read-only or ephemeral cache dir: exchange directly and still print a token | §7.4 |
| Renew at 135 s remaining against a 120 s client cache; fail on a renewal error rather than serve a nearly expired token | §3.3 |
| Strict response checks: `token_type` Bearer, `0 < expires_in ≤ 300`, granted scope, no whitespace in the token | §3.4 |
| Resource tokens never shared across resources | §7.1 |

## 3. Command contract

### 3.1 Surface

```
dci auth token --resource <url> [--scope <s>]... [--min-validity <duration>] [--output json]
```

- `--resource` (required): the resource's canonical URL, used verbatim as
  the RFC 8707 `resource` parameter and as the cache key. Must be an
  absolute `https` URL with no userinfo, query or fragment, at most 2048
  bytes. No normalization: a trailing slash is a different resource, and
  metadata must echo the exact string (§6.1).
- `--scope` (repeatable): request a subset of the resource's
  `scopes_supported`. Omitted: request the full advertised set.
- `--min-validity` (default `135s`): the shortest remaining lifetime the
  command will print from cache. Clients with a different cache interval set
  it to their interval plus 15 s.
- `--output json`: prints `{"access_token", "token_type", "expires_at",
  "scope"}` for scripts that schedule their own renewal. The default output
  is the bare token followed by one newline.

`auth` becomes a command group. Today `auth` is an **alias of `login`**
(`registerAuthCommands`, main.go) and `command_search.go` maps it to
`login`/`validate`. The group keeps `dci auth` with no subcommand running
login, so nothing that types `dci auth` today changes. The group is added to
the lockdown allowlist next to `login` and `logout`.

**Early dispatch.** Like the overlay's `main.go` hunk, `dci auth token` is
recognized in `main()` before `run()`. A credential helper runs every two
minutes per client, so it must not load the OpenAPI spec, start the update
check or name-cache refresh, print onboarding, or touch customer context. It
reads `apis.json` for the issuer and `cache.json` for the session directly,
the way `gateway_credential.go` in the fork does.

### 3.2 Output, prompts and exit codes

stdout carries the token and nothing else, on success only. Everything else
goes to stderr. Codes come from `error_contract.go`:

| Exit | Constant | When | stderr |
|---|---|---|---|
| 0 | `exitSuccess` | token printed | nothing |
| 2 | `exitUsage` | bad flags or resource URL | usage line |
| 10 | `exitAuthentication` | no session, session refresh rejected, subject rejected (`invalid_grant`) | `Run dci login, then retry.` (or the `DCI_API_KEY` variant) |
| 11 | `exitAuthorization` | issuer refused this resource or scope (`invalid_target`, `invalid_scope`, `access_denied`, `unauthorized_client`), or metadata names another issuer | which of the two, naming the resource |
| 40 | `exitServer` | issuer 5xx or `temporarily_unavailable`, malformed response | one line, no response body |
| 41 | `exitNetwork` | issuer or metadata unreachable | one line |
| 50 | `exitRateLimited` | HTTP 429 or `too_many_requests` | one line |

The command never opens a browser on its own. With no usable session it
exits 10; the user runs `dci login` once. (In the fallback of §4.4 the
per-resource login is an explicit `--login` run from a terminal, never a
side effect of a helper call.) Error text never includes a token, code,
verifier or the subject.

### 3.3 Renewal margin

Resource tokens live at most 300 s. Both target clients cache the helper's
output: Claude Code for `CLAUDE_CODE_API_KEY_HELPER_TTL_MS`, Codex for
`auth.refresh_interval_ms`, both set to `120000`. The command prints a
cached token only while at least `--min-validity` (135 s) remains, so the
client's copy never outlives the token. Otherwise it exchanges.

A failed exchange is a failure even if the old token has a few seconds
left. This keeps #216's decision: a nearly expired token handed to a client
that caches it for two minutes turns a transient issuer outage into two
minutes of 401s after the issuer recovers. Claude Code also re-runs the
helper on a 401, so failing fast is the cheaper error. (This is the opposite
of the in-process `provided` source, which can serve a stale token until
hard expiry because nothing caches it; §9.)

A freshly issued token shorter than `--min-validity` (possible when a
service-account key is about to expire and the issuer caps the lifetime to
it) is printed but not cached.

### 3.4 Response checks

From the overlay's `flexExchange`, generalized: HTTP 200, `token_type`
Bearer (case-insensitive), `issued_token_type` access token when present,
`0 < expires_in ≤ 3600` (the CLI does not hard-code a product's 300 s cap),
`access_token` non-empty without whitespace, at most 16 KiB, and a `scope`
that, when present, is a subset of the requested scopes. A response with a
`refresh_token` in the exchange design is accepted but the refresh token is
discarded, never stored. Bodies are read through a 64 KiB limit. Redirects
are not followed on any request.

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
Any MCP client with a bearer-token helper hook uses the same command.

## 4. Human path

### 4.1 Primary: exchange the `dci login` session (RFC 8693)

```
POST https://console.doit.com/api/auth/token
grant_type=urn:ietf:params:oauth:grant-type:token-exchange
client_id=cli
subject_token=<dci:default.token>
subject_token_type=urn:ietf:params:oauth:token-type:access_token
requested_token_type=urn:ietf:params:oauth:token-type:access_token
resource=<--resource>
scope=<discovered or --scope>
```

The response is a token for that one resource and scope set, nothing to
store but itself. No browser, no second consent, no new long-lived state:
the `dci login` refresh token stays the only renewal handle, and it already
exists.

Why exchange is primary:

1. **One login.** Users already have `dci login`. A second per-resource
   login asks them to authenticate the same identity again to the same
   issuer.
2. **Nothing long-lived added.** The per-resource refresh token of the PKCE
   design (§4.4) is a long-lived credential per resource on disk; the
   exchange design stores only five-minute tokens.
3. **No fixed or random callback port in the hot path.** Exchanges are
   plain POSTs that work over SSH, in containers and in CI.
4. **One code path for humans and service accounts.** Only the subject
   differs (§5).
5. **It is how auth-service already thinks.** The exchange grant, resource
   parameter and audience-bound minting exist (§2.2); this is one more
   accepted subject and client, not a new subsystem.

The trade: the exchange skips the browser consent screen. That is acceptable
only for first-party resources registered with auth-service as
auto-approved, which is how the Flex branch already registers its human
client. A resource that needs explicit per-user consent is refused by the
issuer (`invalid_target`) and is out of scope (§13).

### 4.2 Subject acquisition

1. Read `dci:default.token`, `.type`, `.expires`, `.refresh` from
   `cache.json` (path from `restishCacheDir()`; profile `default`).
2. If the session token has more than 60 s left, use it.
3. Otherwise refresh it with the stored refresh token against the same
   token URL, under the session lock (§7.2), then re-read: another helper
   may have refreshed it while this one waited. Write back with the same
   atomic temp-file-and-rename the overlay uses. `invalid_grant` exits 10
   and leaves `cache.json` as it is, because `dci login` owns it.
4. No session: exit 10.

Doers need no customer context here. The resource URL carries any tenancy,
and the console API's customer-context middleware does not sit in front of
the token endpoint (unlike the AI vend endpoint, §9).

### 4.3 Session changes

`dci login` and `dci logout` delete the resource-token cache directory
(§8). The cache key also carries a fingerprint of the subject (§7.1), so a
token minted for one identity is never printed for another, even if a stale
file survives.

### 4.4 Fallback: per-resource PKCE (only if auth-service declines §4.1)

If auth-service will not accept the `cli` session as a subject, humans get a
per-resource authorization-code login instead, generalized from #216 and
built on `login_page.go`, not beside it:

- `dci auth token --resource <url> --login` runs the flow from a terminal;
  helper calls never start it.
- `authorizationCodeTokenSource` gains a loopback mode: listen on
  `127.0.0.1:0`, redirect `http://127.0.0.1:<port>/callback`, reject any
  other `Host` or path, require exactly one `state` equal to the generated
  one and exactly one `code`, answer a second callback with 409, send
  `Cache-Control: no-store` and `Referrer-Policy: no-referrer`. The branded
  pages and the manual paste path carry over. `dci login` keeps
  `localhost:8484`.
- The authorize request carries `resource` and the discovered scopes plus
  `offline_access`, under a client ID auth-service registers for this
  purpose (generic, not product-named).
- The cache entry stores the resource's refresh token. This is the one
  long-lived file the fallback adds, mode 0600, one per resource. Refresh
  rotates it under the entry lock; `invalid_grant` deletes the entry and
  exits 10. Re-login revokes the previous refresh token before replacing it;
  a failed revoke keeps the file and fails the login. Logout revokes, then
  deletes; a failed revoke keeps the file so the user can retry.
- The lock is held only around cache reads and writes, never across the
  browser wait, so a concurrent helper call for the same resource still
  serves a valid cached token.

## 5. Service accounts

The CLI keeps configuring non-interactive identities the way it does now,
and adds a file form for rotation without restarting the client:

- `DCI_API_KEY`: unchanged; wins over everything.
- `DCI_API_KEY_FILE` (new): a file holding the same token, read on every
  invocation, trimmed, capped at 16 KiB, honored by every command (through
  `applyAPIKeyAuth`), not only by `auth token`. This replaces #216's
  `DCI_FLEX_SERVICE_ACCOUNT_TOKEN_FILE`.

With either set, `dci auth token` uses the key as `subject_token` in the
same exchange as §4.1, with the same `client_id`. auth-service tells a
session token from a service-account token by verifying it, not from a
client hint; it already does this for service-account tokens through
console-iam (`verifyServiceAccountToken`). There is no separate service
client in the CLI.

The key never leaves the CLI except to the issuer's token endpoint, and the
cache stores only its SHA-256 fingerprint (§7.1). Rotating the file changes
the fingerprint, so the next call exchanges again. With no writable cache
the command exchanges on every call and still exits 0 (§7.4).

## 6. Scope and issuer discovery (RFC 9728)

### 6.1 Metadata

For `--resource https://host/path`, the CLI fetches
`https://host/.well-known/oauth-protected-resource/path` (RFC 9728 §3.1,
path inserted after the well-known segment), with no credentials, a 5 s
timeout, no redirects and a 64 KiB limit. It requires:

- `resource` equal to `--resource` byte for byte (RFC 9728 §3.3; a mismatch
  is an error, not a hint to retry elsewhere);
- `authorization_servers` containing the DCI issuer (§6.2);
- `scopes_supported` non-empty; `--scope` values must be members of it.

The document is cached in the entry for its `Cache-Control: max-age`,
capped at one hour (default one hour). A 404 means the resource is not
DCI-protected, or this issuer has not shipped yet: exit 11 with that
sentence, which is also the rollout gate's error (§11).

The CLI reads nothing else from the document. Product names, scope
meanings and gateway shapes stay on the server, so a new resource needs a
metadata document and an auth-service registration, not a CLI release.

### 6.2 Trust rule

The subject token is the user's whole console session. It is sent only to
the token URL already in the `dci login` profile (`apis.json`), and only
when the resource's metadata lists that issuer, compared as the origin of
the token URL (`https://console.doit.com`). A resource that names any other
authorization server is refused with exit 11, and its metadata is never
used to pick a token endpoint. A hostile or misconfigured resource can at
worst make the command fail; it cannot redirect the session anywhere.

Under `DCI_API_BASE_URL` the profile's token URL is unchanged today, so
dev resources need a dev issuer configuration; §14 Q7.

## 7. Cache

### 7.1 Layout

```
<restishCacheDir()>/resource-tokens/
  <hex sha256(key)>.json   0600
  <hex sha256(key)>.lock   0600
```

directory 0700, where `key` = issuer origin, `resource`, the sorted scope
set, and the subject fingerprint (SHA-256 of the subject token or API key),
NUL-separated. The file holds `{access_token, expires_at, scope,
metadata, metadata_expires_at}` and, in the fallback only, `refresh_token`.
It never holds the subject, the session refresh token or an API key.

Different resources, scope sets or identities never share a file, which
covers #216's "shared credential across resources" test and adds identity
isolation that overlay did not need.

### 7.2 Locking

- Each entry is serialized by `flock` on its `.lock` file
  (`github.com/gofrs/flock`, as in #216; a new direct dependency).
- Session refresh (§4.2) is serialized by a lock next to `cache.json`. Data
  commands that refresh through restish do not take it; they did not before
  either, and the legacy refresh token does not rotate, so a concurrent
  restish refresh can lose a write but not invalidate the session.
- Waits are bounded to 5 s with 100 ms polling; on timeout, exit 40 with
  "another dci credential operation is running; retry shortly". After
  acquiring the lock the command re-reads the entry before exchanging, so N
  concurrent helpers produce one exchange.
- No lock is held across network calls longer than one exchange, and never
  across a browser wait.

### 7.3 Writes and damage

Writes go to a temp file in the same directory, then `rename`. A file that
does not parse is treated as a miss and overwritten: in the exchange design
it only ever held a disposable token. (In the fallback, a damaged file
holding a refresh token is reported with its path and the recovery command,
as #216 does after review.)

### 7.4 Read-only and ephemeral environments

If the cache directory cannot be created, locked or written (`EACCES`,
`EROFS`, no home directory), the command exchanges, prints the token and
exits 0 without caching, as #216's service path does. Every call then costs
one exchange; the issuer's per-subject rate limit (§10 A7) must allow a call
per client cache interval.

## 8. Logout and revocation

- `dci logout` deletes `resource-tokens/` along with the session keys.
  `dci login` deletes it before storing a new session. Outstanding exchanged
  tokens expire on their own within five minutes; they have no refresh
  handle to revoke.
- If auth-service accepts access-token revocation for these tokens (RFC
  7009, the `jti` deny list MCP already uses), `dci logout` revokes cached
  unexpired tokens best-effort and never fails on it.
- Revoking the user, the service account or the entitlement on the server
  stops new exchanges at once.
- Fallback only: logout revokes each stored per-resource refresh token
  first and keeps any entry whose revoke failed (§4.4).
- `dci logout` with `DCI_API_KEY` set still refuses, as today; with only
  `DCI_API_KEY_FILE` set it likewise does nothing to the key.

## 9. Relation to AI federation's `provided` path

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

## 10. What auth-service and resources have to support

auth-service, for the exchange design:

- **A1.** Accept `grant_type=token-exchange` from the public client `cli`
  without client authentication, with `subject_token_type` access token,
  RFC 8707 `resource`, and `scope`. Issue an audience-bound access token
  (`aud` = resource, `iss` = console issuer, `scope` = granted set,
  lifetime per resource, at most one hour) and no refresh token. Return
  `issued_token_type`, `token_type`, `expires_in`, `scope`
  (RFC 8693 §2.2.1) with `Cache-Control: no-store`.
- **A2.** Accept as subjects: the legacy `cmp` session token issued to
  `cli` (verified with the key that signs it, expiry, user not disabled, not
  a secondary account, impersonation and presentation mode refused), DCI API
  keys, and console-iam service-account tokens. Refuse audience-bound tokens
  as subjects from `cli`, so resource tokens cannot be chained.
- **A3.** Per-resource entitlement and registration, generalizing the Flex
  branch's checks (user permission on the resource's customer, Doer grants,
  active registration) behind a resource registry, so a new resource is
  data, not a code branch.
- **A4.** Errors per RFC 6749 §5.2 and RFC 8693 §2.2.2: `invalid_grant` for
  a bad subject, `invalid_target` for an unknown or unentitled resource,
  `invalid_scope`, `unauthorized_client`, 429 `too_many_requests`, 503
  `temporarily_unavailable`. The CLI maps them per §3.2.
- **A5.** Serve RFC 9728 metadata at the well-known path for every
  registered resource, with `authorization_servers` = the console issuer.
  The Flex branch's `flexResourceMetadata` already returns the right body.
- **A6.** Optional: RFC 7009 revocation of exchanged access tokens by `jti`.
- **A7.** Rate limits keyed by (subject, resource) that allow one exchange
  per client per two minutes plus bursts from parallel clients.
- **A8.** Audit events for each exchange naming the subject, resource and
  scope, as the Flex branch's `oauth-token.exchanged` does.

For the fallback design instead: a generic public client with loopback
redirects on any port, resource-bound authorization codes and rotating
per-resource refresh tokens. The Flex branch implements this for one
product; generalizing its client ID and resource parser is the work.

Resources (gateways): verify `iss`, `aud` = own canonical URL, `scope`,
signature against the issuer's JWKS, and expiry; serve or point to the
metadata document (RFC 9728 §5, `WWW-Authenticate: Bearer
resource_metadata=…` on 401).

## 11. Rollout

The CLI is public, so nothing user-visible ships before the server side:

1. **R1, CLI behind a hidden command.** `dci auth token` is `Hidden: true`,
   left out of `dci commands --json`, the Help Center reference, curated
   command docs, completion and the README. No env flag: the server is the
   gate. Until A1 and A5 ship, every call ends in metadata 404 or
   `unsupported_grant_type`/`invalid_client`, which the command reports as
   "this resource is not available for DCI tokens yet" with exit 11. The
   `dci auth` group and `DCI_API_KEY_FILE` can ship visibly, since they work
   on their own; the CHANGELOG mentions `DCI_API_KEY_FILE` only.
2. **R2, auth-service on dev.** A1 to A5 for one resource; pilot users
   configure the hidden command against dev (Q7).
3. **R3, first gateway on prod.** `dci-flex` users start moving to
   `dci auth token` (§12); both work side by side.
4. **R4, GA.** Unhide, add a README section and
   `command-docs/auth-token.yaml`, a minor version bump as a new command
   group (AGENTS.md versioning).

Tests (with R1): port #216's suite to a fake issuer and fake metadata
server: exchange happy path, renewal at the margin, `invalid_grant` exit 10
without retry, wrong-issuer metadata refused before any subject is sent,
resource and identity isolation, key-file rotation, read-only cache,
concurrent helpers producing one exchange, `dci logout` clearing the
directory, stdout containing exactly one token line. One e2e run of the
real binary under a helper-like caller with no TTY.

## 12. Migration from `dci-flex`

### 12.1 Until `dci auth token` ships, nothing changes

This spec is a long-term target. CLI owner approval and the auth-service
work (§10) are expected to take a while. Until `dci auth token` is
available on prod and customers have moved to it, the private `dci-flex`
helper from doiteng/taskonomics-infrastructure#216, its release pipeline,
and the `doiteng/dci-cli` fork's `dci gateway credential` stay in use and
supported. Nothing below is removed as part of this spec or the change that
implements it.

### 12.2 Command mapping

| `dci-flex` (#216) | `dci` |
|---|---|
| `dci-flex login --resource R` | `dci login` once (exchange design); `dci auth token --resource R --login` (fallback) |
| `dci-flex credential --resource R` | `dci auth token --resource R` |
| `dci-flex logout --resource R` | `dci logout` |
| `DCI_FLEX_RESOURCE` | `--resource` in the client config (no env equivalent) |
| `DCI_FLEX_SERVICE_ACCOUNT_TOKEN_FILE` | `DCI_API_KEY_FILE` |
| client IDs `taskonomics-flex-cli`, `taskonomics-flex-service` | `cli` (exchange) or one generic loopback client (fallback) |
| `<cache>/flex/…` | `<cache>/resource-tokens/…`; old files are ignored, users run `dci-flex logout` once before uninstalling to revoke the old session |
| `dci-flex` binary from internal releases | `dci` from Homebrew, Scoop, WinGet, `.deb`/`.rpm` or `install.sh` |

### 12.3 Removed after customers have moved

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

Kept on the Flex side: the gateway's token verification, its RFC 9728
metadata, its auth-service registration, and its client configuration
snippets (§3.5).

## 13. Non-goals

- Printing the `dci login` session token or an API key for a client.
  `dci auth token` requires `--resource`; there is no form that returns the
  broad token.
- A generic OAuth client for third-party authorization servers. The command
  talks to one issuer, the one `dci login` already trusts (§6.2).
- Product knowledge: no Flex, MCP or gateway URL patterns, scope names or
  lifetimes in the CLI.
- Resources that require per-user browser consent at exchange time.
- Storing resource refresh tokens in the exchange design, or any credential
  in the OS keychain (the CLI keeps restish's file cache model).
- Device-code login (RFC 8628) for headless humans; `dci login`'s manual
  paste path covers that today.
- Proxying model or API traffic through the CLI.
- Changing what `dci login` issues, or the `provided` AI path (§9).
- A separately signed, notarized or attested binary.

## 14. Open questions

1. **Exchange or fallback.** Will auth-service accept the `cli` session,
   DCI API keys and service-account tokens as RFC 8693 subjects for the
   public `cli` client (A1, A2)? This decides whether §4.4 is ever built.
2. **`dci auth` as a group.** `auth` is a `login` alias today. The spec
   keeps bare `dci auth` logging in. Alternatives: `dci token`, or
   `dci login token`.
3. **`DCI_API_KEY_FILE` scope.** CLI-wide (proposed) or `auth token` only.
4. **Gating.** Hidden and server-gated (proposed), or an extra opt-in env
   variable during the pilot.
5. **Dependency.** `github.com/gofrs/flock` as a new direct dependency, or
   a small in-repo `flock`/`LockFileEx` wrapper.
6. **macOS signing.** `dci` ships unsigned through Homebrew and
   `install.sh`. Was notarization in #216 a customer requirement that `dci`
   must now meet, or a consequence of shipping a separate binary?
7. **Dev issuer.** How a pilot points the command at the dev issuer: a dev
   `dci login` profile, or deriving the token URL under `DCI_API_BASE_URL`.

## 15. References

- RFC 6749 (OAuth 2.0), RFC 7009 (revocation), RFC 7636 (PKCE), RFC 8252
  (native apps, loopback redirects), RFC 8693 (token exchange), RFC 8707
  (resource indicators), RFC 9728 (protected resource metadata).
- AI-FEDERATION-SPEC.md §4.5 and §5, ai_credentials.go.
- login_page.go, main.go (`writeConfig`, `registerAuthCommands`,
  `applyAPIKeyAuth`, `restishCacheDir`), error_contract.go.
- doiteng/taskonomics-infrastructure#216 and its review thread.
