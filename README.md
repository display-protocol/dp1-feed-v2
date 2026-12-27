# DP-1 Feed

[![Lint](https://github.com/display-protocol/dp1-feed-v2/actions/workflows/lint.yaml/badge.svg)](https://github.com/display-protocol/dp1-feed-v2/actions/workflows/lint.yaml)
[![Unit tests](https://github.com/display-protocol/dp1-feed-v2/actions/workflows/test.yaml/badge.svg)](https://github.com/display-protocol/dp1-feed-v2/actions/workflows/test.yaml)
[![Codecov](https://codecov.io/gh/display-protocol/dp1-feed-v2/graph/badge.svg)](https://codecov.io/gh/display-protocol/dp1-feed-v2)

> A spec-compliant API server for creating, signing, and serving [DP-1](https://github.com/display-protocol/dp1) playlists and channels.

Built with Go, Gin, and PostgreSQL — validates against DP-1 JSON schemas, verifies incoming curator/publisher signatures, signs stored documents with Ed25519, and serves them over REST.

## Quick Start

### Prerequisites

- Go 1.25 or newer
- PostgreSQL 16+ (or Docker Compose)

### Run Locally

1. **Create the database** (or use Docker: `make up`, see [Docker](#docker)):

   ```bash
   createdb dp1_feed
   ```

2. **Configure the server** (no API key — generate an Ed25519 signing key with `openssl rand -hex 32`):

   ```bash
   cp config/config.yaml.example config/config.yaml
   ```

3. **Start the server** (listens on `http://localhost:8787` by default):

   ```bash
   go run ./cmd/server -config config/config.yaml
   ```

4. **Check health and read playlists** (reads are public):

   ```bash
   curl http://localhost:8787/health
   curl http://localhost:8787/api/v1/playlists
   ```

**Writes require a signed document — there is no API key.** A `POST` must include a non-empty `signatures` array with a valid curator/publisher signature (the feed adds its own `ed25519` signature on store); `PUT` and `DELETE` are owner-bound. See **[api/openapi.yaml](api/openapi.yaml)** for the signature and signed delete-intent contract, and `internal/httpserver` integration tests for end-to-end signing examples.

## Signature Algorithms

The feed verifies incoming signatures with these `alg` values (lowercase):

| `alg` | `kid` |
| --- | --- |
| `ed25519` | Ed25519 `did:key` |
| `eip191` | `did:pkh:eip155` |

Every entry in a `signatures` array must verify. A request carrying any other algorithm is refused with `400` and nothing is written, even when other entries are valid. This includes `ecdsa-secp256k1` and `ecdsa-p256`, which the DP-1 spec lists but this feed does not verify. A channel write is refused the same way when it references by URL an unstored playlist carrying such an entry.

Separately, the signature the feed itself adds to a stored document is always `ed25519`.

## Docker

```bash
cp config/.env.example config/.env
# Generate a signing key for production: openssl rand -hex 32
make up          # build + start API and PostgreSQL (detached; equivalent to docker compose up -d --build)
make log         # follow API logs
make down        # stop all services
make clean       # stop, remove volumes/networks, delete bin/
make run         # start API only (existing image; postgres starts via depends_on)
make stop        # stop API only
make up-infra    # PostgreSQL only (for local go run)
make down-infra  # stop PostgreSQL only
```

The API is available at `http://localhost:8787`.

PostgreSQL 18 uses a different volume layout. Compose refuses to initialize an empty PostgreSQL 18 cluster when it detects an existing volume from the former `/var/lib/postgresql/data` mount. Back up and restore persistent local data before updating; see [Docker Compose Configuration](DEVELOPMENT.md#docker-compose-configuration).

## Documentation

- **[api/openapi.yaml](api/openapi.yaml)** — Complete HTTP API specification
- **[DEVELOPMENT.md](DEVELOPMENT.md)** — Migrations, outbound P-256 webhook contract, timeout budgets, and PostgreSQL 18 volume migration

## License

See [LICENSE](LICENSE) for details.
