// Package apikey checks the API keys businesses use to call UltraFinance, so
// every service that accepts them applies exactly the same rules.
//
// # How it works
//
// A key arrives as a bearer token "<key_id>.<secret>"; a publishable key
// sends the key id alone. Verifier.Verify looks the key up in the shared
// api_key table by key id, refuses it when it is revoked, expired, sent with
// the wrong secret, or tied to a paused agent, then loads the key's app into
// the caller's model and refuses live keys on an app that is not live.
// Secrets are stored only as their SHA-256 hash and compared in constant time.
//
// Where a key may be used from is checked against two lists, read with the
// key on every request: the app's trusted networks and websites, and the
// key's own. Both must allow the caller wherever either is set, so a key only
// narrows its app. Refusals are ErrIPNotAllowed or ErrOriginNotAllowed, which
// Refusal turns into 403 ip_not_allowed or origin_not_allowed. Origins keeps
// the websites browsers may call from, refreshed on a timer, for the CORS
// middleware's Resolve hook.
//
// The permission names a key can carry also live here, so the service that
// issues keys and the services that check them agree on the list.
package apikey
