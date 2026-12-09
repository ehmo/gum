---
title: gum v2.4.0 release notes
date: 2026-12-09
status: release
---

# gum v2.4.0

Search Console adds generative AI performance data (`scope: "generativeAi"`,
`webMultimodal`) and platform properties (`sc-creator-profile:`,
`platformProperty`), backed by RFC 6570 path escaping and a repo-wide bug,
security, and performance cleanup.

## Highlights

- `searchconsole.searchanalytics.query` now supports the December 2026 Search
  Console API parameters: `scope` (`overall` or `generativeAi`),
  `type: "webMultimodal"`, and `dimensions` including `hour` and
  `brandedClassification`.
- `searchconsole.sites.list`, `searchconsole.sites.get`, and
  `searchconsole.searchanalytics.query` support verified platform properties
  (`sc-creator-profile:...` for YouTube, Instagram, TikTok, and X) and surface
  `platformProperty` (`platform`, `handle`). Path parameters now percent-encode
  colons and slashes per RFC 6570 so `sc-creator-profile:...`, `sc-domain:...`,
  and URL-prefix properties route reliably.
- The [Search Console guide](search-console.md) and
  [Search Console service reference](services/searchconsole.md) document
  generative AI queries, platform properties, and new dimensions with runnable
  examples.
- A repository-wide code audit fixed security, concurrency, schema, and
  performance issues across dispatch, adapters, auth, cache, MCP, CLI, output
  shaping, plugins, and sandboxed code execution.

## Install

```bash
curl -fsSL https://raw.githubusercontent.com/ehmo/gum/main/install.sh | GUM_VERSION=v2.4.0 bash
gum --version
gum doctor
```

## Upgrade notes

No credential or configuration migration is required. Existing Search Console
queries continue working unchanged with default `scope: "overall"`. Note that
`scope: "generativeAi"` data starts May 18, 2026, applies to `web`,
`webMultimodal`, and `discover`, and omits `position` and `query` breakdowns.
Adding or deleting platform properties (`sc-creator-profile:...`) via
`searchconsole.sites.add` or `searchconsole.sites.delete` is not supported by
the Search Console API.

## Added

- `scope` (`overall`, `generativeAi`), `type: "webMultimodal"`, and
  `hour`/`brandedClassification` dimensions on
  `searchconsole.searchanalytics.query`.
- Platform property (`sc-creator-profile:...`, `platformProperty`) guidance,
  request schema descriptions, and end-to-end tests across Search Console
  operations.
- `SQLiteWALCache.DeleteWhere` and `ForEachPayload` so `gum cache clear` and
  `gum cache stats` work after migrating to `http-wal.db`.

## Changed

- `TypedRestSDK` encodes simple path parameters per RFC 6570 §3.2.1 (escaping
  `:` as `%3A` and `/` as `%2F`) and joins query parameters with `&` when a
  bound path already carries a query string.
- `CompositeResolver` caches BYO OAuth resolvers per `(profile, client)` with
  mutex-guarded access-token reuse, and `ServiceAccountResolver` caches minted
  tokens per scope set to eliminate redundant OS keychain and OAuth refresh
  round-trips.
- `BBoltCache` sweeps and `ClearHTTP` decode metadata-only structs instead of
  base64-decoding cached payloads on every write; `BM25.Search` precomputes
  query IDF once per search; `jcs.utf16Less` avoids per-comparison slice
  allocations; MCP `Server.findOp` uses an O(1) map; static tokenizer, skills,
  and help manifests are memoized.
- `gum code` enables lazy profile scope loading so scripts calling scoped
  Google APIs succeed while local-only scripts skip keychain reads.

## Fixed

- **Request JSON Schemas**: Array-typed fields with enums (such as
  `searchconsole.searchanalytics.query` `dimensions`) now emit `enum` inside
  `items` per JSON Schema 2020-12 instead of at the array top level;
  `sheets.spreadsheets.get` `ranges` now declares `items.type: "string"`.
- **Security & sandboxing**:
  - Blocked `<external_data>` prompt-injection fence bypasses on bookended
    payloads containing interior fence tags.
  - Stripped credentials on HTTPS-to-HTTP downgrades and cross-host redirects
    in both `TypedRestSDK` (`Authorization`, `X-Goog-Api-Key`, `?key=`,
    `X-Goog-User-Project`) and `googleads` (`developer-token`,
    `login-customer-id`, `Authorization`).
  - Enforced a 10-redirect limit and redirect scheme validation in Risor
    `gum_http_get`, and failed closed in `egressDialControl` for zoned IPv6,
    CGNAT (`100.64.0.0/10`), multicast, reserved ranges, and unparseable hosts.
  - Routed `gum plugin run` through the registry supervisor so quarantined
    plugins cannot bypass quarantine; re-checked shell interpreters after
    `EvalSymlinks` in `VerifyExecutableBinding`; propagated symlink/rel errors
    in `pluginenv` sandbox write-root checks.
- **Concurrency & runtime**:
  - Guarded async `auditlog.Writer` `Append`/`Close` against
    send-on-closed-channel panics, honored `WithDrainTimeout(0)`, fixed >1 KiB
    timestamp reads, and fixed numeric collision-archive ordering.
  - Synchronized `plugins.Plugin` `Stop`/`CallTool`, made confirmation replay
    marker writes atomic via temp file + `os.Link`, fixed `TypedRestSDK`
    masking terminal errors after 5xx retries, fixed `httputil.limitedBody`
    rejecting exact-cap reads, and fixed LRO `HTTPFetcher`/`Poller` lazy-field
    races.
- **MCP, CLI & output**:
  - Fixed MCP scope elicitation failing on the first call of a roots-capable
    session, disabled `$PWD` profile walking on rootless MCP sessions, resolved
    MCP `inherits` profiles against built-ins in one pass, and fixed
    `gum.audit_recent_writes` prompt instructions.
  - Made `<field>_truncated: true` deterministic in `output/profile`, added
    `"rows"` to `toon.RecordArrayKey`, sanitized ASCII table control characters,
    fixed `gum_parallel` `variant_id`/`CallerRisor` forwarding, honored
    `gain.enabled=false` and `history:since:<ts>` in `gum gain`, checked
    `audit.broken` in `gum cache stats`, and hardened `install.sh` against
    unauthenticated `gh` and `charmbracelet/gum` PATH conflicts.

## Security

No credential storage change or new OAuth client is included. Release builds
continue using Go 1.26.11 and BYO OAuth (`gum auth use-oauth-client`).
`go.opentelemetry.io/otel`, `go.opentelemetry.io/otel/trace`, and
`go.opentelemetry.io/otel/metric` move to `v1.47.0` (clearing
[GO-2026-6974](https://pkg.go.dev/vuln/GO-2026-6974) and
[GO-2026-6975](https://pkg.go.dev/vuln/GO-2026-6975)), and
`github.com/gorilla/websocket` moves to
`v1.5.4-0.20240701034025-d67f41855da4` (clearing
[GO-2026-6278](https://pkg.go.dev/vuln/GO-2026-6278)). All security fixes above
are covered by automated regression tests and pass the release `govulncheck`
gate.

## Known limitations

Google product access requirements still apply after OAuth. Check the
[Search Console setup](auth-guides/search-console.md) for property verification
requirements; Search Console generative AI history begins May 18, 2026, and
platform property creation/deletion remains unavailable in Google's API.

## Token savings

Measured with this release's local build using fixture replay:

```bash
gum gain --fixture-replay --format=toon
gum gain --fixture-replay --format=json
```

| Default format | Total calls | Total tokens in | Total tokens saved | Aggregate savings |
| --- | ---: | ---: | ---: | ---: |
| `toon` | 10 | 3,922 | 210 | 5.35% |
| `json` | 10 | 3,922 | -12 | 0.31% overhead |

These are deterministic fixture measurements, not live API traffic.

## Reproducibility

Use the release workflow's Go toolchain version and a clean checkout:

```bash
git checkout v2.4.0
cd apps/gum
CGO_ENABLED=0 go build -trimpath -ldflags='-s -w -X main.version=2.4.0' -o gum ./cmd/gum
shasum -a 256 gum
```

Compare the executable hash with the matching platform entry in
`release-binaries.sha256`. The GitHub release body records the completed
publication and artifact checks.
