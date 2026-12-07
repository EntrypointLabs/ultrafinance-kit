// ML-DSA-65 (FIPS 204) service tokens. Go's JOSE library has no ML-DSA, so this file signs and checks the compact
// JWS itself: the header is exactly alg, kid and typ, the signature is pure ML-DSA-65 with an empty context over
// "header.payload", and public keys are published as AKP JWKs (kty "AKP", alg "ML-DSA-65", "pub") as the IETF
// JOSE ML-DSA draft lays out. Keys are read from a PKCS #8 PEM block or a base64 32-byte seed.

package auth

import (
	"crypto/mldsa"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"strings"
)

// AlgMLDSA65 is the JOSE name of the post-quantum signature every service token is signed with.
const AlgMLDSA65 = "ML-DSA-65"

// These are the fixed values used in ML-DSA keys and tokens.
const (
	ktyAKP  = "AKP"
	useSig  = "sig"
	typJWT  = "JWT"
	seedLen = 32
)

// jwsHeader is the protected header of a token this package signs.
type jwsHeader struct {
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Typ string `json:"typ"`
}

// akpKey is one ML-DSA public key as published in a JWKS.
type akpKey struct {
	Kty string `json:"kty"`
	Alg string `json:"alg"`
	Kid string `json:"kid"`
	Use string `json:"use,omitempty"`
	Pub string `json:"pub"`
}

// parseSigningKey reads an ML-DSA-65 private key from PKCS #8 PEM text or a base64 seed of 32 bytes.
func parseSigningKey(s string) (*mldsa.PrivateKey, error) {
	s = strings.TrimSpace(s)
	if block, _ := pem.Decode([]byte(s)); block != nil {
		if block.Type != "PRIVATE KEY" {
			return nil, errors.New("auth: pem block must be a pkcs8 private key")
		}
		parsed, err := x509.ParsePKCS8PrivateKey(block.Bytes)
		if err != nil {
			return nil, fmt.Errorf("auth: parsing pkcs8 private key: %w", err)
		}
		key, ok := parsed.(*mldsa.PrivateKey)
		if !ok || key.PublicKey().Parameters() != mldsa.MLDSA65() {
			return nil, errors.New("auth: signing key must be ML-DSA-65; generate one with go run github.com/EntrypointLabs/ultrafinance-kit/cmd/authkey")
		}
		return key, nil
	}
	seed, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("auth: decoding base64 seed: %w", err)
	}
	if len(seed) != seedLen {
		return nil, fmt.Errorf("auth: ML-DSA-65 seed must be %d bytes", seedLen)
	}
	key, err := mldsa.NewPrivateKey(mldsa.MLDSA65(), seed)
	if err != nil {
		return nil, fmt.Errorf("auth: building ML-DSA-65 key: %w", err)
	}
	return key, nil
}

// signCompact signs payload as a compact JWS with the ML-DSA-65 key named kid.
func signCompact(key *mldsa.PrivateKey, kid string, payload []byte) (string, error) {
	header, err := json.Marshal(jwsHeader{Alg: AlgMLDSA65, Kid: kid, Typ: typJWT})
	if err != nil {
		return "", fmt.Errorf("auth: marshaling header: %w", err)
	}
	b64 := base64.RawURLEncoding.EncodeToString
	input := b64(header) + "." + b64(payload)
	sig, err := key.Sign(nil, []byte(input), &mldsa.Options{})
	if err != nil {
		return "", fmt.Errorf("auth: signing token: %w", err)
	}
	return input + "." + b64(sig), nil
}

// verifyCompact checks an ML-DSA-65 signature over the first two parts of a compact JWS.
func verifyCompact(key *mldsa.PublicKey, raw string) error {
	i := strings.LastIndexByte(raw, '.')
	sig, err := base64.RawURLEncoding.DecodeString(raw[i+1:])
	if err != nil {
		return fmt.Errorf("auth: decoding signature: %w", err)
	}
	return mldsa.Verify(key, []byte(raw[:i]), sig, &mldsa.Options{})
}

// marshalAKP returns the JWK of an ML-DSA-65 public key with its id.
func marshalAKP(kid string, key *mldsa.PublicKey) akpKey {
	return akpKey{Kty: ktyAKP, Alg: AlgMLDSA65, Kid: kid, Use: useSig, Pub: base64.RawURLEncoding.EncodeToString(key.Bytes())}
}

// parseAKP reads an ML-DSA-65 public key from its JWK, refusing any other algorithm or a key meant for encryption.
func parseAKP(raw []byte) (string, *mldsa.PublicKey, error) {
	var k akpKey
	if err := json.Unmarshal(raw, &k); err != nil {
		return "", nil, fmt.Errorf("auth: parsing AKP key: %w", err)
	}
	if k.Alg != AlgMLDSA65 || k.Kid == "" || (k.Use != "" && k.Use != useSig) {
		return "", nil, errors.New("auth: AKP key must be an ML-DSA-65 signing key with an id")
	}
	pub, err := base64.RawURLEncoding.DecodeString(k.Pub)
	if err != nil {
		return "", nil, fmt.Errorf("auth: decoding AKP public key: %w", err)
	}
	key, err := mldsa.NewPublicKey(mldsa.MLDSA65(), pub)
	if err != nil {
		return "", nil, fmt.Errorf("auth: AKP public key: %w", err)
	}
	return k.Kid, key, nil
}
