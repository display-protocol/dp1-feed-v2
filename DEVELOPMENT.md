# Development Guide

Operational and contributor notes for **dp1-feed-v2**. See [README.md](README.md) for quick start and Docker commands, and [api/openapi.yaml](api/openapi.yaml) for the HTTP API contract.

## Database Migrations

Schema changes use [golang-migrate](https://github.com/golang-migrate/migrate) under `db/migrations/`. Migrations run automatically on startup; skip them (e.g. production with a separate migration step) with:

```bash
go run ./cmd/server -config config/config.yaml -skip-migrate
```

Create a new migration pair (`NNNNNN_<name>.up.sql` / `.down.sql`):

```bash
migrate create -ext sql -dir db/migrations -seq add_your_feature
```

`playlists`, `channels`, and the storage-only `playlist_groups` table maintain `updated_at` via PostgreSQL triggers — do not set it in `UPDATE` statements.

## Configuration & Outbound Webhooks

Configuration loads from `config/config.yaml` (all options in `internal/config/config.go`; Docker defaults in `config/.env.example`) and can be overridden with `DP1_FEED_`-prefixed env vars using underscores for nesting (e.g. `DP1_FEED_SERVER_PORT=9000`).

### P-256 Webhook Wire Contract

The feed uses one P-256 private key for all configured notification clients. Keep the private scalar in the environment and only destinations in the client list:

```bash
export DP1_FEED_WEBHOOK_PRIVATE_KEY_HEX="$(openssl rand -hex 32)"
export DP1_FEED_PUBLIC_BASE_URL="https://feed.example"
export DP1_FEED_NOTIFICATION_CLIENTS='[{"name":"art-catalog","url":"https://catalog.example/webhooks/v1/channels"}]'
```

- **`DP1_FEED_PUBLIC_BASE_URL`:** required when clients are enabled — must be the externally reachable feed origin consumers use to fetch `/api/v1/channels/{id}`. Startup rejects localhost, loopback, and unspecified bind addresses (including scoped IPv6 forms), and requires a hostname with no credentials, query, or fragment.
- **Endpoint rules:** notification URLs must use HTTP(S) with a hostname and no credentials, queries, or fragments; redirects fail delivery instead of being followed.
- **Signing & headers:** signs `Webhook-Id + "." + Webhook-Timestamp + "." + exact_body` with P-256/SHA-256 and emits `channel.added`, `channel.updated`, or `channel.deleted` (`channel.updated` also fires on playlist replace/delete once per listing channel, delivered eight at a time within the route deadline — paced, not capped). Startup logs the derived public key as `p256:<base64url-uncompressed-SEC1-key>` for consumer allowlists; requests send it in `Webhook-Public-Key` and the 64-byte `R || S` signature in `Webhook-Signature: p256=<base64url-signature>`.
- **Delivery:** calls run concurrently under one aggregate notification timeout after DB commit, detached from caller cancellation so post-commit disconnects do not suppress events. Delivery is best-effort (failures are logged; the committed mutation succeeds).

### Route Deadline & Timeout Budget

Notified channel routes set one end-to-end deadline at request entry shared across playlist resolution, final persistence, and notification delivery. Once final persistence begins, it detaches from caller cancellation while retaining the deadline (canceling earlier aborts before mutation).

When notification clients are enabled, startup enforces:

```text
server.write_timeout > playlist.fetch_timeout + notifications.timeout + server.response_write_reserve
```

`server.response_write_reserve` is excluded from the route deadline so response writes finish before the HTTP write timeout. `playlist.fetch_timeout` is per remote request; because resolution fetches eight playlists concurrently, mutations with more than eight remote playlists can span multiple batches and need a larger `server.write_timeout`.

## Docker Compose Configuration

PostgreSQL 18 stores its active cluster below `/var/lib/postgresql/18/docker`, so Compose mounts `pgdata` at `/var/lib/postgresql`. The guarded entrypoint refuses to initialize a new cluster if it detects legacy `/var/lib/postgresql/data` files outside active `PGDATA`, preventing an existing feed from starting empty.

Before updating a Compose deployment with an existing `pgdata` volume:

1. Keep the old deployment running and dump it: `docker compose exec -T postgres pg_dumpall -U postgres > dp1-feed-backup.sql`.
2. Verify both `test -s dp1-feed-backup.sql` and `grep -q "PostgreSQL database cluster dump" dp1-feed-backup.sql`. Run `docker compose down` and find the legacy volume via `docker volume ls --filter name=pgdata`.
3. Only after verifying the backup, run `docker volume rm <legacy-volume>`, then `docker compose up -d --wait postgres` to initialize PostgreSQL 18.
4. Restore with `docker compose exec -T postgres psql -U postgres -d postgres < dp1-feed-backup.sql` and verify data before starting the API.

For disposable local data, `make clean && make up` recreates the volume directly. Compose reads `config/.env` (copy from `config/.env.example`).
