# AGENTS.md — dp1-feed-v2

Repository contract for coding agents working on `dp1-feed-v2`, the Go API server implementing the DP-1 feed specification (Go, Gin, PostgreSQL/pgx, `dp1-go`, Zap).

`CLAUDE.md` is a thin shim importing this file; edit `AGENTS.md`, not `CLAUDE.md`.

## Engineering principles

Follow [Canon's engineering principles](https://github.com/feral-file/canon/blob/main/reference/engineering-principles.md) (the 5-step algorithm: question requirements, delete, simplify, shorten the cycle, automate last) and Canon's Error Correction Culture: PRs have no named approver or merge gate; safety comes from checks, harnesses, and fast correction.

## Canonical docs and boundaries

- `api/openapi.yaml`: normative HTTP API contract. Update spec, handlers, and docs together when observable HTTP behavior changes.
- `README.md` and `DEVELOPMENT.md`: quick start, Docker, configuration, and local development.
- **Package boundaries and dependency direction:** `httpserver` → `executor` → (`dp1svc`, `store`, `fetcher`) → (`models`, `config` as needed). `executor` must not import `httpserver`, `store` must not import `executor` or `httpserver`, `dp1svc` depends on `dp1-go` and crypto only, and HTTP never starts DB transactions. Keep domain logic pure and dependency-light; prefer deleting or replacing flawed code paths over layering compatibility shims.
- **Strict decoding and HTTP contract:** JSON decoding is recursive and strict (`internal/models` is the effective schema for signed submissions, pinned against `dp1-go` by `internal/models/coverage_test.go`). No `PATCH`. Signature `role` is not covered by the signature, so owner-role checks (`internal/executor/ownership.go`) are spec conformance and mistake detection, not a cryptographic boundary.

## Operational and scope invariants

- **Retired `playlist_groups` tables (storage only):** never add a migration dropping `playlist_groups` or `playlist_group_members`, and never read or write them in code. Self-hosted deployments run migrations on startup and may still hold rows operators want to keep or export.
- **Feed signing key rotation:** unchanged-`PUT` detection (`internal/executor/unchanged.go`) compares the feed's own signature entry, so rotating the feed signing key makes the next `PUT` of every document a real write — expect one wave of `channel.updated` notifications as publishers re-submit, after which re-submissions are quiet again.
- **Graceful shutdown budget:** deployments must allow at least 120 seconds (15s HTTP drain followed by 105s Cloudflare logger drain).
- **Intentionally out of scope:** no built-in OAuth/JWT, no global signer allowlist (except `profiles.trusted_publishers` for profile publishers; front with a proxy to restrict who may create), no built-in rate limiting, and no async pipelines or message queues.

## Verification and local stack

- Local Docker stack: `make up` (build + all services), `make run` / `make stop` (API only), `make up-infra` / `make down-infra` (Postgres only).
- Post-implementation checks: `scripts/agent-helpers/post-implementation-checks` (runs `make fmt` and `make verify`).
- Use Conventional Commits (`!` for breaking changes).
