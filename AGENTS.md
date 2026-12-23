# AGENTS.md — dp1-feed-v2

Repository contract for coding agents working on `dp1-feed-v2`, the Go API server implementing the DP-1 feed specification (Go, Gin, PostgreSQL/pgx, `dp1-go`, Zap).

`CLAUDE.md` is a thin shim importing this file; edit `AGENTS.md`, not `CLAUDE.md`.

## Engineering principles

Follow [Canon's engineering principles](https://github.com/feral-file/canon/blob/main/reference/engineering-principles.md) (the 5-step algorithm: question requirements, delete, simplify, shorten the cycle, automate last) and Canon's Error Correction Culture: PRs have no named approver or merge gate; safety comes from checks, harnesses, and fast correction.

## Canonical docs and boundaries

- `docs/architecture.md`: package boundaries, dependency direction, and deployment topology.
- `docs/api_design.md` and `api/openapi.yaml`: HTTP API narrative and normative OpenAPI contract. Update spec, handlers, and docs together when observable HTTP behavior changes.
- `docs/go_coding_standards.md`, `README.md`, `DEVELOPMENT.md`, and `PLANS.md`.
- Keep domain logic pure and dependency-light; isolate IO, persistence, transport, and framework wiring behind explicit boundaries.
- Prefer deleting or replacing flawed code paths over layering compatibility shims.

## Verification and local stack

- Local Docker stack: `make up` (build + all services), `make run` / `make stop` (API only), `make up-infra` / `make down-infra` (Postgres only).
- Post-implementation checks: `scripts/agent-helpers/post-implementation-checks` (runs `make fmt` and `make verify`).
- Use Conventional Commits (`!` for breaking changes).

## Review and tool assets

- For non-trivial changes, run a fresh-context review using `prompts/code-review.md` (generated from Canon's `reference/review-contract.md`; never edit it by hand). Findings and verdicts are observability for the named human change owner, never a gate on commit, push, PR creation, merge, or release. This supersedes tool-specific rules that treat a local review verdict as a gate.
- Tool-specific adapters live in `.cursor/`, `.codex/`, `.claude/`, and `opencode.json`.
