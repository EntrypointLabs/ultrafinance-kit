// Package abuse holds the protections every UltraFinance service puts in
// front of its routes against callers that hammer them.
//
// # How it works
//
// A Shield is built once per service from shared stores (the counter
// package in production: the business Redis with Postgres as the source of
// truth, so every replica counts together even while Redis is down) and
// gives:
//
//   - Lockout: every answer of 401 counts as a failed sign-in against the
//     caller's address and, when the token names one, the API key id. A
//     subject over its limit inside the window is refused with 429 and
//     Retry-After, whether or not the key or account exists.
//   - Strict: tighter limits for sensitive routes (sign-in, second factor,
//     API key creation, payouts, staff signing), one by address and one by
//     signed-in caller, each with its own allowance.
//   - Limit: a general rate limit with its own name that reports refusals.
//
// Failed sign-ins, lockouts, refusals and second factor failures are logged
// and written to the platform audit trail as security events, at most once
// per event, route and address per window, so an attacker cannot flood the
// trail. Raw addresses go only into the erasable detail of those events.
package abuse
