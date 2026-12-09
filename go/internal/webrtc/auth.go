// Auth helpers for the Team v2 peer handshake (openbot-team-v2-auth).
// Moved here from the e2e harness so the production remote glue and the
// harness share one implementation: the SPKI PEM encoding, the exact
// transcript serialization and the Ed25519 sign/verify pair.
//
// The transcript is a JSON array the client signs (and the host
// verifies): ["openbot-team-v2-auth", hostID, sessionID, ticket,
// clientPublicKey, clientNonce, hostNonce, clientFP, hostFP]. The
// hostNonce slot is "" in the client's auth-init and the real hostNonce
// in the host's auth-ready. The serialization is exact: json.Marshal of
// a string slice (no spaces), matching serde_json::to_string.
package webrtc

import (
	"crypto/ed25519"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"strings"
)

// SPKIPEM builds a DER SPKI PEM for a raw Ed25519 public key,
// byte-identical to the Rust host's helper (fake_account_signal.rs /
// app_sim.rs).
func SPKIPEM(pubkey []byte) string {
	der := []byte{
		0x30, 0x2a, 0x30, 0x05, 0x06, 0x03, 0x2b, 0x65, 0x70, 0x03, 0x21, 0x00,
	}
	der = append(der, pubkey...)
	b64 := base64.StdEncoding.EncodeToString(der)
	var pemOut strings.Builder
	pemOut.WriteString("-----BEGIN PUBLIC KEY-----\n")
	for i := 0; i < len(b64); i += 64 {
		end := i + 64
		if end > len(b64) {
			end = len(b64)
		}
		pemOut.WriteString(b64[i:end])
		pemOut.WriteByte('\n')
	}
	pemOut.WriteString("-----END PUBLIC KEY-----\n")
	return pemOut.String()
}

// ParseSPKIEd25519 parses a SPKI PEM public key and returns the Ed25519 key.
func ParseSPKIEd25519(pubPEM string) (ed25519.PublicKey, error) {
	block, _ := pem.Decode([]byte(pubPEM))
	if block == nil {
		return nil, fmt.Errorf("auth: no PEM block in public key")
	}
	parsed, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		return nil, fmt.Errorf("auth: parse public key: %w", err)
	}
	key, ok := parsed.(ed25519.PublicKey)
	if !ok {
		return nil, fmt.Errorf("auth: public key is not Ed25519")
	}
	return key, nil
}

// AuthTranscript builds the auth transcript: the JSON array the client
// signs (and the host verifies) for the Ed25519 auth handshake.
func AuthTranscript(hostID, sessionID, ticket, clientPubPEM, clientNonce, hostNonce, clientFP, hostFP string) string {
	parts := []string{
		"openbot-team-v2-auth",
		hostID,
		sessionID,
		ticket,
		clientPubPEM,
		clientNonce,
		hostNonce,
		clientFP,
		hostFP,
	}
	b, _ := json.Marshal(parts)
	return string(b)
}

// SignTranscript signs a transcript with an Ed25519 private key and
// returns the base64url signature.
func SignTranscript(priv ed25519.PrivateKey, transcript string) string {
	sig := ed25519.Sign(priv, []byte(transcript))
	return base64.RawURLEncoding.EncodeToString(sig)
}

// VerifyTranscript verifies a base64url Ed25519 signature over a
// transcript with a SPKI PEM public key.
func VerifyTranscript(pubPEM, transcript, sigB64 string) bool {
	key, err := ParseSPKIEd25519(pubPEM)
	if err != nil {
		return false
	}
	sig, err := base64.RawURLEncoding.DecodeString(sigB64)
	if err != nil {
		return false
	}
	return ed25519.Verify(key, []byte(transcript), sig)
}

// SDPFingerprint extracts the SHA-256 DTLS fingerprint from an SDP, or
// "" when the SDP has none. It shares the implementation the bridge uses
// for the connected binding (peer.go).
func SDPFingerprint(sdp string) string {
	fp, _ := sdpFingerprint(sdp)
	return fp
}
