# Implementation notes

Design notes for the kit's packages that the file headers do not carry. Token signing (`auth`) and TLS (`pqtls`) are covered in the README's "Cryptography and quantum readiness" section.

## abuse

A `Shield` is built once per service over shared stores (`counter.Store` in production), so every replica counts together, even while Redis is down. Lockout counts each 401 against the caller's address and, when the token names one, the API key id, and refuses a subject over its limit with 429 and `Retry-After` whether or not the key or account exists. Raw addresses go only into the erasable detail of the security events it writes.

## apikey

A key arrives as a bearer token `<key_id>.<secret>`; a publishable key sends the key id alone. Secrets are stored only as their SHA-256 hash and compared in constant time. The app's and the key's trusted networks and websites must both allow the caller wherever either is set, so a key can only narrow its app. Refusals are `ErrIPNotAllowed` / `ErrOriginNotAllowed`, which `Refusal` maps to 403 `ip_not_allowed` / `origin_not_allowed`. The permission names live here so the issuing service and every checking service agree on the list. An agent key is read with its agent in one query: a paused or retired agent is `ErrAgentInactive`, one past its `expires_at` is `ErrAgentExpired` (401 `agent_expired`), and the key comes back with the agent's daily and per-order limits, maximum leverage, allowed markets and access channel (`AllowsChannel` tells the REST API from MCP).

`Revocations` keeps revocation marks on the business Redis so a service that caches key checks stops trusting a revoked key at once. The issuing service calls `MarkRevoked(keyIDs...)`, a pipelined `SET apikey:revoked:<key_id> 1 EX 300` per key; a checking service calls `Revoked(keyID)`, one `EXISTS`. The name sits outside every service's namespace (built on `Client.Raw()`, as `counter` and `lock` are) so vendoring writes and routing reads the same key. `RevokedTTL` (5 minutes) is far longer than any cached pass (routing's 30 seconds), so a pass cached before a revoke always expires while its key is still marked. Marking again only restarts the mark, so replays are harmless. A plain key was chosen over pub/sub: a reader checks it on each use, so a lost message or a reconnect can never leave a stale pass trusted, and an unreadable Redis is an error the reader must treat as "cannot tell".

## audit

- `Record` must run inside the same transaction as the change it describes, so the change and its entry commit together or not at all.
- Locking the trail's head row means two writers to one trail take turns while other trails are not held up.
- Changing or removing an old entry breaks every hash after it. `Hash` and `DetailDigest` are exported so an independent checker can recompute the chain from stored rows.
- The before/after values and the caller's client may have to be erased one day, so they sit in a separate detail row and the chain covers only their fingerprint: erasing the detail does not break the chain.
- `DetailDigest` rewrites JSON with sorted keys and no spacing and uses the address in its standard form, so it gives the same result from the values being written and from the row the database returns.
- Request id comes from the context; empty text fields are stored as null; events are never updated or deleted.
- It lives in the kit because every service writes the same trails in the shared database and must lock, number and hash identically.
- `Event.OnPlatform` copies an event to the platform trail; a staff change to a tenant is recorded on the tenant's trail and, through it, on the platform trail too.

## brand

The mark is the pinwheel: four blades on a 100-unit square in one path (`MarkPath`), drawn with a 6-unit margin (viewBox `-6 -6 112 112`). In the product it is one colour, the current ink: Ground `#0D0D0D` on paper, Text `#F5F5F4` on the dark ground. App icons and favicons copy the profile picture: the white pinwheel on Blue `#3B6FF6`. On large icons the mark spans 44% of the side (`cmd/brandassets` pads them 28%), and on small ones it spans more so it reads at 16 px. Mail apps do not render SVG, which is why `MarkPNG` exists.

## counter

- Postgres is the fallback for the check, not a copy kept in step with Redis. Limits and lockouts are short-window counters, so a switch between stores costs a caller at most one fresh window; mirroring every request to Postgres would cost a database write per request and buy nothing the window does not already bound.
- Only when Postgres fails too does a call error, and the middleware then answers 503: a limit is never skipped.
- A rate limit of `rps` with bursts of `burst` becomes a fixed Postgres window of `burst/rps` seconds (at least one) admitting `burst` hits, so the long-run rate matches. Expired rows are deleted at most once a minute while Postgres is in use, and by `Sweep`.
- The `limit_counter` table is created by the vendoring service's migrations, like the other shared tables.

## email

- Every `Message` must carry an idempotency key. Resend remembers a key for 24 hours and answers a repeat with the first result; the retry key covers attachments too, so the same key with different files is refused.
- Failures come back as package errors (`ErrRateLimited`, `ErrUnavailable`, `ErrUnauthorized`, `ErrRefused`, `ErrIdempotencyKeyReused`, `ErrInvalidMessage`) so callers can decide whether to retry; the API key never appears in them. Without `RESEND_API_KEY` the Mailer builds but refuses every send with `ErrNotConfigured`, so a service still starts.
- Tailoring: a name may carry a `/suffix`. Render tries the exact name, then the part before the slash, so `capability_restored/copy_trading` has its own wording while other capabilities share `capability_restored`. A service can override or add Specs through `Config.Specs` without touching the shared catalogue.
- Wording rules: `**bold**` in Body paragraphs; a variable not passed renders empty and a detail row with an empty value is dropped; `Required` variables must be non-empty; a Fact marked `Bad` is red and only for failures; a Spec marked `Security` is sent from `Config.SecurityFrom`.
- Safety: data values are cut to one line, filled in once and never read as template syntax or bold marks, and the layout escapes them. Button links must be full http(s) URLs. Bad names, missing required variables or bad links are refused before sending.
- Attachments: at most 10 files and 25 MB in total, plain file names, no empty files.
- Assets under `Config.AssetURL` are PNG at twice display size: `logo.png` and `logo-dark.png` (40 x 40, drawn by `cmd/brandassets`), and `social-<name>.png` / `social-<name>-dark.png` (32 x 32). A social account appears in the footer only when its link is set.
- Layout: tables and inline styles because that is what mail apps support; the page sets no background, and its style block adds a phone layout under 600 px and dark colours where allowed.
- `api_key_revoked/staff` is the business's email when UltraFinance staff revoke one of its keys (owners only, any kind of key); `api_key_revoked` stays the console's own revoke of a secret key.
- Testing: build the Mailer over `NewMemorySender` and read `MemorySender.Messages`; `FailWith` makes later sends fail. `go test ./email -email-preview-dir=<folder>` writes every email as HTML for viewing.

## httperror

Handlers return an `*Error` with a status, a stable code and a message; any other error becomes a 500 without leaking its text. Every 429 carries `Retry-After`: the wait the refusing code set, or 60 seconds. A 5xx answer shows only the status text, except an error marked `Public` (built with `Unavailable`), whose message was written for the caller, such as a 503 `not_configured`. An error marked `Transient` (`AsTransient`) is a refusal that rests on state or time that can change, such as a paused business or a daily limit; `Write` sends it with `Idempotent-Transient: true`, and `IsTransient` reads that header back, so a service passing another service's refusal on can keep the mark.

## idempotency

Postgres is the only store for retry keys. A Redis hint in front was left out on purpose: a claim is one indexed delete and one insert, while a hint could only say "done" or "running" and would still have to be checked against Postgres, so it would add a second place to go wrong without saving a query. The app `Store` reads the app from the request context, so the API key guard must run before the retry middleware. The stored fingerprint is an HMAC of the request fingerprint under the store's key. The answer is kept in a `json` column, not `jsonb`, so a replay returns the first response byte for byte, key order included. It lives in the kit because every service shares the same tables and must treat a key the same way.

What is kept for a key is decided in one place, `middleware.Idempotency`: an answer is stored and replayed unless its status is 400, 423, 429 or 5xx (a status passed to `WithUnknownOutcomeStatuses`, 202 by default, is always kept) or it carries `Idempotent-Transient: true`. Everything else, 2xx and 4xx answers that depend only on the request, is final for that request and replayed byte for byte. A released key is free again, so the same key is checked afresh once a pause, limit or balance changes; the claim still holds the key while a request runs, so two requests with one key never both run. Only mark a refusal transient when it is made before the request changed anything; a refusal after something was sent stays stored like any other answer.

## lock

Besides advisory locks, the Postgres and Redis lockers hold a leased, renewable lock with an owner token, for work that must outlive one connection.

## logger, task, upstream

- `logger` redacts fields whose names look like secrets before they are written.
- `task` (asynq on Redis) can take an idempotency key that drops a duplicate enqueue.
- `upstream` fails over to the next endpoint on a connection error or a listed status and cools a failed endpoint down, but only calls marked idempotent are retried on another endpoint.

## middleware

Rate limits and lockouts that use a shared store refuse with 503 when the store fails rather than letting the request through. Named rate limits keep separate allowances, and a refused caller is reported at most once a minute. Idempotency claims carry a token so only their owner can complete or release them.

## notify

- `Notify` never blocks and never returns an error: it checks the in-process window, queues the notice (a full queue drops and logs it) and returns. One goroutine per Dispatcher sends; each channel gets up to 3 tries of 10 seconds, waiting `Retry-After` when the channel names one, and a final failure is only logged. Alerts are best effort: the service's own error log line stays the record.
- Idempotent per key: a `DedupeKey` posts once per window (5 minutes). With `WithLocker` the key is also taken on the shared locker (`lock.NewRedis` on the business Redis), so replicas post it once; if that store fails the notice is posted anyway, since a duplicate beats silence. Repeats inside the window are counted per process and posted as one "N more in the last 5m" summary when the window ends. Pick keys that name the thing; a notice that should post at most once a day sets `Window` to 24 hours.
- `Tally` turns single failures into one notice when a key reaches a count inside a window (sign-in codes failing, a venue unreachable); `Reset` it on the next success.
- Slack: `chat.postMessage` with the bot token in `Authorization: Bearer`, Block Kit (header with severity marker and title, summary, up to 10 fields, then service and time) and a plain `text` fallback. `&`, `<` and `>` are escaped so caller text cannot mention or link. `ratelimited` and 429 wait `Retry-After`; `fatal_error`, `internal_error`, `service_unavailable`, `request_timeout` and 5xx retry; every other `ok:false` code (`not_in_channel`, `channel_not_found`, `invalid_auth`, ...) is permanent. The token is never logged.
- Adding a channel (PagerDuty, email, a webhook): implement `Channel` (`Name`, and `Send` returning `ErrPermanent` wrapped when a retry cannot help or `*RetryAfterError` when it should wait), then add it to the severities it serves in `Routes` (or in `Env.Routes` with its own settings). Nothing else changes.

## outbox

Call `Enqueue` in the same transaction as the change it announces. Pick a dedupe key that is the same every time that change is retried (for example the id of the changed row). This package only adds messages; the workers that read the table claim rows for a limited time, and a message can be handed out more than once, so every handler must be safe to run twice.

## postgres

- `ReadParts` runs a list of plain SELECTs (`Part`: name, statement, arguments) and returns each one's rows as column name to value, for exports that copy one person's rows out of many tables in both services. The driver hands numeric, network address, JSON and bytea columns over as bytes, so a JSON object or list stays JSON, printable text (numbers keep every digit, addresses) stays text and anything else becomes hex. Each statement should name its columns and leave secrets and hashes out; a bytea column that happens to be printable reads as text, so encode one explicitly when it matters.

## staffapproval

- The one two-person rule for staff actions that move money or cannot be undone, for every service in the shared database. The tables (`staff_approval`, `staff_approval_decision`) are created by the vendoring service's migration `20261216200000_staff_approvals`, like the other shared tables; a service whose runtime roles are not the migration owner grants them in its own migration (the wallet's `20261216210000_staff_tools`).
- `Open` stores one exact action and payload under `(service, action, idempotency_key)` and the requester's own approval. A retry with the same key and the same payload, target and requester returns the same request; anything else is `409 idempotency_key_reused`. `ApprovalsRequired` counts the requester, so 2 means one more person (four eyes) and 1 is approved on opening.
- `Approve` locks the request row; the requester gets `409 own_request`, a person who already decided changes nothing (the decision table's key allows one row per person), and the approval that reaches the count returns `ready`. `Reject` closes a pending request; the requester may withdraw their own.
- Run the action yourself and then `MarkExecuted`, which moves only an approved request, so it is recorded once. Running it in the transaction that approved it (as the wallet does) means a refused action leaves the request pending with nothing written; an action that calls another service over HTTP can commit the approval first and run later, retrying until `MarkExecuted` succeeds.
- Every change is audited in the platform trail as `<action>.requested`, `.approved`, `.rejected` and `.executed`. Errors are `httperror` values, so every service answers the same codes.
