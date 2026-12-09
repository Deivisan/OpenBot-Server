package connectors

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"testing"
)

// sealGrant mirrors the TS sealHostGrant (packages/contracts/src/
// host-grant.ts): ephemeral P-256 key, ECDH, HKDF-SHA-256 with salt =
// the ephemeral public key bytes and info = the kind string, then
// AES-256-GCM with the nonce as additional data. Test-only: the host
// never seals grants, it only opens them.
func sealGrant(t *testing.T, kind grantKind, hostPub, nonce string, grant any) string {
	t.Helper()
	raw, err := base64.RawURLEncoding.DecodeString(hostPub)
	if err != nil {
		t.Fatal(err)
	}
	recipient, err := ecdh.P256().NewPublicKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	eph, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ephPub := eph.PublicKey().Bytes()
	shared, err := eph.ECDH(recipient)
	if err != nil {
		t.Fatal(err)
	}
	key, err := hkdf.Key(sha256.New, shared, ephPub, kind.info, 32)
	if err != nil {
		t.Fatal(err)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		t.Fatal(err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		t.Fatal(err)
	}
	iv := make([]byte, 12)
	if _, err := rand.Read(iv); err != nil {
		t.Fatal(err)
	}
	plain, err := json.Marshal(grant)
	if err != nil {
		t.Fatal(err)
	}
	ct := gcm.Seal(nil, iv, plain, []byte(nonce))
	env, err := json.Marshal(grantEnvelope{
		Version:    kind.version,
		Ephemeral:  base64.RawURLEncoding.EncodeToString(ephPub),
		IV:         base64.RawURLEncoding.EncodeToString(iv),
		Ciphertext: base64.RawURLEncoding.EncodeToString(ct),
	})
	if err != nil {
		t.Fatal(err)
	}
	return base64.RawURLEncoding.EncodeToString(env)
}

func TestGrantRoundTrip(t *testing.T) {
	priv, pub, err := newGrantKeyPair()
	if err != nil {
		t.Fatalf("newGrantKeyPair: %v", err)
	}
	if len(pub) == 0 {
		t.Fatal("empty public key")
	}
	raw, err := base64.RawURLEncoding.DecodeString(pub)
	if err != nil || len(raw) != 65 || raw[0] != 4 {
		t.Fatalf("public key = %q, want 65-byte uncompressed P-256", pub)
	}
	nonce := "test-nonce-1"

	slack := SlackGrant{BotToken: "xoxb-1", BotUserID: "U1", AppID: "A1", WorkspaceID: "T1", WorkspaceName: "Acme"}
	sealed := sealGrant(t, slackGrantKind, pub, nonce, slack)
	opened, err := openSlackGrant(priv, nonce, sealed)
	if err != nil {
		t.Fatalf("openSlackGrant: %v", err)
	}
	if opened != slack {
		t.Fatalf("opened = %+v, want %+v", opened, slack)
	}

	discord := DiscordGrant{GuildID: "G1", GuildName: "Guild", AppID: "A2"}
	sealed = sealGrant(t, discordGrantKind, pub, nonce, discord)
	dOpened, err := openDiscordGrant(priv, nonce, sealed)
	if err != nil {
		t.Fatalf("openDiscordGrant: %v", err)
	}
	if dOpened != discord {
		t.Fatalf("opened = %+v, want %+v", dOpened, discord)
	}
}

func TestGrantRejects(t *testing.T) {
	priv, pub, err := newGrantKeyPair()
	if err != nil {
		t.Fatalf("newGrantKeyPair: %v", err)
	}
	nonce := "test-nonce-2"
	slack := SlackGrant{BotToken: "xoxb-1", BotUserID: "U1", AppID: "A1", WorkspaceID: "T1", WorkspaceName: "Acme"}
	sealed := sealGrant(t, slackGrantKind, pub, nonce, slack)

	// Wrong nonce (the AES-GCM additional data).
	if _, err := openSlackGrant(priv, "other-nonce", sealed); err == nil {
		t.Fatal("wrong nonce accepted")
	}
	// Wrong kind version: a Slack payload opened as Discord.
	if _, err := openDiscordGrant(priv, nonce, sealed); err == nil {
		t.Fatal("slack payload opened as discord")
	}
	// Tampered ciphertext.
	raw, _ := base64.RawURLEncoding.DecodeString(sealed)
	var env grantEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		t.Fatal(err)
	}
	ct, _ := base64.RawURLEncoding.DecodeString(env.Ciphertext)
	ct[0] ^= 1
	env.Ciphertext = base64.RawURLEncoding.EncodeToString(ct)
	tampered, _ := json.Marshal(env)
	if _, err := openSlackGrant(priv, nonce, base64.RawURLEncoding.EncodeToString(tampered)); err == nil {
		t.Fatal("tampered grant accepted")
	}
	// Not base64url at all.
	if _, err := openSlackGrant(priv, nonce, "!!!not-base64!!!"); err == nil {
		t.Fatal("garbage payload accepted")
	}
	// Missing grant field.
	bad := sealGrant(t, slackGrantKind, pub, nonce, map[string]any{"botToken": "xoxb-1"})
	if _, err := openSlackGrant(priv, nonce, bad); err == nil {
		t.Fatal("grant with a missing field accepted")
	}
}
