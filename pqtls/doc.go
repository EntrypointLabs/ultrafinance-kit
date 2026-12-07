// Package pqtls is the one TLS setting every outbound connection the services make should use.
//
// Config pins the key exchange groups to the hybrid post-quantum ones (X25519MLKEM768, SecP256r1MLKEM768,
// SecP384r1MLKEM1024) with the classical groups kept as a fallback for peers that do not offer them yet, so a
// GODEBUG switch can never quietly drop the hybrid groups. Transport and Client wrap that config for HTTP, and
// Report logs which group each upstream actually agreed to, so operators can see which providers are already
// post-quantum.
package pqtls
