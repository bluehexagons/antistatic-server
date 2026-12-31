# antistatic-server

Low-overhead lobby, matchmaking, peer-introduction, and bounded reporting
server with a bundled profile for
[Antistatic](https://antistaticgame.com/), the uncompromising platform fighter
by bluehexagons.

The coordination core is designed to be straightforward to adapt in a source
fork. It uses ordinary typed Go configuration and a few conspicuous
game-specific files rather than plugins, runtime dispatch, or a matchmaking
rule language. See [FORKING.md](FORKING.md) for the complete adaptation
checklist.

Built on [bluehexagons/gomoose](https://github.com/bluehexagons/gomoose)

## Features

- IPv4 and IPv6 support
- Keyed lobby and random matchmaking endpoints
- Match-by-code tag leases for private quick matches
- Structured JSON logging with `log/slog`
- Configurable HTTP timeouts
- Automatic TLS with Let's Encrypt or custom certificates
- Rate limiting to prevent abuse
- Bounded in-memory lobby, matchmaking, and rate-limit state
- Docker support
- JSON and HTML health views with privacy-preserving lobby and matchmaking statistics
- Privacy-bounded crash, feedback, gameplay, performance, and netplay report storage
- TLS-only authenticated administration with traffic, error and report views

## Basic use

By default, running `antistatic-server` will run on port 80 without enabling HTTPS.
This is suitable only for public health/events and local development. Report
endpoints require HTTPS (except loopback development requests), and deployments
with admin credentials must use `-nohttp` or a trusted TLS-terminating proxy.

Run with `antistatic-server -help` to view all command line options.

### Game profile

The server starts with the built-in Antistatic profile. Pass
`-config path/to/game.json` to overlay a JSON game profile; the checked-in
[`config/antistatic.json`](config/antistatic.json) file is a complete,
prefilled starting point for forks:

```sh
antistatic-server -config config/antistatic.json -port 8080
```

The profile controls the service name shown by the health and admin pages, the
exact `compatibility_id` admitted by the API, recurring queue events,
report/metric route switches, and lobby and matchmaking lifetimes. Property
names use `lower_snake_case`. Durations use Go
duration strings such as `30s`, `2m`, and `1h`. An omitted property keeps the
Antistatic default. An `events` array replaces the whole default list, so an
empty one removes every event. Each entry stands on its own and needs every
field except `start_minute_utc`, which defaults to 0.

The file is bounded to 64 KiB and parsed and validated once at startup.
Unknown properties, invalid weekdays/durations, duplicate event IDs, and
values above compiled safety ceilings fail startup with a field-specific
error. Request handlers consume the already parsed typed configuration and do
not interpret the profile again.

The hard ceilings currently allow at most 32 recurring events, a 10-minute
lobby member lifetime, a 5-minute waiting-ticket lifetime, a 15-minute active
match lifetime, and 24-hour report-retention and match-code lease lifetimes.
The existing capacity, request-size, identifier, and storage bounds below are
not configurable.

#### Adapting the source for another game

The runtime profile intentionally stops short of being a rule language or
plugin system. Forks normally make their game-facing changes in a few
conspicuous files:

- `antistatic_profile.go` owns the bundled service identity, compatibility
  partition, feature defaults, timeouts, and recurring events.
- `antistatic_matchmaking.go` owns typed ticket metadata, its validation,
  compatible-ticket policy, and host/client role assignment.
- `antistatic_reports.go` owns the game-specific gameplay metric schema,
  validation, and ingestion handler.
- `admin/antistatic_gameplay.gohtml` defines the retained gameplay columns, and
  `antistatic_admin.go` the fields that their summary and filter use.
- `antistatic_public.go` owns the landing page's branding and links, and the icon
  that the admin pages also show.
- `antistatic_accounts.go` owns account-backed quick play.

The generic lobby lifecycle, peer endpoint disclosure, ticket ownership,
storage mechanics, and HTTP plumbing remain in their ordinary source files.
Changing a wire shape also requires updating `protocol/openapi.json`, its
shared fixtures, and regenerating `protocol/index.d.ts` with `npm run
generate`. The step-by-step source, client, test, and release workflow is in
[FORKING.md](FORKING.md).

By default, HTTPS support looks for `cert.key` and `cert.crt` in the working directory.
Use `-cert path` and `-key path` to specify custom locations.
Specifying a port using -tlsport will implicitly enable TLS.

### CLI Flags

| Flag                   | Default                     | Description                                                                               |
| ---------------------- | --------------------------- | ----------------------------------------------------------------------------------------- |
| `-host`                | ""                          | HTTP host to listen on                                                                    |
| `-port`                | 80                          | HTTP port to listen on                                                                    |
| `-tls`                 | false                       | Enables TLS (sets tlsport to 443 if unspecified)                                          |
| `-tlshost`             | ""                          | TLS host to listen on                                                                     |
| `-tlsport`             | 0                           | TLS port to listen on                                                                     |
| `-cert`                | cert.crt                    | File to use as TLS cert                                                                   |
| `-key`                 | cert.key                    | File to use as TLS key                                                                    |
| `-autocert`            | ""                          | Domain for automatic TLS (Let's Encrypt)                                                  |
| `-autocert-cache`      | certs                       | Cache directory for autocert certificates                                                 |
| `-nohttp`              | false                       | Disables the application HTTP listener (autocert still serves ACME challenges on port 80) |
| `-read-timeout`        | 15s                         | HTTP read timeout                                                                         |
| `-write-timeout`       | 15s                         | HTTP write timeout; keep it above the 10-second long-poll limit                           |
| `-idle-timeout`        | 60s                         | HTTP idle timeout                                                                         |
| `-trust-proxy`         | false                       | Trust X-Forwarded-For and X-Real-IP headers                                               |
| `-trusted-proxy-cidrs` | ""                          | Comma-separated CIDR allowlist for trusted reverse proxies                                |
| `-stun-host`           | ""                          | Bind address for the built-in STUN responder (default: dual-stack any-address)            |
| `-stun-port`           | 0                           | UDP port for the built-in STUN responder (0 disables; conventional value is 3478)         |
| `-config`              | built-in Antistatic profile | Optional JSON game profile to overlay on the defaults                                     |
| `-licenses`            | false                       | Print the licenses of the server and the code it includes, then exit                      |
| `-check`               | (none)                      | Host a lobby and make matches on the server at this URL, then exit                        |

Boolean flags take no separate value: write `-nohttp` or `-nohttp=false`.
Flag parsing stops at the first unexpected argument, so the server refuses to
start rather than ignore the flags after it.

### Operational limits

To keep memory and CPU bounded under abusive traffic, the server enforces fixed in-memory limits:

| Limit                                     | Value     |
| ----------------------------------------- | --------- |
| URL path length                           | 512 bytes |
| Request body size                         | 10 KiB    |
| Request header size                       | 32 KiB    |
| Tracked rate-limit clients                | 65,536    |
| Active lobbies                            | 10,000    |
| Members per lobby                         | 128       |
| Active matchmaking tickets                | 20,000    |
| Total tickets, including report retention | 40,000    |
| Active matchmaking matches                | 10,000    |
| Match-by-code tag leases                  | 20,000    |
| Match-by-code tag leases per client IP    | 8         |
| Registrations protected against replay    | 80,000    |
| Queue pools with statistics               | 10,000    |
| Report collection file                    | 64 MiB    |
| Retained records per collection           | 10,000    |
| Missing URLs listed for the operator      | 500       |
| Error causes listed for the operator      | 200       |
| Log messages kept for the operator        | 500       |

Each client may send 120 requests at once, refilling at 60 per minute, and 120
STUN requests, refilling at 300 per minute. Report endpoints have an additional
[limit of their own](#report-collection-api). These limits and the tag-lease
limit count an IPv6 client by its /56 prefix, the least that providers are
advised to give each home. Homes that get less share these limits with their
neighbors, as IPv4 clients behind one address do.

When a capacity limit is reached, new state-creating requests return `503 Service Unavailable`; existing tickets and lobby members can continue to refresh until they expire or are deleted.
At lobby capacity, admission checks for expired lobbies at most once per second.
At the total ticket limit, new matchmaking registrations evict the oldest
report-only ticket. Active searches and matches are never evicted for reports.
Beyond the queue pool limit, the server forgets the statistics of the pool that
has been idle longest.
A report collection that reaches either of its limits drops its oldest records,
a tenth of the limit at a time, and logs a warning. It never refuses a new
report for being full.

### Environment variables

| Variable                        | Description                                                                                                         |
| ------------------------------- | ------------------------------------------------------------------------------------------------------------------- |
| `ANTISTATIC_DATA_DIR`           | Directory for reports and matchmaking activity. When unset, collection endpoints return 503.                        |
| `ANTISTATIC_ADMIN_USERNAME`     | HTTP Basic username for `/admin/`. Must be set with the password.                                                   |
| `ANTISTATIC_ADMIN_PASSWORD`     | HTTP Basic password for `/admin/`. Must be set with the username.                                                   |
| `ANTISTATIC_ACCOUNT_API_ORIGIN` | HTTPS origin of the API behind [account-backed quick play](#account-backed-quick-play). Must be set with the token. |
| `ANTISTATIC_RELAY_TOKEN`        | Secret shared with that API, 32 to 128 base64url characters. Must be set with the origin.                           |
| `ANTISTATIC_SECURITY_CONTACT`   | Security disclosure contact as a `mailto:` address or HTTPS URL. Must be set with an expiry.                        |
| `ANTISTATIC_SECURITY_EXPIRES`   | RFC 3339 timestamp or `build+180d` for a timestamped build. Must be set with a contact.                             |
| `ANTISTATIC_SECURITY_CANONICAL` | Optional HTTPS URL of this host's `/.well-known/security.txt`.                                                      |
| `ANTISTATIC_SECURITY_POLICY`    | Optional HTTPS URL of the vulnerability disclosure policy.                                                          |

If exactly one admin credential is set, startup fails. If both are unset, admin
routes are not registered and return 404. Admin pages can still be enabled when
the data directory is unset; report collections then show storage as unavailable.

Security disclosure is opt-in. Leave all four security variables unset to return
404 on both paths. With a contact and expiry, `/.well-known/security.txt` lists
the contact, expiry, English as the preferred language and any configured URLs.
The legacy `/security.txt` path redirects there. Both require HTTPS, including
the trusted-proxy checks below. Neither response is cached. Invalid settings
or a missing contact or expiry prevent startup.

The [official manifest](basaltwater.json) stamps the UTC build time into the
binary with `-X main.securityBuildTime` and sets expiry 180 days later.
Rebuilding renews the file. Restarting or rolling back keeps the original
expiry. Verify the mailbox and [policy](SECURITY.md) before redeployment.
For an unstamped binary, set an explicit date less than a year ahead.
The server logs a warning 30 days before expiry or at startup inside that
window. After expiry both paths return 404 and startup logs a warning.

### Examples

- `antistatic-server -tls -cert /etc/tls/server.crt -key /etc/tls/server.key` - Custom cert/key locations
- `antistatic-server -tls -nohttp` - HTTPS only, no HTTP
- `antistatic-server -port 8080` - Custom HTTP port
- `antistatic-server -autocert example.com` - Automatic TLS with Let's Encrypt
- `antistatic-server -autocert example.com -autocert-cache /var/cache/certs` - Custom cache directory
- `antistatic-server -read-timeout 30s -write-timeout 30s` - Custom timeouts
- `antistatic-server -trust-proxy -trusted-proxy-cidrs 127.0.0.1/32` - Trust proxy headers from a local reverse proxy

Automatic TLS listens on all interfaces at `-tlsport` (port 443 when omitted). With `-nohttp`, the application HTTP listener stays disabled, but autocert still opens port 80 on all interfaces for ACME HTTP-01 challenges. Both TCP ports must be publicly reachable for certificate issuance and HTTPS service.

### Built-in STUN responder

The server can answer RFC 5389 Binding Requests on a UDP port so the
matchmaking client can discover its externally-mapped UDP endpoint without
relying on a third-party STUN service. Enable it with `-stun-port 3478` (and
optionally `-stun-host` to bind a specific address). The UDP port must be
reachable directly from the public internet; UDP traffic is not forwarded by
HTTP reverse proxies, so route 3478/udp through the host firewall to the
server process.

The responder only emits Binding Success replies with a single
XOR-MAPPED-ADDRESS attribute — no auth, no relay, no TURN — and discards
anything that isn't a well-formed Binding Request, so it has the same minimal
attack surface as the existing HTTP listener.

### Reverse proxy setup

`-trust-proxy` requires a nonempty `-trusted-proxy-cidrs` list at startup.
The server honors forwarded headers only when the immediate TCP peer is in
that list. Requests from a trusted proxy must contain one unambiguous, valid
`X-Forwarded-For` or `X-Real-IP` client address. Missing or multi-hop values
are rejected to avoid grouping unrelated clients under the proxy address.

Direct loopback `GET` and `HEAD` probes of `/health` may omit both forwarding
headers, allowing local service monitors to check readiness. These probes remain
rate limited.
Other routes still require a forwarded identity when the peer is trusted, and
malformed or conflicting forwarding headers are rejected even on `/health`.

On HTTPS-only routes, a trusted proxy must also supply exactly one
`X-Forwarded-Proto: https` header, even when it connects to the server over
TLS. The header must describe the client connection.

HTTPS responses set `Strict-Transport-Security: max-age=31536000` for this
host. If the proxy sets its own policy, replace the upstream header so the
client receives exactly one. Use a dedicated hostname for HTTPS.

For example, when nginx runs on the same host and proxies to the Go server over loopback, use `-trust-proxy -trusted-proxy-cidrs 127.0.0.1/32`.
If nginx connects over IPv6 loopback, include `::1/128` as well.
Configure the proxy to overwrite one client identity header with its resolved
client address rather than appending a chain. For nginx:

```nginx
proxy_set_header X-Forwarded-For $remote_addr;
proxy_set_header X-Real-IP "";
proxy_set_header X-Forwarded-Proto $scheme;
```

Do not use `$proxy_add_x_forwarded_for` for this service. Health probes sent
through a trusted proxy must follow the same rule; otherwise the fail-closed
identity check returns `400 Bad Request`.

Quick command to generate a self-signed certificate:

```bash
openssl req -newkey rsa:2048 -nodes -keyout cert.key -x509 -days 36525 -out cert.crt
```

## Endpoints

[`protocol/openapi.json`](protocol/openapi.json) is the OpenAPI 3.1 source of
truth for the JSON API. `npm run generate` updates the published TypeScript
declarations, while `npm run check` validates local references and shared
fixtures, type-checks and lints the tooling, checks Oxfmt formatting, and fails
if the generated file is stale. The package intentionally adds no runtime
validation or handler generation to the server.

| Method        | Endpoint                               | Description                                                                            |
| ------------- | -------------------------------------- | -------------------------------------------------------------------------------------- |
| `GET`, `HEAD` | `/`                                    | Small landing page linking to the homepage, Steam, and itch.io                         |
| `GET`, `HEAD` | `/favicon.ico`                         | Bundled Antistatic PNG icon                                                            |
| `GET`, `HEAD` | `/robots.txt`                          | Disallow service crawling while allowing the landing page's noindex to be read         |
| `GET`, `HEAD` | `/.well-known/security.txt`            | Optional operator-configured security disclosure contact and expiry                    |
| `GET`, `HEAD` | `/security.txt`                        | Temporary redirect to the canonical security file when configured                      |
| `GET`, `HEAD` | `/health`                              | JSON health check with live counts, split HTTP/game error logs, and aggregate activity |
| `GET`, `HEAD` | `/health.html`                         | Human-readable HTML health view with the same data                                     |
| `GET`, `HEAD` | `/events`                              | Upcoming recurring community queue events                                              |
| `PUT`         | `/api/v1/lobbies/{key}`                | Register/update a lobby member                                                         |
| `DELETE`      | `/api/v1/lobbies/{key}`                | Remove a lobby member                                                                  |
| `PUT`         | `/api/v1/matchmaking/{ticket}`         | Register, refresh, or long-poll a matchmaking ticket                                   |
| `DELETE`      | `/api/v1/matchmaking/{ticket}`         | Cancel a matchmaking ticket                                                            |
| `POST`        | `/api/v1/matchmaking/{ticket}/outcome` | Submit an authenticated coarse game outcome                                            |
| `POST`        | `/api/v1/reports/crash`                | Submit a crash report                                                                  |
| `POST`        | `/api/v1/reports/feedback`             | Submit feedback                                                                        |
| `POST`        | `/api/v1/metrics/gameplay`             | Submit a coarse gameplay sample                                                        |
| `POST`        | `/api/v1/metrics/performance`          | Submit a coarse performance sample                                                     |

The landing page advertises `/health` and `/health.html` in the HTTP `Link`
header with the `status` relation. Its HTML keeps the focus on the game.
Service responses carry
`X-Robots-Tag: noindex, nofollow`; the landing page also includes the matching
robots meta tag. `/robots.txt` disallows service crawling except the exact root
page, so crawlers can read its noindex directive. These are voluntary crawler
directives, not access controls.

The landing page, stylesheet (`/site.css`), and icon are embedded in the binary
and need no runtime asset directory. The icon is copied from Antistatic's
`app/icons/icon.png`. Forks should replace the branding and links through
`antistatic_public.go` and the `public/antistatic.*` assets.

### Report collection API

Report collection requires `Content-Type: application/json`, rejects unknown
fields and trailing JSON, and uses the global 10 KiB request limit. In the
current v1 schema, every body carries `client_version` for diagnostics and
`compatibility_id` for exact admission. A mismatch returns `426` JSON with the
server's expected identifier. All records store `client_version`.
Report endpoints require HTTPS for non-loopback clients; an insecure request
returns `426` plaintext before its JSON body is decoded. They allow at most 20
requests initially, refilling at 10 requests per minute per client IP and
report path. They do not enable CORS; desktop clients send requests directly.
Every `event_id` must be a fresh random 16-80 character identifier containing
only letters, digits, `_`, and `-`; it exists only to make retries idempotent.
The raw client value is never persisted. While the process is running, the
store uses a process-keyed opaque digest for in-memory retry handling; retries
after a server restart may create a second record.

Crash reports accept:

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "event_id": "random-retry-id-0001",
  "platform": "linux",
  "arch": "amd64",
  "reason_code": "segfault",
  "symbols": ["game::update", "engine_main"]
}
```

`client_version` uses the bounded application-version format. `platform` is
`windows`, `linux`, `macos`,
`steamdeck`, or `unknown`. `arch` and `reason_code` are bounded identifiers. `symbols` is required, has at most
48 entries of at most 120 identifier-like characters each, and rejects paths.
The response is `201` with `{"report_id":"cr-..."}`. A duplicate event ID
returns the original ID.

Feedback accepts:

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "event_id": "random-retry-id-0002",
  "category": "bug",
  "subject": "Short summary",
  "body": "Description without logs, paths, addresses, or credentials.",
  "related_report_id": "cr-0123456789abcdef"
}
```

`category` is `bug`, `feedback`, or `other`; subject and body are limited to
120 and 6,000 characters. `related_report_id` is optional and accepts a server
crash, feedback, or netplay report ID. Feedback returns the same 201 response
and retry behavior as crash reports.

Gameplay metrics accept:

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "event_id": "random-retry-id-0003",
  "mode": "versus",
  "stage": "arena",
  "character": "carbon",
  "opponent_character": "silicon",
  "online": true,
  "completed": true,
  "duration_frames": 3600,
  "local_players": 1,
  "cpu_players": 0,
  "result": "win"
}
```

The four names are bounded identifiers. Player counts are 0-8, duration is
0-10,000,000 frames, and result is `win`, `loss`, `draw`, `unknown`, or `quit`.

Performance metrics accept:

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "event_id": "random-retry-id-0004",
  "platform": "linux",
  "arch": "amd64",
  "renderer_family": "vulkan",
  "gpu_vendor": "amd",
  "memory_gib_bucket": "16-31",
  "cpu_cores_bucket": "9-16",
  "resolution_bucket": "1440p",
  "sample_frames": 600,
  "frame_ms_avg": 8.4,
  "frame_ms_p95": 12.1
}
```

Renderer families are `opengl`, `vulkan`, `metal`, `direct3d11`,
`direct3d12`, `webgl`, `other`, or `unknown`. GPU vendors are `amd`, `intel`,
`nvidia`, `apple`, `qualcomm`, `arm`, `imagination`, `other`, or `unknown`.
Memory buckets are `under-4`, `4-7`, `8-15`, `16-31`, `32-63`, `64-plus`, or
`unknown`; CPU buckets are `1-2`, `3-4`, `5-8`, `9-16`, `17-plus`, or
`unknown`; resolution buckets are `720p-or-less`, `1080p`, `1440p`,
`2160p-or-more`, `other`, or `unknown`. Frame values must be finite, positive,
at most 1,000 ms, and p95 must not be below the average. Both metric endpoints
return 204 and deduplicate event IDs within retention.

### Report storage and administration

`ANTISTATIC_DATA_DIR` contains a separate append-only JSON Lines file for each
enabled report feature: `crash.jsonl`, `feedback.jsonl`, `gameplay.jsonl`,
`performance.jsonl`, or `netplay.jsonl`. Disabled collections are not opened,
created, compacted, or shown in the admin UI. Existing files are left in place
when a feature is disabled so re-enabling it is reversible.
Use a data directory exclusive to one server process. On Unix, the directory
is mode 0700 and files are mode 0600. On Windows, set the data directory's ACL
to restrict access to the service account and authorized operators. Report
files inherit permissions from the directory when they are created. Writes are
serialized and synced. Startup and daily maintenance compaction drop malformed
records and expired data. Readers tolerate an incomplete final line. Crash and
coarse netplay reports are retained 90 days, feedback 365 days, and metrics 30 days.
A record dated ahead of the server's clock is kept until a later record expires,
so starting before the clock synchronizes does not delete stored reports.
Compaction needs free disk space for a copy of each file. If it fails, the
server logs the error, keeps running, and tries again five minutes later.
If startup can read a collection but cannot rewrite it, the server still
tracks its record count and netplay IDs. New reports can be appended while
there is room. A collection that could not be read at startup rejects writes
until a retry reads it successfully.

The directory also has `activity.json`, the hourly matchmaking totals of the last
14 days: searches, waits, matches and coarse outcomes across all queues. It is
replaced within 30 seconds of a change and on shutdown. If it cannot be read, the
server logs the error and starts counting anew.

Records contain only a random server report ID, a server time rounded to 15
minutes, app version, and the documented typed fields. The store never adds
client IPs, user agents, authorization headers, tokens, network endpoints,
request paths or payloads, client timestamps, install/session identifiers,
raw logs, or arbitrary metadata. Clients must not put those values into
feedback text. Authenticated netplay reports persist only report ID, version,
coarse event code, and rounded server time; a persistence failure does not
change matchmaking or its response. Netplay persistence uses a bounded
64-record best-effort queue so disk I/O never delays the report response. Each
queued record gets at most two write attempts with a short fixed backoff. A
duplicate received while an ID is pending shares that bounded retry; after a
final failure, a later duplicate can enqueue the same stable report ID again.
A full queue drops that persistence attempt, and already-persisted IDs are not
written twice. Ordinary shutdown drains records that were accepted into the
queue before closing the store.

The dependency-free admin UI is under `/admin/`. Its
[server pages](#admin-server-pages) are always available. Report collections appear
only when the game profile enables them. Each has a summary, with the reports over
time and how many share a version, platform, crash reason or other value. The
summary also shows the median frame time of performance samples and how many of the gameplay
samples with a winner or a draw were won. Choosing a value narrows the summary down to it.
The list has the retained records in groups of 50, newest first. Times are shown
in 15-minute UTC buckets. Crash and feedback details lead to the next newer and
older report, and back to the page containing that record. Feedback can link to related crash or
feedback reports when their views are enabled. A link to a report that has
expired returns 404.

The bare `/admin` URL redirects to `/admin/` before
challenging for credentials so the Basic authentication scope stays under
`/admin/`. Usernames cannot contain a colon. Neither credential may contain
ASCII control characters. Every admin resource, including
`/admin/style.css`, requires HTTP Basic authentication over
TLS. `X-Forwarded-Proto: https` is accepted only when `-trust-proxy` is enabled
and the immediate peer is in `-trusted-proxy-cidrs`. Do not expose Basic auth
over plain HTTP. A reverse proxy must overwrite, not append or pass through,
`X-Forwarded-Proto` from the client and set it from the proxy's own TLS state.
When the server exposes its TLS listener directly and admin auth is enabled,
also pass `-nohttp`; the application cannot prevent a browser from
preemptively sending cached Basic credentials to a separately published plain
HTTP listener.

For backups, snapshot or copy the data volume. A copy made during a write may
end with a partial JSON line, which restore reads safely ignore; a stopped
server or filesystem/volume snapshot gives a fully consistent set. Preserve
the Unix mode bits or Windows ACLs after restore. Backups contain user
feedback and should be encrypted and access-controlled.

Lobby and matchmaking ownership uses `Authorization: Bearer <token>`. The
first successful `PUT` returns a `token`; clients send it when refreshing,
deleting, or reporting on the same member or ticket. Tokens should not be
logged or shared. Coordination responses use `Cache-Control: no-store`.

### Admin server pages

These pages work without `ANTISTATIC_DATA_DIR`. Their data is in memory, so it
starts over with the process. With a data directory, the 14 days of matchmaking
activity behind **Queue times**, **Match results** and **Time of day** carry over.
Every time is in UTC.

- **Overview** starts with what needs attention: server errors in the last hour,
  [in-memory limits](#operational-limits) that are at least 80% full and report
  collections that can't be read. Below are the current searches and lobbies,
  match and error rates, the last 24 hours as charts, the latest warnings and
  errors, and how many reports each collection has and got in the last 24 hours.
- **Health** shows how much of each in-memory limit is in use and the totals that
  `/health` counts.
- **Log** has the latest 250 routine messages and the latest 250 warnings and
  errors from the [server log](#logging), including stack traces.
- **Requests** charts requests, the error rate and 4xx and 5xx responses over the
  last hour, 24 hours or 14 days. Successful health checks and admin pages are
  left out, because watching the server would hide its errors.
- **Errors** lists the causes of error responses since startup with their
  messages.
- **Missing URLs** lists what was answered with 404, by count or latest first. It
  leaves out query strings and shows lobby keys and ticket IDs as `{key}` and
  `{ticket}`. When the list is full, a new URL replaces the one that has gone
  longest without a request.
- **Routes** has the requests, error rate and response times of each route since
  startup, including health checks and admin pages.
- **Queue times** shows how many searches ended with and without a match and how
  long players waited in each case, over the last 24 hours or 14 days.
- **Queues** shows who is searching now, and what became of the searches in each
  queue by client and peer version. All friend codes share one row.
- **Match results** has what clients reported about their matches, and the latest
  game errors with links to their netplay reports.
- **Time of day** combines 14 days of activity by UTC hour, next to the community
  events. Hours with few players are not hidden as they are on `/health`.

Charts have a table view with the same numbers. The filter of a list finds the
entries that contain every given word, or `"several words"` in quotes. For
reports, a field can have an exact value, as in `version:0.10.8 platform:linux`;
choosing values in a summary shows the names of the fields. Filters, time windows and other choices
are part of the address, so a view can be bookmarked. The pages use no scripts.
They show the state from when they were loaded, and can load themselves again
every 30 seconds.

None of this includes client addresses or user agents. Requests to the separate
port 80 listener that `-autocert` opens with `-nohttp` are not counted.

### Health Endpoint Response

```json
{
  "status": "ok",
  "start_time": "2026-04-27T09:17:56.123Z",
  "lobby_count": 3,
  "ticket_count": 2,
  "match_count": 1,
  "tag_lease_count": 1,
  "lobbies_created": 12,
  "successful_matches": 8,
  "queue_attempt_count": 23,
  "match_connection_success_count": 6,
  "match_connection_failure_count": 2,
  "queue_cancellation_count": 9,
  "queue_expiration_count": 4,
  "http_error_count": 1,
  "game_error_count": 0,
  "activity": {
    "window_days": 14,
    "timezone": "UTC",
    "hours": [{ "hour_utc": 0, "attempts": 12, "matches": 4, "average_match_wait_ms": 22000 }]
  },
  "events": [
    {
      "id": "americas-community-queue",
      "name": "Americas community queue",
      "region": "Americas",
      "weekday": "Saturday",
      "start_hour_utc": 21,
      "start_minute_utc": 0,
      "duration_minutes": 60,
      "active": false,
      "starts_at_utc": "2026-08-01T21:00:00Z",
      "ends_at_utc": "2026-08-01T22:00:00Z"
    }
  ],
  "version": "0.6.4"
}
```

The `activity.hours` values are aggregated across all queues for the last 14
days and grouped only by UTC hour. It records successful matchmaking-ticket
creations and matches, not IP addresses, ticket IDs, queue names, characters,
tags, or tokens. Hour buckets with fewer than three attempts are suppressed.
Visible buckets also include client connection successes/failures and queue
cancellations/expirations. Post-connect runtime diagnostics do not inflate the
connection-failure counter.
With a data directory, these hourly totals survive restarts. The other counters
in this response are in-memory and start from zero. All of them are intended as a
rough guide for when queueing is likely to be quieter, not as a player census.

`successful_matches` counts pairs formed by the server. The connection success
and failure counters come from the client report contract below; a match with
no report is intentionally left as unreported rather than guessed as a
failure. Queue cancellations and expirations count tickets that were canceled
or waited past their timeout.

The `http_errors` and `game_errors` arrays contain only a short, bounded list
of coarse error codes, alongside the aggregate error counters. HTTP errors are
protocol or request failures such as an invalid path below `/api/v1`. Requests
for any other unknown URL, which are mostly scanners, count toward
`http_error_count` but are not listed. Game errors are server
failures and authenticated client reports of a small, fixed set of
connection/handshake/runtime failures. Client reports include an anonymous
report ID so an operator can correlate a player's bug report with the coarse
event. Timestamps are rounded to 15 minutes and request paths, addresses,
tokens, and free-form client messages are never included in the health
response.

### Lobby Check-In PUT Body

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "port": 45860,
  "local_ips": ["192.168.1.20", "10.0.0.20"],
  "local_endpoints": [{ "ip": "192.168.1.20", "port": 45860 }]
}
```

`local_ips` and `local_endpoints` are optional. Entries are sanitized to private-scope addresses, and non-loopback endpoint IPs must also appear in `local_ips`. They are only reflected to lobby peers seen from the same public IP.

Each public address family expires independently after `timeouts.lobby_member`
without a check-in on that family. A membership stays active while another
family keeps checking in. A returning family can use the same member token.
A check-in that would duplicate another live member's public IP and port
returns 403, including when refreshing an existing membership.

### Lobby Check-In Response

```json
{
  "lobby": {
    "key": "ABC123",
    "members": [
      {
        "endpoints": [{ "ip": "198.51.100.10", "port": 45860 }],
        "local_ips": ["192.168.1.20"]
      }
    ]
  },
  "endpoint": {
    "ip": "198.51.100.10",
    "port": 45860
  },
  "token": "member-owner-token"
}
```

### Matchmaking PUT Body

```json
{
  "client_version": "0.10.8",
  "peer_version": "0.10.8/menu-input-context-3/contacts-1",
  "compatibility_id": "antistatic-v1",
  "queue": "default",
  "port": 45860,
  "metadata": {
    "character": "Carbon"
  },
  "local_ips": ["192.168.1.20", "10.0.0.20"],
  "local_endpoints": [{ "ip": "192.168.1.20", "port": 45860 }]
}
```

Send the exact peer handshake version on every PUT, including recovery and
long polls. Tickets match only within the same service ID, queue, client
version and peer version. An omitted or empty `peer_version` can match only
another unversioned ticket of the same client version. Changing either version
on an existing ticket returns 409. Friendly code ownership stays with the
lease holder across upgrades. Deploy this server before enabling the field
in clients because older servers reject unknown request fields.

`metadata` is the small game-specific part of the matchmaking contract. The
bundled Antistatic profile currently requires one bounded `character` string;
the server otherwise treats matching, endpoint exchange, and ticket lifecycle
as generic coordination. The local fields follow the same sanitization and
visibility rules as lobby check-ins. They let same-NAT or same-host clients try
LAN/loopback tunnel candidates without exposing local addresses to unrelated
WAN peers.

Waiting tickets expire each public address family independently using
`timeouts.matchmaking_ticket`. A fresh family keeps the ticket in the queue,
and a returning family can use the same ticket token. Once paired, a match
retains its endpoint snapshot for the peer introduction window.

For Match by Code, set `queue` to `code` and include a JSON claim:

```json
"match_code": {
  "self_tag": "ALPHA1",
  "peer_tag": "BRAVO2",
  "self_tag_token": "persisted-random-256-bit-secret"
}
```

The server leases the self tag to one owner token for 1 hour, returns that
token as `tag_token`, and only matches reciprocal claims (`A -> B` with
`B -> A`). Matching is case-insensitive. A single client IP can hold at most
8 active match-code leases. Persist a random 256-bit `self_tag_token` before
the first PUT; a new lease adopts it. If the response is lost, the same secret
and tag pair recover the ticket on PUT or authenticate its DELETE without the
missing ticket token. Omitting it requests a server-generated tag token.
When a lease expires, its waiting search is removed
and pending long polls are notified. Matched tickets remain available for
outcome reporting until their separate retention timeout. This also applies
when a deployment configures a lease shorter than the waiting-ticket lifetime.

### Matchmaking Queue Measurements

Waiting, matched, and canceled matchmaking responses include aggregate `queue`
measurements for the same compatibility identity, queue, client version and peer version:

```json
{
  "status": "waiting",
  "ticket": "ticket-id",
  "endpoints": [{ "ip": "198.51.100.10", "port": 45860 }],
  "token": "ticket-owner-token",
  "queue": {
    "players_waiting": 1,
    "own_wait_ms": 12000,
    "oldest_wait_ms": 12000,
    "match_count": 4,
    "average_match_wait_ms": 22000
  }
}
```

The queue data is privacy-preserving aggregate state only. It does not include other players' tickets, IPs, characters, or tokens.

Queue responses may also include cumulative `queue_attempt_count`,
`match_connection_success_count`, `match_connection_failure_count`,
`queue_cancellation_count`, and `queue_expiration_count` for that queue. These
are aggregate counters and do not identify other players.

Players on different game versions are never matched, because their games would
not stay in step. While a ticket is waiting, `other_version_players_waiting`
counts the players in the same queue, or the friend with the reciprocal match
code, that only a different client or peer version keeps apart.
`newer_version_players_waiting` is the part of them on a later `X.Y.Z` client
version, so the game can suggest an update. Both are omitted when zero. The
versions themselves are not sent, because any client can claim any version.

A matchmaking `PUT` may include `?wait=N` to wait up to `N` seconds for a match before returning a waiting response. Values are clamped to 10 seconds, and the request returns early when the ticket is matched or the client disconnects.

### Account-backed quick play

Set `ANTISTATIC_ACCOUNT_API_ORIGIN` to the HTTPS origin of a compatible
`antistatic-db` instance and `ANTISTATIC_RELAY_TOKEN` to the same server-only
secret used by that instance. The game uses HTTPS for the account queue.
Use loopback HTTP for local integration tests. The relay advertises
`"account_matchmaking_queue":"account-quickplay"`
in `GET /health` when configured.

Start an `account-quickplay` ticket with a `queue_grant` issued for that queue
and a fresh 32-byte base64url `registration_token`. Repeat the same ticket ID,
grant, and proof after a lost first response. Once the relay returns the ticket
bearer, use it for refreshes and omit the grant. Use a fresh grant and ticket
for a new search after expiry or cancellation. A `409` on grant redemption
means the grant is unavailable for that ticket. A `503` means account
admission is temporarily unavailable or disabled. If it includes
`Retry-After`, wait that many seconds before retrying admission.

The account queue pairs its own tickets. A pairing remains `waiting` until
the account service accepts the assignment, then both players receive the
same `match.account_match_id`. Account registration retries reuse the same
assignment. Calls to the account API count against the optional long-poll
budget. The account API handles win, loss, and draw reports. When a call to it
fails, the log says why, such as `unexpected status 401` for a relay token that
the two servers do not share. It writes at most one such message per minute.
Guest quick play and Match by Code can operate independently during an
account API outage.

### Client game reports

After a matchmaking ticket has been matched, the client may report a game
failure with an authenticated `POST`:

`POST /api/v1/matchmaking/{ticket}/outcome`

The request must include the ticket bearer token, client identity, queue (and
match-code claim when applicable), and one strict JSON event code. The server
keeps only the fixed event code in its bounded recent log and aggregate counter:

```json
{
  "client_version": "0.10.8",
  "compatibility_id": "antistatic-v1",
  "queue": "default",
  "event": "match_connect_failed"
}
```

Supported event codes are `match_connected`, `match_connect_failed`,
`match_handshake_failed`, `match_runtime_error`, `match_sim_desync`,
`match_rollback_refused`, and `match_peer_timeout`. Reports are authenticated
and idempotent per event and ticket. A successful response is
`{"report_id":"nr-..."}`; clients can show that anonymous ID to the player.

The peer-introduction match expires after two minutes, and its addresses are
discarded within 30 seconds of that.
The server retains a scrubbed ticket containing only routing/lifecycle fields,
its bearer credential, and report deduplication state for 20 minutes so
failures later in a normal match remain reportable. The health log stores only
the fixed event, report ID, and coarse time; it does not store request paths,
addresses, queue, character, free-form text, or stack traces.
Polling a canceled or expired retained ticket returns `status:"canceled"` with
an empty `endpoints` array; its bearer token remains valid only for the
authenticated report endpoint until the 20-minute retention deadline.
`match_connected` should be sent once the game connection/handshake is usable.
Runtime diagnostic events are tracked separately and do not count as
connection failures.

### Recurring community queue events

The server advertises the next occurrence of two public one-hour invitations
through `/events`, the health responses, and matchmaking responses:

| Event                    | UTC schedule             |
| ------------------------ | ------------------------ |
| Americas community queue | Saturday 21:00–22:00 UTC |
| Eurasia community queue  | Sunday 18:00–19:00 UTC   |

The schedule is a suggestion to concentrate otherwise sparse activity, not a
tracked session. Clients should convert `starts_at_utc` and `ends_at_utc` to
local time and may show a reminder or countdown. UTC keeps the advertised
instant stable when local daylight-saving rules change. The cache lifetime of
`/events` is at most five minutes and ends at the next event start or end,
whichever comes first.

### Matchmaking Matched Response

```json
{
  "status": "matched",
  "ticket": "ticket-id",
  "endpoints": [{ "ip": "198.51.100.10", "port": 45860 }],
  "token": "ticket-owner-token",
  "match": {
    "id": "antistatic-v1|default|TicketA|TicketB",
    "role": "host",
    "matched_at_ms": 1783692000123,
    "peer": {
      "endpoints": [{ "ip": "198.51.100.20", "port": 45861 }],
      "metadata": { "character": "Silicon" }
    },
    "self": {
      "endpoints": [{ "ip": "198.51.100.10", "port": 45860 }],
      "metadata": { "character": "Carbon" }
    }
  }
}
```

## Client setup

To use your own server, open **Settings → Privacy → Network Settings** in
Antistatic and enter its URL, such as `https://lobby.example.com`. If it runs
the built-in STUN responder, enter that as well with its port, such as
`lobby.example.com:3478`. Both players need the same server.

The `ANTISTATIC_SERVER_URL` and `ANTISTATIC_LOBBY_STUN_SERVICE` environment
variables override those settings.

## Logging

The server uses structured JSON logging via `log/slog`. Example log output:

```json
{
  "time": "2026-08-13T09:17:56.123Z",
  "level": "ERROR",
  "msg": "Request rejected: invalid remote address",
  "requestID": "abc123"
}
```

Request logs deliberately omit addresses, tokens, lobby/ticket identifiers,
request bodies, and report contents. Messages from Go's HTTP server, such as
failed TLS handshakes, have the peer address replaced with `[address]`.

## Docker

The image runs as the `antistatic` user. The server binary can bind the
default HTTP and HTTPS ports through its port-binding capability.

Build and run with Docker. Supply the source revision so `/health` can
identify the running image even though the build context excludes Git.

```bash
docker build --build-arg BUILD_VERSION="$(git rev-parse HEAD)" -t antistatic-server .
docker run -p 80:80 -p 443:443 antistatic-server
```

The server tells players the address their opponent connected from, so it has
to see real client addresses. Published ports can hide them: Docker Desktop,
rootless engines, and Docker's default network for IPv6 clients all substitute
an address of their own. Players then cannot reach each other, share a single
rate limit, and receive each other's LAN addresses as if they were on one
network. On Linux, use the host's network instead of `-p`. The STUN responder
needs it for the same reason:

```bash
docker run --network host antistatic-server -stun-port 3478
```

Anywhere else, forward HTTP through a [reverse proxy](#reverse-proxy-setup) that
sees the clients. The `endpoint` in a
[lobby response](#lobby-check-in-response) is the address the server saw.

Mount a customized game profile read-only and select it explicitly:

```bash
docker run -p 80:80 -p 443:443 \
  -v /host/config/my-game.json:/config/my-game.json:ro \
  antistatic-server -config /config/my-game.json
```

Persist reports and enable the TLS-only admin UI with a mounted data volume:

```bash
docker run -p 443:443 \
  -v antistatic-data:/data \
  -e ANTISTATIC_DATA_DIR=/data \
  -e ANTISTATIC_ADMIN_USERNAME=operator \
  -e ANTISTATIC_ADMIN_PASSWORD='replace-with-a-long-secret' \
  -v /host/tls:/tls:ro \
  antistatic-server -tls -nohttp -cert /tls/server.crt -key /tls/server.key
```

For automatic TLS, publish both ACME/HTTP and HTTPS and persist the certificate cache:

```bash
docker run -p 80:80 -p 443:443 -v antistatic-certs:/certs antistatic-server -autocert example.com -autocert-cache /certs
```

## Primary and fallback deployments

### Official deployment

[The deployment manifest](basaltwater.json) runs `mm0.antistaticgame.com`. It
serves the built-in `antistatic-v1` profile on loopback, trusts the local proxy,
and owns the public STUN socket on UDP 3478. The hostname
`stun.antistaticgame.com` needs DNS-only A/AAAA records pointing to that host.
Allow UDP 3478 in the provider firewall as well as on the host.

Upgrades run from the machine that holds the saved Basaltwater setup:

```bash
basaltw deploy HOST --yes
npm run check:deployment -- --current
```

`deploy` fetches the configured branch of every instance on `HOST`, builds it
next to the running server and swaps it in. If the new server cannot bind its
ports or answer `/health`, or fails its own `-check`, Basaltwater puts the
previous release back. `-check` hosts a lobby and makes a Quick Play and a Match
by Code match before players reach the new release. Data stays in place, and the
previous release can read what the new one wrote. The restart clears lobbies,
tickets and code leases, so prefer a quiet hour.

On a server built with `--build-on`, the first upgrade after `release_check` or
other `exec` settings change needs `basaltw patch HOST --build-target-auto`
instead of `deploy`. After a rejected release, push a fix and add
`--retry-build-setup` to the same command.

`check:deployment` tests the public addresses: HTTPS, `/health`, `/events`,
`security.txt`, STUN, lobbies and matchmaking. The lobby and match tests use
made-up clients that cannot meet real players. `--current` fails unless the
servers run this checkout's commit, so pull the deployed branch first.

The manifest also declares this check in `live_checks` to run every hour. It
remembers a successful lobby and matchmaking check for each server until that
server restarts. Failed tests repeat on the next run. Choose
a machine that stays on, other than the server, has this repository checked out
and is logged in to GitHub as its owner. It then runs the checks of all its
projects and reports failures to its notification targets:

```bash
basaltw patch AGENT_VM --live-checks
```

There, `basaltw manifest live-checks --scheduled` shows the last results. See
Basaltwater's [release and live checks](https://github.com/bluehexagons/basaltwater/blob/main/docs/services/release-and-live-checks.md).
To check from GitHub's network, run `gh workflow run deployment.yml`.

The check fails when `security.txt` has less than 30 days left. The scheduled
check also fails if it sees a published file disappear. A deployment with the
manifest's disclosure settings renews it.

Back up the reports on a schedule instead of before each upgrade. This is saved
with the setup, so it is only needed once:

```bash
basaltw patch HOST --backup /var/www/.basaltwater_shared /srv/backups/deployments daily keep=14
```

Results and rematches happen between the players' games and need two clients.
Antistatic's own tests cover them against the server version it pins.

### Several instances on one host

Only one process can own UDP 3478. Add `public-udp=off` to the deployment
source of every instance except the owner:

```bash
--deploy mm0.example.com 'https://github.com/bluehexagons/antistatic-server.git#branch=main' \
--deploy mm0-beta.example.com 'https://github.com/bluehexagons/antistatic-server.git#branch=main&public-udp=off'
```

The [manifest](basaltwater.json) then passes `-stun-port 0` to that instance
and declares no public listener for it. Clients of both instances can use the
owner's STUN responder. Each instance keeps its own HTTP port, data directory,
lobbies and tickets.

When using `--build-on`, the builder needs Go 1.27.5 or later. Node is only for
the protocol tooling, so the manifest leaves it out of deployment builds. Add
`--build-target-auto` the first time an instance
changes this option so its saved grant is regenerated. To move STUN to another
instance, deploy both with the option switched in one command.

This needs a Basaltwater version that supports `{{udp_PORT}}`. Update the
controller and any selected builder first; older versions reject the manifest.
Revisions before this option, including `release/antistatic-0.9.125`, always
start STUN and cannot use `public-udp=off`.

### Self-hosting for v0.9.125

The official servers no longer serve 0.9. To run a private server for that game
version, use the
[`release/antistatic-0.9.125` branch](https://github.com/bluehexagons/antistatic-server/tree/release/antistatic-0.9.125)
and its build and TLS instructions. Use your own hostname and set
`ANTISTATIC_SERVER_URL` to the same HTTPS origin on both clients before
launching the game. If using that branch's deployment manifest, replace
the STUN hostname with your own or disable its listener and remove
`public_udp` when another process already handles discovery.

### Maintenance and fallback

The 0.10 client tries the official primary first. For planned maintenance,
return HTTP 503 for unavailable registrations. Preserve the upstream status,
headers and body on other responses. A successful HTML maintenance page
looks like a malformed registration. Older deployments identify their
rejection of v1 requests with HTTP 404 and `X-Antistatic-Token` in
`Access-Control-Allow-Headers`. The v1 response `503 Lobby full` means a
specific lobby is full and its other members can still refresh and leave.

Separate processes keep independent lobbies, tickets, code leases and report
state. Keep existing authenticated traffic on its original process while
draining it. Do not redirect a PUT or DELETE to the other origin. A new
client search can register there with fresh credentials. Clients using
different processes cannot see each other's lobby keys or queues, so avoid
partial cutovers between address families. During recovery, check both
clients' service selection before testing a new search. A successful
automatic switch lasts until the client restarts.

## Building

The included `basaltwater.json` selects an automatic HTTP port, checks
`/health`, and persists reports in the managed service data directory.
See [several instances on one host](#several-instances-on-one-host) before deploying another instance.

Requires Go 1.27.5 or later, including the December 2026 security fixes.

On the standard Basaltwater agent VM, select the Node 26+ release used by the
protocol tooling, install dependencies, and run the complete local gate:

```bash
nvm use
npm ci
./scripts/check.sh
```

The gate validates generated protocol declarations, lint, JavaScript and Go
formatting, Go race tests, `go vet`, and a CGO-disabled build. Use the narrower
commands below while iterating.

```bash
go build -o antistatic-server .
```

For static binary (recommended for production):

```bash
CGO_ENABLED=0 go build -o antistatic-server .
```

## Testing

Run Go tests with concise package summaries and failure details:

```bash
go test -race -p 2 -parallel 2 -timeout 2m ./...
```

The complete gate uses the same limits: two package workers, at most two
parallel tests per package, and a two-minute timeout for each package. For
additional context, add `-count=1 -v -run '^TestName$'` to rerun the failing
test without the result cache. Use `-json` and redirect to ignored
`local-artifacts/tests.json` when retaining events and durations for analysis.

`TestMatchmakingSimulation` replays a few random histories. After changing
matchmaking state, search more of them; a failure names its seed:

```bash
go test -run TestMatchmakingSimulation . -simulation-seeds 1000
```

To use more processor cores, run several of these at once with different
`-simulation-first-seed` values.

`npm run check:deployment -- --stun HOST:PORT URL` checks a running server of your
own from the outside. CI runs it against the container image.

On Windows x64, run the same checks from a full checkout in PowerShell. Use a
shell with Clang and the Windows SDK available for the race tests.

```powershell
npm.cmd ci
npm.cmd run check
$env:CC = 'clang'
$env:CGO_ENABLED = '1'
go test -race -p 2 -parallel 2 -timeout 2m ./...
go vet -p 2 ./...
$env:CGO_ENABLED = '0'
go build -p 2 ./...
```

## License

[Apache License 2.0](LICENSE). The binary also includes code under the licenses
in [THIRD_PARTY_NOTICES.txt](THIRD_PARTY_NOTICES.txt);
`antistatic-server -licenses` prints them all.
