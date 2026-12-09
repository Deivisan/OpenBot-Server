package routines

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Signature verification for webhook deliveries, ported from the Bun
// host (src/main/webhook-security.ts) and the pinned contracts
// (packages/contracts/src/signal-protocol/webhook-route.ts):
//
//   - OpenBot format: headers x-openbot-timestamp /
//     x-openbot-delivery-id / x-openbot-signature (`sha256=<hex>`),
//     HMAC-SHA256 keyed with the routine secret over
//     `<timestamp>.<deliveryId>.<body>` (exact body bytes).
//   - Standard Webhooks format (Svix/Composio/Clerk/Resend):
//     webhook-id / webhook-timestamp / webhook-signature (or the
//     svix- prefixed headers), one to eight `v1,<base64>` values, any
//     of which may match, over `<deliveryId>.<timestamp>.<body>`.
//     Keys are the whole secret as UTF-8 plus, for `whsec_` secrets,
//     the base64/base64url-decoded bytes when they round-trip and
//     hold at least 16 bytes.
//
// The timestamp must be within 5 minutes of the host clock and the
// delivery id must match the contract pattern; the body is capped at
// WebhookBodyBytesLimit. Verification runs BEFORE the body is
// decoded (the Bun #process order), with constant-time comparisons.
const (
	// WebhookMaxClockSkewSeconds is the timestamp tolerance
	// (WEBHOOK_MAX_CLOCK_SKEW_SECONDS).
	WebhookMaxClockSkewSeconds = 5 * 60

	webhookSignaturePrefix         = "sha256="
	standardWebhookSignaturePrefix = "v1,"
	standardWebhookSecretPrefix    = "whsec_"
	standardWebhookMinKeyBytes     = 16
	sha256DigestBytes              = 32
)

var (
	webhookTimestampPattern  = regexp.MustCompile(`^[0-9]{1,12}$`)
	webhookDeliveryIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,255}$`)
	webhookSignaturePattern  = regexp.MustCompile(`^sha256=[A-Fa-f0-9]{64}$`)
	// STANDARD_WEBHOOK_SIGNATURE_PATTERN: 1-8 space-separated
	// `<version>,<base64>` entries.
	standardWebhookSignaturePattern = regexp.MustCompile(`^[a-z0-9]{1,8},[A-Za-z0-9+/=]{1,128}(?: [a-z0-9]{1,8},[A-Za-z0-9+/=]{1,128}){0,7}$`)
)

// WebhookSecurityError mirrors Bun's WebhookSecurityError codes.
type WebhookSecurityError struct {
	Code string
}

func (e *WebhookSecurityError) Error() string { return "webhook security: " + e.Code }

func webhookSecurityFail(code string) error {
	return &WebhookSecurityError{Code: code}
}

// WebhookSecurityCode returns the Bun code of a verification failure
// ("" when err is not one).
func WebhookSecurityCode(err error) string {
	if securityErr, ok := err.(*WebhookSecurityError); ok {
		return securityErr.Code
	}
	return ""
}

func webhookHMACHex(secret, timestamp, deliveryID string, body []byte) []byte {
	mac := hmac.New(sha256.New, []byte(secret))
	fmt.Fprintf(mac, "%s.%s.", timestamp, deliveryID)
	mac.Write(body)
	return mac.Sum(nil)
}

// SignWebhookBody signs a body in the OpenBot format
// (`sha256=<hex HMAC-SHA256 of '<timestamp>.<deliveryId>.<body>'>`).
// Used by the test-event route, which signs exactly like a sender.
func SignWebhookBody(secret, timestamp, deliveryID string, body []byte) string {
	return webhookSignaturePrefix + hex.EncodeToString(webhookHMACHex(secret, timestamp, deliveryID, body))
}

func verifyWebhookCommon(timestamp, deliveryID string, body []byte, now time.Time) error {
	if len(body) > WebhookBodyBytesLimit {
		return webhookSecurityFail("body_too_large")
	}
	if !webhookTimestampPattern.MatchString(timestamp) {
		return webhookSecurityFail("invalid_timestamp")
	}
	seconds, err := strconv.ParseInt(timestamp, 10, 64)
	if err != nil {
		return webhookSecurityFail("invalid_timestamp")
	}
	skewMs := int64(WebhookMaxClockSkewSeconds) * 1000
	diff := seconds*1000 - now.UnixMilli()
	if diff < 0 {
		diff = -diff
	}
	if diff > skewMs {
		return webhookSecurityFail("stale_timestamp")
	}
	if !webhookDeliveryIDPattern.MatchString(deliveryID) {
		return webhookSecurityFail("invalid_delivery_id")
	}
	return nil
}

// VerifyWebhookSignature checks one OpenBot-format delivery:
// timestamp freshness, delivery-id pattern and the hex HMAC, in
// constant time. A nil error means the delivery is authenticated.
func VerifyWebhookSignature(secret, timestamp, deliveryID string, body []byte, signature string, now time.Time) error {
	if err := verifyWebhookCommon(timestamp, deliveryID, body, now); err != nil {
		return err
	}
	if !webhookSignaturePattern.MatchString(signature) {
		return webhookSecurityFail("invalid_signature")
	}
	supplied, err := hex.DecodeString(strings.TrimPrefix(signature, webhookSignaturePrefix))
	if err != nil {
		return webhookSecurityFail("invalid_signature")
	}
	expected := webhookHMACHex(secret, timestamp, deliveryID, body)
	if subtle.ConstantTimeCompare(expected, supplied) != 1 {
		return webhookSecurityFail("invalid_signature")
	}
	return nil
}

func standardWebhookKeys(secret string) [][]byte {
	keys := [][]byte{[]byte(secret)}
	if strings.HasPrefix(secret, standardWebhookSecretPrefix) {
		encoded := strings.TrimPrefix(secret, standardWebhookSecretPrefix)
		for _, encoding := range []*base64.Encoding{base64.StdEncoding, base64.RawURLEncoding, base64.URLEncoding} {
			decoded, err := encoding.DecodeString(encoded)
			if err == nil && len(decoded) >= standardWebhookMinKeyBytes && encoding.EncodeToString(decoded) == encoded {
				keys = append(keys, decoded)
			}
		}
	}
	return keys
}

// VerifyStandardWebhookSignature checks one Standard Webhooks
// delivery: the same freshness/id rules, then any of the supplied
// `v1,<base64>` signatures must match under any candidate key, in
// constant time.
func VerifyStandardWebhookSignature(secret, timestamp, deliveryID string, body []byte, signature string, now time.Time) error {
	if err := verifyWebhookCommon(timestamp, deliveryID, body, now); err != nil {
		return err
	}
	if !standardWebhookSignaturePattern.MatchString(signature) {
		return webhookSecurityFail("invalid_signature")
	}
	var supplied [][]byte
	for _, entry := range strings.Split(signature, " ") {
		if !strings.HasPrefix(entry, standardWebhookSignaturePrefix) {
			continue
		}
		decoded, err := base64.StdEncoding.DecodeString(strings.TrimPrefix(entry, standardWebhookSignaturePrefix))
		if err == nil && len(decoded) == sha256DigestBytes {
			supplied = append(supplied, decoded)
		}
	}
	if len(supplied) == 0 {
		return webhookSecurityFail("invalid_signature")
	}
	for _, key := range standardWebhookKeys(secret) {
		mac := hmac.New(sha256.New, key)
		fmt.Fprintf(mac, "%s.%s.", deliveryID, timestamp)
		mac.Write(body)
		expected := mac.Sum(nil)
		for _, value := range supplied {
			if subtle.ConstantTimeCompare(expected, value) == 1 {
				return nil
			}
		}
	}
	return webhookSecurityFail("invalid_signature")
}
