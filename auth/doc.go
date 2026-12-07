// Package auth signs and verifies the JWTs staff and services call UltraFinance with.
//
// Service tokens are signed with ML-DSA-65 (FIPS 204), a post-quantum
// signature, and service issuers accept nothing else. User issuers, such as
// the outside staff sign-in provider, also accept EdDSA and ES256 because the
// provider chooses its own keys, and RS256 only when the issuer's own
// AllowedAlgs names it (Stytch session JWTs are RS256); RSA keys must be at
// least 2048 bits. Each issuer is configured with its kind and JWKS address;
// the fetcher loads the signing keys at start-up, refreshes them and fetches
// again, rate limited, when a token names a key id it has not seen, so key
// rotation needs no restart. The verifier takes the algorithm from the
// issuer's list and the key, never from the token alone, and checks key id,
// issuer, audience and expiry, and the gin guards put the verified claims
// (scopes, roles, the accounts a caller may act on) on the request. A user
// issuer may name its own audience, such as a Stytch project id, which then
// replaces the guard's audience for that issuer's tokens only.
package auth
