# Cachew

Cachew (pronounced "cashew") is a tiered, protocol-aware, caching HTTP proxy for software engineering infrastructure. It understands higher-level protocols (Git, Docker, Go modules, etc.) and makes smarter caching decisions than a naive HTTP proxy.

`cachewd --config cachew.hcl` loads HCL configuration. Strategies use `strategy <name> { ... }`,
cache backends use `cache <name> { ... }`, and every configuration requires at least one cache
backend and exactly one `metadata <name> { ... }` block. Global settings such as `log`,
`metrics`, `s3`, and `github-app` remain top-level blocks.

The examples below are configuration fragments. See the [full configuration example](#full-configuration-example)
for a complete file, or run `cachewd --schema` to inspect the schema for your version.

## Custom Home Page

To serve a custom HTML home page at `/`, add the optional top-level `index-file`
and allow the root path in your OPA policy:

```hcl
index-file = "/etc/cachew/index.html"

opa {
  policy = <<EOF
  package cachew.authz

  default allow := false
  allow if startswith(input.remote_addr, "127.0.0.1:")
  allow if count(input.path) == 0
  allow if not input.path[0] in {"api", "admin"}
  EOF
}
```

This is a configuration fragment; keep your existing cache, metadata, and strategy
blocks. If you already have an `opa` block, add the following rule to its existing
`policy` rather than adding another block or replacing your access rules:

```rego
allow if count(input.path) == 0
```

If you use `opa.policy-file`, add the rule to that Rego file instead.

You can also set `CACHEW_INDEX_FILE`. Relative paths resolve from the server's working
directory. The file is read at startup; an unreadable file prevents startup, and changes
require a restart. Only `GET /` and `HEAD /` serve the page, subject to the configured OPA
policy. Other files in the directory are not served. Without this setting, `/` returns 404.

After saving the configuration, restart `cachewd` and open its root URL, for example
`http://127.0.0.1:8080/`.

If the page returns `403 Forbidden`, check that the root-path rule above is included
in the active OPA policy. The root path is represented as an empty array, so rules
that read `input.path[0]` do not grant access to `/`. The built-in default policy
allows the root path, but a custom policy replaces that default.

## Strategies

### Git

Caches Git repositories with two complementary techniques:

1. **Snapshots** — periodic `.tar.zst` archives that restore 4–5x faster than `git clone`.
2. **Pack caching** — passthrough caching of packs from `git-upload-pack` for incremental pulls.

Redirect Git traffic through cachew:

```ini
[url "https://cachew.example.com/git/github.com/"]
  insteadOf = https://github.com/
```

Restore a repository from a snapshot (with automatic delta bundle to reach HEAD):

```sh
cachew git restore https://github.com/org/repo ./repo
```

```hcl
strategy git {
  startup-fetch     = false
  snapshot-interval = "1h"
  repack-interval   = "1h"
}
```

`startup-fetch` defaults to `true`. Set it to `false` to discover existing local mirrors without fetching from upstream
at startup; requests can still refresh them when needed. Configured periodic snapshot and repack jobs remain enabled.
For request-driven updates without startup fetching or periodic jobs, use:

```hcl
strategy git {
  startup-fetch            = false
  snapshot-interval        = "0s"
  mirror-snapshot-interval = "0s"
  repack-interval          = "0s"
}
```

### GitHub Releases

Caches public and private GitHub release assets. Private orgs use a token or GitHub App for authentication.

**URL pattern:** `/github.com/{owner}/{repo}/releases/download/{tag}/{asset}`

```hcl
strategy github-releases {
  token        = "${GITHUB_TOKEN}"
  private-orgs = ["myorg"]
}
```

### Go Modules

Go module proxy (`GOPROXY`-compatible). Private modules are fetched via git clone.

**URL pattern:** `/gomod/...`

```sh
export GOPROXY=http://cachew.example.com/gomod,direct
```

```hcl
strategy gomod {
  proxy         = "https://proxy.golang.org"
  private-paths = ["github.com/myorg/*"]
}
```

### Hermit

Caches [Hermit](https://cashapp.github.io/hermit/) package downloads. GitHub release URLs are automatically routed through the `github-releases` strategy.

**URL pattern:** `/hermit/{host}/{path...}`

```hcl
strategy hermit {}
```

### Artifactory

Caches artifacts from JFrog Artifactory with host-based or path-based routing.

```hcl
strategy artifactory "https://example.jfrog.io" {
  hosts = ["artifacts.cachew.example.com"]
}
```

### Host

Generic reverse-proxy caching for arbitrary HTTP hosts, with optional custom headers.

```hcl
strategy host "https://ghcr.io" {
  aliases = ["docker.example.com"]
  hosts   = ["ghcr-cache.example.com"]
  headers = {
    "Authorization": "Bearer QQ=="
  }
}

strategy host "https://w3.org" {}
```

The default route is path-based (`/ghcr.io/...`). Configure `hosts` when a client
cannot use a path prefix; requests sent to those hostnames use the request path
directly (`https://ghcr-cache.example.com/...`). Both routing modes share cache entries.

Optional `fallback` blocks select trusted mirrors in declaration order. Cachew tries
the next mirror only after a 429, a 5xx response, or a transport error. It never
retries a 404 against a mirror: the primary is authoritative and mirrors can lag.
Cancellation stops retries. Failures after response streaming starts cannot retry.

```hcl
strategy host "https://packages.example.com" {
  fallback "https://mirror.example.com/archive" {
    path-prefix = "/releases"
  }
}
```

This maps `/releases/pkg.tar.gz` to `https://mirror.example.com/archive/pkg.tar.gz`.
`path-prefix` defaults to `/` and matches complete path segments. Unmatched paths
do not use that fallback. Query strings are preserved.

Fallbacks receive the same request headers and are trusted like the primary for
shared cache content. Configure only mirrors that serve byte-identical content.
Successful responses use the primary URL's cache key, regardless of which upstream
served them. Non-200 and incomplete responses are not cached.

### HTTP Proxy

Caching proxy for clients that use absolute-form HTTP requests (e.g. Android `sdkmanager --proxy_host`).

```hcl
strategy proxy {}
```

### NuGet

Caches public NuGet v3 feeds, including package downloads, registration, search,
repository signatures and vulnerability metadata. Absolute resource links in JSON
responses are rewritten to point through cachew.

```hcl
strategy nuget {
  upstream = "https://api.nuget.org/v3/index.json"
  public-url = "https://cachew.example.com/nuget"
  metadata-ttl = "5m"
}
```

`upstream` defaults to nuget.org, and `public-url` defaults to the server's `url`
with `/nuget` appended. Set it to the external HTTPS address when running behind
a reverse proxy. Metadata uses `metadata-ttl`; packages and manifests use the cache
backend's default TTL. The backend's maximum TTL still applies.

Configure the source in `NuGet.Config`:

```xml
<?xml version="1.0" encoding="utf-8"?>
<configuration>
  <packageSources>
    <clear />
    <add key="cachew" value="https://cachew.example.com/nuget/index.json" protocolVersion="3" />
  </packageSources>
</configuration>
```

Then run `dotnet restore`. This strategy supports anonymous, read-only feeds;
client credentials are not forwarded and publish endpoints are omitted from the
service index. The official feed can use HTTPS resources on nuget.org subdomains
and its `nuget.azure.cn` redirect target.
Custom feeds trust their upstream origin; add any other resource or redirect
origins explicitly, for example `resource-origins = ["https://cdn.example.com"]`.
Only trusted resource URLs are rewritten. NuGet v2 feeds are not supported.

### OCI

Read-only pull-through cache for Docker/OCI image registries, with one block per registry. Pushes are rejected.

**URL patterns:** `/oci/{registry}/v2/...`, and `/v2/...` on each of `hosts`.

```hcl
strategy oci "docker.io" {
  upstream = "https://registry-1.docker.io"
  hosts    = ["docker.cachew.example.com"]
  rewrite "^([^/]+)$" { replacement = "library/$1" }
}
```

- Blobs and digest-addressed manifests are checked against their digest and cached until evicted.
- Tag manifests are rechecked with a `HEAD` request once they are older than `tag-ttl` (default `5m`). If the registry is unavailable or rate limiting, the cached copy is served.
- `username` and `password` authenticate to the upstream for all clients. Clients' own credentials are never forwarded. Without them, access is anonymous.
- `blob-chunk-size-mb` (default `32`) and `blob-concurrency` (default `4`) control parallel range requests when filling large blobs.
- Tag lists and referrers are not cached.

containerd can use the path-prefixed form, e.g. in `/etc/containerd/certs.d/docker.io/hosts.toml`:

```toml
server = "https://registry-1.docker.io"

[host."https://cachew.example.com/oci/docker.io/v2"]
  capabilities = ["pull", "resolve"]
  override_path = true
```

Docker and Podman cannot use a path prefix, so they need a hostname from `hosts` that resolves to cachew. Docker's `registry-mirrors` setting only applies to Docker Hub. In `/etc/docker/daemon.json`:

```json
{ "registry-mirrors": ["https://docker.cachew.example.com"] }
```

## Cache Backends

Multiple backends can be configured simultaneously — they are automatically combined into a tiered cache. Cache blocks
are ordered from lowest/nearest to highest/authoritative. Reads check each tier in order and backfill lower tiers on a
hit. Writes go to all tiers in parallel. Replica invalidations evict only non-authoritative tiers; the final cache block
is authoritative. Tiered caches use the metadata backend to track authoritative ETags and invalidate stale lower-tier
copies before falling through to the authoritative tier.

### Memory

In-memory LRU cache.

```hcl
cache memory {
  limit-mb = 1024   # default
  max-ttl  = "1h"   # default
}
```

### Disk

On-disk LRU cache with TTL-based eviction.

```hcl
cache disk {
  limit-mb = 250000
  max-ttl  = "8h"
}
```

### S3

S3-compatible object storage (AWS S3, MinIO, etc.).

```hcl
s3 {
  endpoint = "s3.amazonaws.com"
  region   = "us-east-1"
}

cache s3 {
  bucket = "my-cache-bucket"
}
```

The global `s3` block configures the shared connection. `cache s3` selects the
object bucket and cache options; AWS credentials come from the standard AWS
credential chain.

## Metadata Backends

Configure exactly one metadata backend, separately from the object cache.
For a single instance, use in-memory metadata:

```hcl
metadata memory {}
```

For replicas that need shared metadata, use S3 with the global `s3` connection
settings shown above. The bucket must already exist:

```hcl
metadata s3 {
  bucket = "my-cache-bucket"
  sync-interval = "15s"
}
```

## Request Coalescing

Concurrent requests for the same uncached object share one upstream fetch, and every client streams the response while it downloads. The fetch continues and fills the cache even if every client disconnects.

Error responses are shared only when HTTP caching rules allow reuse, and for at most `error-window`.

```hcl
spool {
  dir          = "${CACHEW_STATE}/spools"  # Response files for backends that cannot be read while writing
  fill-timeout = "30m"                     # 0 disables the limit
  error-window = "5s"                      # 0 shares errors only with requests already waiting
}
```

## Upstream Rate Limits

The `host` and `proxy` strategies can opt into bounded stale responses:

```hcl
strategy host "https://example.com" {
  cache-policy {
    fresh-for      = "10m"
    stale-if-error = "1h"
  }
}
```

The same `cache-policy` block is accepted at the top level as a default for all `host` and `proxy` strategies:

```hcl
cache-policy {
  fresh-for      = "10m"
  stale-if-error = "1h"
}

strategy host "https://example.com" {}
strategy proxy {}
```

A strategy's own `cache-policy` replaces the whole global policy; omitted fields in that block use the built-in defaults,
not the global values. For example, set `stale-if-error = "0s"` locally to disable stale fallback for that strategy.
Other protocol strategies keep their own cache rules. If neither global nor local policy is configured, existing TTL
behavior is unchanged.
Within `fresh-for`, requests use the cache without contacting upstream. After that, a successful GET replaces the cached
copy; network failures, 418, 429 and 5xx may use the old copy for at most `stale-if-error` beyond the fresh period.
During an upstream cooldown, these requests use eligible cached content without contacting the origin. With no eligible
copy, the upstream error (or a local 429 during cooldown) is returned. 401, 403 and 404 do not permit stale fallback.
HEAD can use a retained copy but does not refresh the body. Error fallback never extends the copy's age, and stale
responses carry `Cache-Control: no-store` so downstream caches cannot prolong their use.

Set the backing cache's `max-ttl` to at least `fresh-for + stale-if-error` (70 minutes in this example); backend TTL caps
and eviction can shorten availability. Entries written before enabling the policy are refetched because their age is
unknown. The policy uses administrator-defined freshness and does not implement upstream HTTP cache-control validation.

After an upstream returns 418 or 429, cachewd pauses HTTP requests to that outbound hostname across strategies, schemes, and ports until a cooldown ends. Requests made with a GitHub App installation token, an App JWT, or the static GitHub token cool down separately, because GitHub limits each of those credentials on its own: one installation's 429 does not pause another installation, token minting, or anonymous requests. All other requests share their hostname's cooldown. A redirect to another host drops the credential, so that hop also shares the hostname's cooldown. Each redirect destination is checked independently. Cache hits and other hostnames remain available. Requests that one strategy forwards to another cachew route, such as Hermit's GitHub releases, are exempt; the target route applies the cooldown to the real upstream. OCI blob, manifest, authentication, and pass-through requests use the same shared cooldowns.

Configured fallbacks are tried on the first 418/429 or 5xx and on subsequent cache misses while the primary is cooling. A mirror on another hostname remains available until it returns its own failure; a 404 does not start a cooldown. Network failures and 5xx use a shorter fallback cooldown of at most 10 seconds; 5xx may also supply Retry-After. Canceled requests do not start a network-failure cooldown. Requests to cooling hosts get a local 429 with `Retry-After` and `Cache-Control: no-store`. Cooldowns do not schedule retries.

The cooldown uses the upstream's `Retry-After` (seconds or HTTP date) when it is valid, and `upstream-backoff` otherwise, and never lasts longer than `upstream-backoff-max`. Each cooldown that starts or is extended is logged and counted in `cachew.upstream.cooldowns`; local 429s are counted in `cachew.upstream.cooldown_rejections`. Cooldowns are held in memory per process and apply to clients that use the shared HTTP transport, not subprocess traffic. Other replicas and requests already in flight are unaffected.

```hcl
upstream-header-timeout = "10s" # Response headers only; does not limit body downloads
upstream-backoff = "1m"       # Must be positive
upstream-backoff-max = "15m"  # Raised to upstream-backoff when lower
```

## Authorization (OPA)

Cachew uses [Open Policy Agent](https://www.openpolicyagent.org/) for request authorization. The default policy allows all requests from localhost and restricts remote access to non-admin paths (`/api/*`, `/admin/*`).

Policies must be in `package cachew.authz` and define an `allow` rule. If `allow` is true the request proceeds; otherwise it is rejected with 403.

```hcl
opa {
  policy = <<EOF
    package cachew.authz
    default allow := false
    allow if input.headers["authorization"]
  EOF
}
```

Or reference an external file with optional data:

```hcl
opa {
  policy-file = "./policy.rego"
  data-file   = "./opa-data.json"
}
```

**Input fields:** `input.method`, `input.path` (string array), `input.headers`, `input.remote_addr` (includes port — use `startswith` to match by IP).

### Testing policies

The `test` field holds a Rego test module that is run against the policy when `cachewd` starts. Any rule prefixed with `test_` is executed; if a test fails, `cachewd` exits.

```hcl
opa {
  policy = <<EOF
    package cachew.authz
    default allow := false
    allow if input.method == "POST"
  EOF
  test = <<EOF
    package cachew.authz_test
    import data.cachew.authz

    test_post_allowed if authz.allow with input as {"method": "POST"}
    test_get_denied if not authz.allow with input as {"method": "GET"}
  EOF
}
```

## GitHub App Authentication

For private Git repositories and GitHub release assets, configure a GitHub App:

```hcl
github-app {
  app-id           = "12345"
  private-key-path = "./github-app.pem"
  fallback-org     = "myorg"
}
```

Each App lists its installations via `GET /app/installations` at startup and every five minutes. Orgs matching no
installation (case-insensitively) use the optional `fallback-org` token without further API calls.
The old `installations` map is deprecated and no longer used for discovery.

## CLI

### Server (`cachewd`)

```sh
cachewd --config cachew.hcl
cachewd --schema  # print config schema
```

### Client (`cachew`)

```sh
# Object operations
cachew get <namespace> <key> [-o file]
cachew put <namespace> <key> [file] [--ttl 1h]
cachew stat <namespace> <key>
cachew delete <namespace> <key>
cachew namespaces

# Directory snapshots
cachew save <namespace> <directory> [paths...] (--key <key> | -H <glob>) [--ttl 1h] [--exclude pattern]
cachew restore <namespace> <directory> (--key <key> | -H <glob>)  # exit 0 hit, 2 miss, 1 error

# Git
cachew git restore <repo-url> <directory> [--no-bundle]
```

**Global flags:** `--url` (`CACHEW_URL`), `--authorization` (`CACHEW_AUTHORIZATION`), `--platform` (prefix keys with `os-arch`), `--daily`/`--hourly` (prefix keys with date).

## Observability

```hcl
log {
  level = "info"  # debug, info, warn, error
}

metrics {
  service-name = "cachew"
}
```

Admin endpoints: `/_liveness`, `/_readiness`, `PUT /admin/log/level`, `/admin/pprof/`.

GitHub App installations are checked at startup and every minute via `/rate_limit`.
The poller includes every listed installation and the configured fallback organization.

| Metric | Type | Labels |
| --- | --- | --- |
| `github.ratelimit_remaining` | Gauge | `app`, `installation_id`, `owner`, `resource` |
| `github.ratelimit_limit` | Gauge | `app`, `installation_id`, `owner`, `resource` |
| `github.ratelimit_used` | Gauge | `app`, `installation_id`, `owner`, `resource` |
| `github.api_calls` | Counter | `owner`, `operation` |

`app` is the configured App ID. `owner` identifies the installation actually used,
including fallback credentials. Installation listing uses `owner=unknown` because
it authenticates as the App rather than an installation. API calls for release
metadata/assets, installation listing, token creation and quota polling are counted. Responses with less than
10% of their API quota remaining produce a warning. Static release tokens receive
API call counts and warnings, but are not polled for quota gauges.

Quota gauges describe the installation's shared API budget; do not sum them across
replicas. They do not track Git transport or LFS limits. Polling does not consume
the primary API budget, but can count toward GitHub's secondary limits.

### Artifact cache metrics

Generic artifact handlers (host, Artifactory, Hermit, HTTP proxy, NuGet, OCI blobs and manifests, and GitHub release downloads) export:

| OpenTelemetry instrument | Type | Extra labels |
| --- | --- | --- |
| `cachew.origin.requests` | Counter | `status_code`, `error_type` |
| `cachew.origin.request_duration_seconds` | Histogram | `status_code`, `error_type` |
| `cachew.cache.fills` | Counter | `purpose`, `result` |
| `cachew.cache.tier_writes` | Counter | `backend`, `tier`, `purpose`, `result` |

All carry `strategy` and `registry`. Registry values come from configured host/Artifactory targets or fixed strategy labels; dynamic proxy/Hermit hosts use `other`. URLs, paths, cache keys, credentials and caller namespaces are not labels. Prometheus converts dots to underscores and appends `_total` to counters.

The HTTP server metrics of these handlers carry `cachew.cache.result` (`hit`, `miss`, `coalesced` or `error`). Hits also carry `cachew.cache.source`, the backend that served them (`disk`, `s3`, `memory`, `remote`, or `other`), after stale and conditional probes.

Origin metrics count HTTP exchanges that reach an origin through `http.DefaultTransport`, including redirect hops and transport failures. Requests rejected during an upstream 429 cooldown are not counted. `status_code=none` means no HTTP response; `error_type` is `none`, `transport`, `timeout`, or `canceled`. Duration ends at response headers or transport failure. Registry identifies the logical artifact provider, including its redirects, rather than each physical destination. These metrics do not count every low-level connection retry, Git transport, Go-module fetch, GitHub metadata lookup, OCI tag-list or referrer pass-through, or S3 operation. OCI registry ping and token exchanges are counted, because they go to the registry for the artifact. Internal Hermit forwarding to another Cachew route is excluded from origin/fill counts; the receiving handler measures its own work.

Fills record a terminal outcome, rather than treating an origin 200 as successful publication. `purpose` separates `origin`, `backfill` and ranged `heal`. Results distinguish successful completion from creation, write, commit, transfer or read errors, cancellation, and superseded heals. Tier writes report backend outcomes separately: a failed S3 write can coexist with a successful disk write. Early close or canceled backfill is not a successful fill. Client responses continue normally when cache writes fail.

Use `cachew.cache.result` and `cachew.cache.source` to compare local/shared hits and misses, origin requests by status to measure dependency traffic, and fills/tier writes to find failed publication. An origin error percentage must use origin exchanges as its denominator; client response percentages include cache hits. Idle periods have no percentage.

## Full Configuration Example

This example enables public feeds with a disk cache and in-memory metadata.
Set `url` to the address clients use; it also supplies NuGet's default `public-url`.
For private sources, add the credentials described in the sections above.

```hcl
state = "./state"
bind  = "0.0.0.0:8080"
url   = "http://cachew.example.com:8080/"

log {
  level = "info"
}

opa {
  policy = <<EOF
    package cachew.authz
    default allow := false
    allow if startswith(input.remote_addr, "127.0.0.1:")
    allow if count(input.path) == 0
    allow if not input.path[0] in {"api", "admin"}
  EOF
}

metrics {}

git-clone {}

strategy git {
  snapshot-interval = "1h"
  repack-interval   = "1h"
}

strategy github-releases {
  private-orgs = []
}

strategy gomod {
  proxy = "https://proxy.golang.org"
}

strategy hermit {}

strategy host "https://w3.org" {}

strategy proxy {}

strategy nuget {}

strategy oci "docker.io" {
  upstream = "https://registry-1.docker.io"
  hosts = ["docker.cachew.example.com"]
  rewrite "^([^/]+)$" { replacement = "library/$1" }
}

cache disk {
  limit-mb = 250000
  max-ttl  = "8h"
}

metadata memory {}
```
