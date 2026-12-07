// Package middleware holds the gin middleware every UltraFinance service shares.
//
// It covers request ids and request logs, panic recovery, CORS, gzip for
// bodies over 5 KB, rate limits (in memory, or shared by every replica through
// a store with a per-call limit; named limits keep separate allowances and a
// refused caller is reported once a minute), lockout of callers that keep
// failing to sign in (every 401 counts against the address and the key or
// account named, shared through a store, answered with 429 and Retry-After),
// both refusing with 503 rather than letting a request through when their
// shared store fails,
// ClientInfo, which saves each request's address, user agent and
// X-UF-Device-Id on its context for the audit trail, and idempotency for writes: a retry with the
// same key and body replays the stored answer, a different body is refused,
// and a claim carries a token so only its owner can complete or release it.
package middleware
