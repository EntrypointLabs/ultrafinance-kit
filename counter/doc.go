// Package counter keeps rate limit allowances and failed sign-in counts on the
// business Redis, with Postgres as the source of truth when Redis is down.
//
// # How it works
//
// Store implements the middleware package's RateLimitStore and FailureStore.
// Every call goes to Redis first, through the kit's Redis stores. When Redis
// errors, the same call is answered from the shared limit_counter table in
// Postgres instead, the store reports itself degraded, logs at most once a
// minute and skips Redis for a few seconds before trying it again. Only when
// Postgres fails too does a call return an error, and the middleware then
// refuses the request with 503: a limit is never skipped.
//
// Postgres is the fallback for the check, not a copy kept in step with Redis.
// Limits and lockouts are counters over short windows, so when one store takes
// over from the other a caller may get at most one fresh window; writing every
// request to Postgres to avoid that would cost a database write per request
// and buy nothing a short window does not already bound.
//
// In Postgres a row counts hits for one key inside a window that starts at the
// first hit. A failed sign-in is one hit. A rate limit of rps per second with
// bursts of burst is a fixed window of burst/rps seconds (at least a second)
// that admits burst hits, so the long-run rate is the same. Expired rows are
// deleted at most once a minute while Postgres is in use, and by Sweep.
//
// The limit_counter table is created by the vendoring service's migrations,
// like the other tables every service shares.
package counter
