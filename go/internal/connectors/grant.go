// Host grant crypto: the sealed connect grants Slack and Discord
// hand back on complete.
//
// Bun evidence (fork pin e65d5921e7,
// packages/contracts/src/host-grant.ts, slack-workspace-grant.ts,
// discord-guild-grant.ts): the host generates a P-256 ECDH keypair
// and sends the raw uncompressed public key (65 bytes, 0x04 prefix,
// base64url) as hostPublicKey; the relay seals the grant with an
// ephemeral P-256 key — ECDH shared secret, HKDF-SHA-256 with salt =
// the ephemeral public key bytes and info = the grant kind string —
// then AES-256-GCM with a random 12-byte IV and the connect nonce as
// additional authenticated data. The sealed payload is base64url of
// the JSON envelope {v, epk, iv, ct} (all base64url). Versions: Slack
// v2 "openbot-slack-workspace-grant-v2", Discord v1
// "openbot-discord-guild-grant-v1".
//
// The private key never leaves memory: pending connects hold the
// *ecdh.PrivateKey directly, never serialized, never logged.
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
	"errors"
	"fmt"
)

// grantKind is one sealed-grant kind: its wire version and HKDF info.
type grantKind struct {
	version int
	info    string
}

var (
	slackGrantKind   = grantKind{version: 2, info: "openbot-slack-workspace-grant-v2"}
	discordGrantKind = grantKind{version: 1, info: "openbot-discord-guild-grant-v1"}
)

// SlackGrant is the opened Slack workspace grant.
type SlackGrant struct {
	BotToken      string `json:"botToken"`
	BotUserID     string `json:"botUserId"`
	AppID         string `json:"appId"`
	WorkspaceID   string `json:"workspaceId"`
	WorkspaceName string `json:"workspaceName"`
}

// DiscordGrant is the opened Discord guild grant.
type DiscordGrant struct {
	GuildID   string `json:"guildId"`
	GuildName string `json:"guildName"`
	AppID     string `json:"appId"`
}

// newGrantKeyPair generates a P-256 ECDH keypair and returns the
// private key plus the raw uncompressed public key, base64url — the
// hostPublicKey the authorize call sends.
func newGrantKeyPair() (*ecdh.PrivateKey, string, error) {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, "", fmt.Errorf("grant keypair: %w", err)
	}
	return priv, base64.RawURLEncoding.EncodeToString(priv.PublicKey().Bytes()), nil
}

// grantEnvelope is the sealed payload: base64url(JSON{v, epk, iv, ct}).
type grantEnvelope struct {
	Version    int    `json:"v"`
	Ephemeral  string `json:"epk"`
	IV         string `json:"iv"`
	Ciphertext string `json:"ct"`
}

// openGrant decrypts a sealed grant payload with the pending private
// key and the connect nonce (the AES-GCM additional data), returning
// the plaintext JSON. Any failure is one opaque error: crypto
// failures must not leak detail.
func openGrant(kind grantKind, priv *ecdh.PrivateKey, nonce, payload string) ([]byte, error) {
	raw, err := base64.RawURLEncoding.DecodeString(payload)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	var env grantEnvelope
	if err := json.Unmarshal(raw, &env); err != nil {
		return nil, errors.New("invalid connect grant")
	}
	if env.Version != kind.version {
		return nil, errors.New("invalid connect grant")
	}
	epkRaw, err := base64.RawURLEncoding.DecodeString(env.Ephemeral)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	iv, err := base64.RawURLEncoding.DecodeString(env.IV)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	ct, err := base64.RawURLEncoding.DecodeString(env.Ciphertext)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	epk, err := ecdh.P256().NewPublicKey(epkRaw)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	shared, err := priv.ECDH(epk)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	// HKDF-SHA-256: salt is the ephemeral public key bytes, info is
	// the grant kind string — host-grant.ts contentKey.
	key, err := hkdf.Key(sha256.New, shared, epkRaw, kind.info, 32)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	plain, err := gcm.Open(nil, iv, ct, []byte(nonce))
	if err != nil {
		return nil, errors.New("invalid connect grant")
	}
	return plain, nil
}

// decodeGrant unmarshals strict grant JSON: every field must be a
// non-empty string.
func decodeGrant[T any](plain []byte, decode func(map[string]any) (T, error)) (T, error) {
	var raw map[string]any
	var zero T
	if err := json.Unmarshal(plain, &raw); err != nil {
		return zero, errors.New("invalid connect grant")
	}
	return decode(raw)
}

func grantString(raw map[string]any, field string) (string, error) {
	s, ok := raw[field].(string)
	if !ok || s == "" {
		return "", errors.New("invalid connect grant")
	}
	return s, nil
}

// openSlackGrant opens a sealed Slack workspace grant.
func openSlackGrant(priv *ecdh.PrivateKey, nonce, payload string) (SlackGrant, error) {
	plain, err := openGrant(slackGrantKind, priv, nonce, payload)
	if err != nil {
		return SlackGrant{}, err
	}
	return decodeGrant(plain, func(raw map[string]any) (SlackGrant, error) {
		var g SlackGrant
		var err error
		if g.BotToken, err = grantString(raw, "botToken"); err != nil {
			return SlackGrant{}, err
		}
		if g.BotUserID, err = grantString(raw, "botUserId"); err != nil {
			return SlackGrant{}, err
		}
		if g.AppID, err = grantString(raw, "appId"); err != nil {
			return SlackGrant{}, err
		}
		if g.WorkspaceID, err = grantString(raw, "workspaceId"); err != nil {
			return SlackGrant{}, err
		}
		if g.WorkspaceName, err = grantString(raw, "workspaceName"); err != nil {
			return SlackGrant{}, err
		}
		return g, nil
	})
}

// openDiscordGrant opens a sealed Discord guild grant.
func openDiscordGrant(priv *ecdh.PrivateKey, nonce, payload string) (DiscordGrant, error) {
	plain, err := openGrant(discordGrantKind, priv, nonce, payload)
	if err != nil {
		return DiscordGrant{}, err
	}
	return decodeGrant(plain, func(raw map[string]any) (DiscordGrant, error) {
		var g DiscordGrant
		var err error
		if g.GuildID, err = grantString(raw, "guildId"); err != nil {
			return DiscordGrant{}, err
		}
		if g.GuildName, err = grantString(raw, "guildName"); err != nil {
			return DiscordGrant{}, err
		}
		if g.AppID, err = grantString(raw, "appId"); err != nil {
			return DiscordGrant{}, err
		}
		return g, nil
	})
}
