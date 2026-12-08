package e2e

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"math/big"
	"strings"
	"time"
)

// b64url encodes base64url without padding (JWT/JWK encoding).
func b64url(b []byte) string { return base64.RawURLEncoding.EncodeToString(b) }

func b64urlDecode(s string) ([]byte, error) { return base64.RawURLEncoding.DecodeString(s) }

// pad32 returns b left-padded with zeros to 32 bytes (P-256 coordinates).
func pad32(b []byte) []byte {
	if len(b) >= 32 {
		return b
	}
	out := make([]byte, 32)
	copy(out[32-len(b):], b)
	return out
}

// signES256 signs a JWT with ES256 (ECDSA P-256 + SHA-256). The signature
// is the raw R||S 64-byte form, base64url-encoded, per RFC 7518.
func signES256(key *ecdsa.PrivateKey, kid string, claims map[string]any) (string, error) {
	header := map[string]any{"alg": "ES256", "kid": kid, "typ": "JWT"}
	hb, err := json.Marshal(header)
	if err != nil {
		return "", fmt.Errorf("jwt: header: %w", err)
	}
	cb, err := json.Marshal(claims)
	if err != nil {
		return "", fmt.Errorf("jwt: claims: %w", err)
	}
	signing := b64url(hb) + "." + b64url(cb)
	h := sha256.Sum256([]byte(signing))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		return "", fmt.Errorf("jwt: sign: %w", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])
	return signing + "." + b64url(sig), nil
}

// verifyES256 verifies an ES256 JWT against a P-256 public key and returns
// its claims. It checks the alg header, the signature and the exp claim.
func verifyES256(token string, pub *ecdsa.PublicKey) (map[string]any, error) {
	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		return nil, errors.New("jwt: not three parts")
	}
	hb, err := b64urlDecode(parts[0])
	if err != nil {
		return nil, fmt.Errorf("jwt: header: %w", err)
	}
	var header map[string]any
	if err := json.Unmarshal(hb, &header); err != nil {
		return nil, fmt.Errorf("jwt: header json: %w", err)
	}
	if header["alg"] != "ES256" {
		return nil, fmt.Errorf("jwt: alg is %v, want ES256", header["alg"])
	}
	sig, err := b64urlDecode(parts[2])
	if err != nil {
		return nil, fmt.Errorf("jwt: signature: %w", err)
	}
	if len(sig) != 64 {
		return nil, errors.New("jwt: bad signature length")
	}
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r := new(big.Int).SetBytes(sig[:32])
	s := new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, h[:], r, s) {
		return nil, errors.New("jwt: bad signature")
	}
	cb, err := b64urlDecode(parts[1])
	if err != nil {
		return nil, fmt.Errorf("jwt: claims: %w", err)
	}
	var claims map[string]any
	if err := json.Unmarshal(cb, &claims); err != nil {
		return nil, fmt.Errorf("jwt: claims json: %w", err)
	}
	if exp, ok := claims["exp"].(float64); ok && time.Now().Unix() > int64(exp) {
		return nil, errors.New("jwt: expired")
	}
	return claims, nil
}

// jwksDocument builds a JWKS document for one P-256 public key.
func jwksDocument(kid string, pub *ecdsa.PublicKey) map[string]any {
	return map[string]any{"keys": []any{map[string]any{
		"kty": "EC",
		"crv": "P-256",
		"alg": "ES256",
		"use": "sig",
		"kid": kid,
		"x":   b64url(pad32(pub.X.Bytes())),
		"y":   b64url(pad32(pub.Y.Bytes())),
	}}}
}

// jwksPublicKey parses a JWKS document and returns the P-256 public key
// for kid.
func jwksPublicKey(jwks map[string]any, kid string) (*ecdsa.PublicKey, error) {
	keys, ok := jwks["keys"].([]any)
	if !ok {
		return nil, errors.New("jwks: no keys")
	}
	for _, raw := range keys {
		m, ok := raw.(map[string]any)
		if !ok || m["kid"] != kid {
			continue
		}
		xStr, _ := m["x"].(string)
		yStr, _ := m["y"].(string)
		xB, err := b64urlDecode(xStr)
		if err != nil {
			return nil, fmt.Errorf("jwks: x: %w", err)
		}
		yB, err := b64urlDecode(yStr)
		if err != nil {
			return nil, fmt.Errorf("jwks: y: %w", err)
		}
		return &ecdsa.PublicKey{
			Curve: elliptic.P256(),
			X:     new(big.Int).SetBytes(xB),
			Y:     new(big.Int).SetBytes(yB),
		}, nil
	}
	return nil, fmt.Errorf("jwks: no key %q", kid)
}
