# Architecture

DP-1 Feed is an HTTP service that validates, signs (Ed25519), and stores DP-1 playlists and channels. It runs as a single process: Go, Gin, PostgreSQL—no message queues.

**Design philosophy:** simplicity first—one process, synchronous request handling, and a small set of packages with clear roles.

```text
Client → HTTP → dp1-feed-v2 → PostgreSQL
              (validate + sign)
```

---

## Target package layout

| Area | Packages | Role |
| ---- | -------- | ---- |
| **Entry + config** | `cmd/server`, `internal/config` | Process bootstrap, configuration (defaults → YAML → env). |
| **Transport** | `internal/httpserver` | Gin server: routes, middleware, DTOs, HTTP errors, pagination helpers. |
| **Application / orchestration** | `internal/executor` | Use cases: validate, sign, coordinate store and ingest of referenced playlists. |
| **DP-1 protocol adapter** | `internal/dp1svc` | Wraps [dp1-go](https://github.com/display-protocol/dp1-go): schema validation and v1.1+ multisig signing. |
| **Ingress for remote refs** | `internal/fetcher` | HTTP fetch for playlist URIs when resolving channel membership. |
| **Outbound notifications** | `internal/notification` | Transport-neutral client contract, P-256 signed webhook delivery, and best-effort multi-client dispatch for channel lifecycle events. |
| **Persistence** | `internal/store`, `internal/store/pg` | Store interface, PostgreSQL implementation, migrations, pagination types. |
| **Shared shapes** | `internal/models` | Request/response models shared by HTTP and executor. |
| **Cross-cutting** | `internal/logger` | Zap logger construction, stdout output, and optional Cloudflare Pipeline Stream delivery. |
| **Tests** | `internal/mocks`, `internal/store/pg/pgtest` | Generated mocks and Postgres test helpers. |
| **Small utilities** | `internal/utils` | Shared non-domain helpers (e.g. JSON). |

---

## Domain / service / store / transport boundaries

- **Transport (`internal/httpserver`):** HTTP only—parse bodies, auth for mutating methods, call the executor, map errors to API responses, JSON encode. No DP-1 signing or schema logic here.
- **Application (`internal/executor`):** Owns feed workflows: create/replace/update/delete documents, list and index reads, transactional ingest when channels reference playlists (local resolution vs fetch). Depends on `dp1svc`, `store`, `fetcher`, and `models`; it does not speak HTTP.
- **Domain / protocol (`internal/dp1svc` + dp1-go):** Validation against embedded JSON Schema and signing canonical payloads (JCS, SHA-256 digest, Ed25519). The executor treats `dp1svc.ValidatorSigner` as the boundary to the spec.
- **Store (`internal/store`):** Persistence and queries—IDs, slugs, JSONB bodies, membership tables, playlist-item index, cursor pagination. The store does not validate DP-1 or sign. The playlist-item index is keyed by `(playlist_id, position)` (000014): DP-1 item ids are optional and may repeat.
- **Documents vs. models:** a document's shape is DP-1's, judged by dp1-go. `internal/models` holds only what the feed reads from it, bound by exact member name (`utils.UnmarshalExact`); it is never a model of the document.

---

## Dependency direction rules

- **Allowed:** `httpserver` → `executor` → (`dp1svc`, `store`, `fetcher`) → (`models`, `config` as needed). `executor` must not import `httpserver`.
- **Store** implements interfaces consumed by `executor`; it must not import `executor` or `httpserver`.
- **`dp1svc`** depends on dp1-go and crypto only—not on `store` or HTTP.
- **Avoid cycles:** shared DTOs live in `internal/models` (or `internal/store` for pagination/sort types) rather than importing “up” the stack.

---

## Background job and transaction ownership

- **Application background jobs:** none by design. Every feed operation completes in the request path; there are no domain workers or queues. The logger owns one bounded in-memory delivery goroutine when Cloudflare streaming is enabled; it flushes at process shutdown and has no durable retry semantics.
- **Channel notifications:** every mutating route establishes one application deadline at request entry, before authentication and body parsing. The deadline is `server.write_timeout - server.response_write_reserve`; resolution, final persistence, and post-commit notification share its remaining budget, leaving the reserve for response encoding and socket writes. After a channel create, replace, or delete commits, the executor sends the canonical channel URL to configured clients in the same request path. After a **playlist replace or delete** commits, it sends `channel.updated` for **every channel that lists that playlist**. A replace that would store what is already stored never reaches the store and so sends nothing: the executor compares the co-signed document with the stored one by identity — equal signing digest, equal signature entries ignoring `ts` — and, for a channel, the freshly resolved members with the stored membership read at the authorized generation (`internal/executor/unchanged.go`); on a match it returns the stored record with no write, no generation or `ETag` movement and no event. This is what keeps a publisher that re-submits its catalog on a timer from making every consumer re-fetch it. Operational caveat: the comparison includes the feed's own signature entry, so rotating the feed signing key makes the next `PUT` of every document a real write — expect one wave of `channel.updated` as publishers re-submit, after which re-submissions are quiet again. The executor asks the store for those channels only when it can act on the answer — extensions enabled and a notification client configured — so a deployment that delivers nothing pays nothing for recipient discovery. When asked, the store reports them with a best-effort read that never fails the write and never spends its budget — one the store cannot finish just notifies nobody: after the replace commits, on its own connection; for a delete, on its own connection *concurrently* with the write transaction: the delete begins its transaction as on main, then takes a spare connection for the read — waiting at most a small fixed bound (`listingReadBound`), so a busy or single-connection pool means capture is skipped, never that the delete waits for a second connection it does not need — and only then takes the playlist's advisory lock (so it never waits on the pool while holding the lock, which the transactions blocked on that lock would hold up); the query is issued once the lock is held (so no ingest that listed the playlist can be missed), and the delete waits only for the read to *start* — a round trip or two on that connection, independent of how many channels list the playlist, and again under the same bound — so the read's snapshot predates the cascade and keeps seeing the rows it removes; the listing is collected after commit, and the delete transaction itself is the same conditional delete every document uses. Delivery is eight at a time under the same deadline; channels not reached before it expires are not notified (best-effort, and the count of listing channels is unbounded because channel creation is open, so the deadline rather than a cap bounds the work). With extensions disabled, playlist writes neither notify nor require a deadline. Slug-targeted mutations resolve once and write by UUID so the committed row and notification identity cannot diverge if a slug is concurrently reused. Final persistence becomes mutation-owned once it begins: it preserves request values and the route deadline while ignoring later client cancellation. A request canceled before that boundary does not start persistence. Post-commit delivery preserves the same deadline while detaching cancellation, and notification fan-out applies its shorter aggregate timeout. Playlist fetch timeout remains per remote request; resolution runs eight fetches concurrently and may span multiple batches. Configuration enforces a minimum write budget for one fetch, notification delivery, and the response reserve, while operators must increase it for larger expected batches. Webhook endpoints are credential-free, query-free HTTP(S) URLs with a hostname, redirects are refused, and authentication comes only from the event signature. Public channel URLs also require a hostname and must not use loopback or unspecified bind addresses, including scoped IPv6 forms, when notification clients are enabled. Delivery is best-effort: failures are logged and do not change the successful mutation response. This avoids duplicate create retries caused by returning an error after commit. Guaranteed retry across process failure or the route deadline would require a durable outbox and an explicit background-job owner.
- **Transactions:** multi-step writes (e.g. channel create with resolved playlists and membership) are owned by **`internal/executor`**, which uses the store’s transactional APIs so ingest + persist commit or roll back together. The HTTP layer does not start or manage database transactions.

---

## Observability expectations

- **Logging:** Zap (`internal/logger`) always writes locally to stdout. When a Cloudflare Pipeline Stream URL and producer API key are configured, the same accepted entries are also converted to the immutable `service_logs_stream` schema and sent as bounded asynchronous JSON batches. Required remote dimensions are RFC 3339 timestamp, normalized level, stable service, environment, and message. Recognized tracing fields occupy their schema columns; other Zap fields stay under `structured`; `zap.Error` and direct panic/fatal entries are encoded under `exception`. The memory-only remote path caps queued records at 1,024 and 8 MiB total, rejects any record that cannot fit the 4 MiB batch bound before enqueue, and keeps at most one 4 MiB batch plus one in-flight request outside the queue. Delivery failure, queue overflow, or process crash can lose the remote copy but never suppress stdout. Graceful HTTP shutdown finishes draining handlers before logger shutdown gives every accepted default-sized batch one request-timeout window, plus scheduling margin (105 seconds total, conservatively covering combined count/byte fragmentation). Deployments should allow at least 120 seconds for the 15-second HTTP drain followed by this logger drain. No redaction is performed at this internal-service boundary.
- **Errors:** HTTP mapping lives in `internal/httpserver/errors.go`; executor returns domain/store errors that handlers translate.
- **Metrics / tracing:** not prescribed in-repo beyond what Gin and the process expose; add deliberately if operational requirements grow.

---

## Persistence strategy

- **Engine:** PostgreSQL via `pgx`.
- **Documents:** JSONB columns for playlist and channel bodies (flexible schema-aligned storage with validated write path).
- **Relationships:** junction tables (e.g. channel membership); appropriate indexes for id, slug, and key pagination patterns.
- **Migrations:** `golang-migrate` (SQL under `db/migrations/`). `updated_at` on the document tables is trigger-maintained and strictly increasing per row (000008); it is the generation token for conditional replace/delete and for membership-ordered list cursors. The `curator` / `publisher` list filters query `body` directly through expression indexes (000009); each index expression must stay textually identical to its predicate in `internal/store/pg/store.go`, which `TestIntegration_Migration000009_attributionFilterIndexes` pins. `playlists.signed_curators` (000012) records the curator keys that have signed a playlist, because a replace stores only the latest submission's signatures and a signed owner can never be removed; only the by-id/slug read loads it and only a replace writes it.
- **Playlist visibility:** directories (the unfiltered and curator-filtered playlist lists, the unscoped item list, the item reverse lookup) and slug resolution apply one predicate over the stored `body`, `listedPlaylistSQL` in `internal/store/pg/store.go`: listed only when `visibility` is absent or exactly `public`. No column or index backs it and no write path maintains it, so a replace changes the listing in the same commit. Lookups by UUID and container membership reads do not apply it. See `docs/api_design.md`, Playlist visibility.
- **Timekeeping:** `updated_at` maintained with database triggers where applicable.

Core tables (conceptually): `playlists`, `channels`, `channel_members`, indexed playlist items, `profiles` (legacy, read-only) and `profiles_by_id`—see migrations for the authoritative schema.

- **Profiles** (`profiles_by_id`, 000011; `profiles`, 000010, is the legacy read-only table): one row per (`entity.id` lower-cased, signer kid), so signers never overwrite each other. The body is **`BYTEA`** rather than `jsonb` — nothing reads into a profile, and storing the received bytes keeps GET byte-identical to what the signer produced. The feed never co-signs a profile. Writes are conditional on `updated_at` like the document tables; the version order itself (strictly newer `updated` per signer) is the executor's (`internal/executor/profile.go`), checked against the profile's `updated` read from the stored bytes, not from a column. The self-signed signers per id are capped (`profiles.max_signers_per_id`; the count and insert are serialized per id by an advisory lock). Migration 000011 backfills from `profiles` by each body's `entity.id`; the old table is never modified and still serves `GET /api/v1/profiles/{did}`. `GET /api/v1/profiles?key=` reads the subject-trust rows of one signer kid (partial index, 000013). No tombstones, no DELETE.

### Retired playlist-group tables (storage only)

DP-1 removed the beta Playlist-Group (Exhibition) object on 2026-07-31; Channels supersede it, and this feed no longer serves, reads or writes playlist-groups. The schema is deliberately left as it was: `playlist_groups` and `playlist_group_members` (with their triggers, indexes — including the 000009 `curator` hash index — and the 000005 membership cascade) stay in place, kept purely for storage. There is **no** migration dropping them and **no** code that deletes or rewrites their rows.

Why: self-hosted deployments run migrations on startup (`cmd/server`, unless `-skip-migrate`), and their tables may hold group rows an operator wants to keep or export. A drop migration would destroy that data on the next restart of an upgraded binary, with no chance to object. Leaving the tables costs nothing at runtime — no query touches them — and an operator who wants them gone can drop them deliberately.

Consequences that still hold at the database level: deleting a playlist still cascades its rows out of `playlist_group_members` (000005), and tombstones recorded for deleted groups (`deleted_documents.resource_type = 'playlist_groups'`) remain. Neither is observable through the API.

---

## Request flow (illustrative)

### Create playlist

```text
POST /api/v1/playlists
  → http.MaxBytesHandler (on the http.Server, ahead of gin): body capped at server.max_request_bytes, 413 beyond it
  → RequireSignatures: body must carry a non-empty signatures[]
  → Parse JSON into models
  → Executor: verify signatures + owner-role authority → feed co-sign (dp1svc) → validate → store
  → Return signed playlist JSON
```

### Read playlist

```text
GET /api/v1/playlists/:id
  → Store load by id, or by slug among listed playlists only (visibility)
  → Return JSONB body (signatures included)
```

---

## Authentication

- **Writes:** signatures only — there is no API key. `RequireSignatures` rejects any POST/PUT/DELETE whose body lacks a `signatures[]` array; the executor verifies authenticity and ownership (create open; replace/delete owner-bound; a playlist's owners may be added on replace; a declared curator that never signed may be removed, one that has signed may not; channels are single-owner). DELETE carries a signed delete-intent body.
- **Reads:** public unless restricted by deployment.
- **Cryptographic signatures:** Ed25519 (v1.1+ multisig) via `dp1svc`; documents carry curator/publisher and feed-operator proof, not end-user OAuth.

Ownership is derived from each document itself — its declared `curators`/`publisher` keys when present, else the signers carrying the owner role (`curator` for playlists, `publisher` for channels) — and an authorizing signature must come from an owner key *and* carry that role. The rules live in `internal/executor/ownership.go`. There is no global key allowlist for playlists and channels: since anyone can create (and thereby own) a resource, production may front the service with a gateway or reverse proxy to restrict who may create. See `docs/api_design.md` for the full authorization posture.

Profiles (`PUT /api/v1/profiles/{id}`) are authorized differently, by `kid` against the profile's own `entity.key`: a Profile signed by that key may always be written, and a publisher only when its DID is in `profiles.trusted_publishers` — the one operator-configured signer allowlist in the feed. Rules in `internal/executor/profile.go`, built on dp1-go `profile.Accept`; see `docs/api_design.md` → Profiles.

---

## Technology stack

- Go, Gin, PostgreSQL, pgx, dp1-go, Zap, and optional Cloudflare Pipeline Stream log delivery.

---

## Deployment (summary)

### Development

```bash
go run ./cmd/server -config config/config.yaml
```

### Docker

```bash
cp config/.env.example config/.env  # customize if needed
make up       # build + start all services (detached)
make log      # API logs
make down     # stop all services
make clean    # teardown volumes/networks + bin/
```

API only after a prior `make up` build: `make run` / `make stop`. Infra only: `make up-infra` / `make down-infra`. Equivalent: `docker compose up -d --build`.

### Production binary

```bash
CGO_ENABLED=0 go build -o dp1-feed ./cmd/server
# Set DP1_FEED_* environment variables as needed
./dp1-feed -config /path/to/config.yaml
```

Configuration load order: defaults → YAML → environment variables. For Docker, env from `config/.env` is typical.

---

## Intentionally out of scope

- OAuth/JWT and any global signer allowlist (front with a proxy if you must restrict who may create).
- Built-in rate limiting (use edge proxy if required).
- Async pipelines and message queues.
- Splitting into multiple services for this codebase’s default deployment model.

---

## Further reading

- [DP-1 Specification](https://github.com/display-protocol/dp1)
- [OpenAPI Spec](../api/openapi.yaml)
- [DEVELOPMENT.md](../DEVELOPMENT.md)

---

## Contributing

See [DEVELOPMENT.md](../DEVELOPMENT.md). Prefer small, clear changes over clever abstractions.
