// Package idempotency remembers the answer to each write in Postgres, so a
// request sent twice is carried out once. Postgres is the source of truth for
// retry keys; no Redis sits in front of it.
//
// # How it works
//
// The kit's retry middleware does the HTTP side: it requires an
// Idempotency-Key header, fingerprints the request and asks a store what to
// do. There are two stores on the same steps. Store keeps an app's API writes
// in the shared idempotency_record table, found by (app_id, key); the
// CallerFunc given to New reads that app from the request context, so the API
// key guard must run first. KeyStore keeps every other key (console, admin and
// internal writes, counted sign-in tries, other services' callers) in the
// shared idempotency_key table, found by key, and can cap how many live keys
// one caller holds.
//
// The stored fingerprint is an HMAC of the request fingerprint under the key
// given to the store. Claim removes an expired row for the key, then inserts a
// new row marked in progress. If one was already there: a different request is
// refused, a finished one is replayed, a running one is a conflict unless its
// lock ran out, in which case this request takes it over. Complete stores the
// answer; Release frees a key whose request produced nothing worth keeping.
//
// A Redis hint in front of these tables was left out on purpose: a claim is
// one indexed delete and one insert, while a hint could only say "done" or
// "running" and would have to be checked against Postgres anyway to be safe,
// so it would add a second place to go wrong without saving a query.
//
// It lives in the kit because every service shares the same tables and must
// treat the same key the same way.
package idempotency
