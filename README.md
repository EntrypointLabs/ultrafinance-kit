# ultrafinance-kit

Shared Go packages that every UltraFinance service builds on.

## About the Project

The routing, vendoring and wallet services share one way to authenticate, log, rate limit, audit and retry. This kit holds that code, so each service gets the same behaviour and fixes land once.

Design notes for each package are in [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md).

Built with Go, Gin, bun, zap, Redis and asynq.

## Features

- **Post-quantum service tokens.** Services sign their calls with ML-DSA-65.
- **Hybrid post-quantum TLS.** Every outbound connection offers ML-KEM key exchange first.
- **Replay-safe writes.** Postgres-backed idempotency stores, namespaced per service.
- **Shared limits that never fail open.** Rate limits and lockouts on Redis, falling back to Postgres.
- **Hash-chained audit trail.** One trail for organizations, apps and the platform.

Each package does one job:

Shared Go code for the UltraFinance services (vendoring, wallet, routing). Design notes for each package are in [docs/IMPLEMENTATION.md](docs/IMPLEMENTATION.md).

| Package | What it is for |
| --- | --- |
| `abuse` | The shield every service puts in front of its routes: lockout after failed sign-ins by address and API key id, strict limits for sensitive routes, and security events written to the platform trail at most once per window. |
| `apidocs` | Serves a service's OpenAPI spec and reference page, with the UltraFinance favicon. |
| `apikey` | Verifies business API keys (hash, expiry, app and key trusted networks and websites, app status, an agent's status, expiry and allowance) and their scopes; lists business websites for CORS. |
| `audit` | Writes the hash-chained audit trail, locking trails in the order organization, app, platform; each event's erasable detail keeps the caller's address, user agent and device id taken from the request. |
| `auth` | Signs service tokens with ML-DSA-65 and verifies staff and service JWTs against each issuer's JWKS. |
| `brand` | The UltraFinance identity v2: the mark, the lockups and the colours as SVG text, and PNG renders of the mark for places that cannot show SVG. `cmd/brandassets <folder>` writes every logo file the sites and the email layout use. |
| `email` | Sends transactional emails through Resend from named templates. |
| `filestore` | Image upload and rehosting, the write-once S3 anchor store (Object Lock COMPLIANCE, SSE-KMS), and the private S3 store for files only the service reads back (encrypted at rest, no public address). |
| `httperror` | The JSON error shape every API answers with. |
| `counter` | Rate limits and failed sign-in counts on the business Redis, answered from the shared `limit_counter` table in Postgres whenever Redis is down; never fails open. |
| `idempotency` | The Postgres stores behind replay-safe writes (`idempotency_record` per app, `idempotency_key` for everything else, with an optional per-caller cap), namespaced per service, with an owner token per claim. Postgres is the source of truth; no Redis in front. |
| `lock` | Postgres advisory locks and leased Postgres/Redis locks so replicas take turns. |
| `logger` | The zap logger with request ids and secret redaction. |
| `marketclass` | Sorts a market into the asset class leverage caps are set for (crypto, stocks, commodities or forex), from the venue's own class name or else its symbol. |
| `middleware` | Request ids, logs, recovery, CORS, gzip over 5 KB, named rate limits and failed sign-in counts shared through Redis, the caller's address, user agent and `X-UF-Device-Id` for the audit trail, idempotency. |
| `notify` | Staff notifications: a `Notice` (critical, warning or info) goes to the Slack channel set for its severity, in the background, deduped per key and window with repeats summed up, never failing the caller. `cmd/watchdog` checks every service and database from outside and posts outages. |
| `outbox` | Queues messages in the same transaction as the change they describe. |
| `postgres` | The bun pool, and migrations run under an advisory lock. |
| `pqtls` | The TLS setting every outbound connection uses (hybrid post-quantum key exchange first), and the startup log of what each upstream agreed. |
| `redis` | The Redis client, typed cache and subscriptions, and `BusinessEnv`, which reads the business Redis from `REDIS_BUSINESS_*` with the old `REDIS_*` names as a warned fallback. |
| `task` | Background jobs on Redis through asynq. |
| `upstream` | HTTP failover across a list of endpoints. |
| `worker` | Background loops with backoff, jitter, panic recovery and a staff alert after repeated failures. |

## Getting Started

### Prerequisites

- Go 1.27.4 or later
- Postgres, for the database tests

### Installation

The repo is private, so tell Go not to use the public proxy for it, then add the kit to a service:

```sh
go env -w GOPRIVATE='github.com/EntrypointLabs/*'
go get github.com/EntrypointLabs/ultrafinance-kit
```

The services check it out beside themselves and point `go.mod` at `../ultrafinance-kit`.

## Usage

Every service that runs more than one replica must give `middleware.RateLimit` and `abuse.New` a `counter.Store` (business Redis first, Postgres as the source of truth); without one each replica counts on its own in memory, which is for tests and local development only. A store that fails refuses the request with 503; nothing fails open. Every service installs `middleware.ClientInfo()` before its routes so audit events carry the caller.

Services embed `notify.Env` in their config (its fields carry `env` tags, like `email.Env`), build the staff notifier with `cfg.Notify.Notifier(<service>, log, notify.WithLocker(lock.NewRedis(<business redis>)))` (or `notify.NewFromEnv` without a config struct) and `Close` it on shutdown. It reads `SLACK_BOT_TOKEN` and `SLACK_CHANNEL_CRITICAL`, `SLACK_CHANNEL_WARNING` and `SLACK_CHANNEL_INFO`; without a token notices are only logged. The Slack app needs the `chat:write` bot scope and must be invited to all three channels.

`cmd/watchdog` runs as its own container (see the stack's `docker-compose.yml`): it polls `WATCHDOG_HTTP_TARGETS` (name=health URL) and `WATCHDOG_TCP_TARGETS` (name=host:port) every `WATCHDOG_INTERVAL` (30s) and posts a target that fails `WATCHDOG_FAIL_AFTER` (3) checks in a row, recovers, answers `degraded`, or fails `WATCHDOG_FLAP_AFTER` (6) checks within `WATCHDOG_FLAP_WINDOW` (15m).

`cmd/authkey` prints a new ML-DSA-65 service signing key: `go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey <service>`.

### Cryptography and Quantum Readiness

**Post-quantum now:**

- `auth` signs service tokens with ML-DSA-65 (FIPS 204) and publishes `AKP` keys. A service issuer accepts only ML-DSA-65.
- The verifier takes the algorithm from the issuer's settings and the key's own `alg`, never from the token alone. It refuses headers with `crit`, `jku`, `jwk`, `x5u`, `x5c` or `b64`. ML-DSA-65 tokens must carry exactly `alg`, `kid` and `typ`.
- User issuers, such as the outside staff sign-in provider, accept ML-DSA-65, EdDSA and ES256 by default. The provider chooses its own keys.
- RS256 is accepted only from a user issuer whose `AllowedAlgs` names it, as the Stytch staff project's does (`auth.Issuer{Name: "stytch.com/<project id>", AllowedAlgs: []string{auth.AlgRS256}, Audience: "<project id>"}`). No other issuer accepts it. `auth.CheckAlgorithms` validates a configured list: only `ML-DSA-65`, `EdDSA`, `ES256` and `RS256` are known, HS* and `none` never. RSA keys under 2048 bits are dropped from a key set.
- A user issuer's `Audience` replaces the guard's audience for that issuer's tokens, because Stytch puts its project id in `aud`. Service issuers always use the guard's audience.
- A token naming an unknown `kid` fetches that issuer's key set again, at most once every 10 seconds, so a provider's key rotation needs no restart.
- `pqtls.Config` offers X25519MLKEM768, SecP256r1MLKEM768 and SecP384r1MLKEM1024 before the classical groups, with TLS 1.2 as the floor. Pinning the list explicitly means a `GODEBUG=tlsmlkem=0` setting cannot quietly turn the hybrid groups off.
- Every client in the kit uses `pqtls`: `auth` JWKS downloads and `auth.Transport`, `upstream`, `email`, `filestore` (S3 and the rehoster), `redis`, `task` and `postgres`.
- New outbound clients must use `pqtls.Client`, `pqtls.Transport` or `pqtls.Config`. Never use `http.DefaultClient` or a bare `tls.Config`.
- Services call `go pqtls.Report(ctx, log, upstreams)` at startup. It logs the agreed group for each https upstream and never fails startup.
- AES-256-GCM, HMAC-SHA-256 and SHA-256 are symmetric or hashes, and stay safe.

**Not post-quantum, and why:**

- Chain keys (secp256k1, Ed25519) are set by the chains.
- Privy's P-256 authorization signatures are set by Privy.
- The staff sign-in provider's tokens (EdDSA and ES256 for the dev issuer, RS256 for Stytch) are set by that provider.
- Public CA certificates have no post-quantum option yet.

**What ops must set:**

- A TLS 1.3 load balancer policy with hybrid ML-KEM.
- For Postgres: `sslmode=verify-full`, and a server on OpenSSL 3.5 or later with `X25519MLKEM768` in `ssl_groups`.
- For Redis: TLS on, and a server on OpenSSL 3.5 or later.

**Watch list:** Ethereum's EIP-8141, Solana's post-quantum target of 2027-03-31, Privy's roadmap, NIST IR 8547 (classical algorithms deprecated after 2030 and disallowed after 2035), EO 14412's deadlines (key exchange by 2030-12-31, signatures by 2031-12-31), and the final IETF JOSE ML-DSA format.

### Tests

```sh
POSTGRES_TEST_DSN='postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable' go test -p 1 ./...
```

## Contributing

This is a private EntrypointLabs repository and does not take outside contributions.

Team members push to `main` only after the checks CI runs pass locally:

```sh
go build ./...
go vet ./...
POSTGRES_TEST_DSN='postgres://postgres:postgres@127.0.0.1:55432/postgres?sslmode=disable' go test -count=1 -p 1 ./...
go run golang.org/x/vuln/cmd/govulncheck@latest ./...
```

A green build on `main` asks the deploy repo to rebuild the services.

## License

Proprietary. Copyright (c) 2026 EntrypointLabs. All rights reserved.

UltraFinance is a commercial product. You may not copy, modify, distribute or reuse this code, in whole or in part, without written permission from EntrypointLabs. See [LICENSE](LICENSE) for the full terms.
