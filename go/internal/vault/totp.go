package vault

import (
	"crypto/hmac"
	"crypto/sha1"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"strings"
	"time"
)

// TOTP (RFC 6238) for vault two-step codes: HMAC-SHA1 over the 8-byte
// big-endian counter, base32 secret (otpauth form), 30 s period, 8 digits.
// 8 digits matches the vault-v3 codes wire shape (code: string(8)) and the
// RFC 6238 test vectors.

const (
	// totpPeriod is the TOTP time-step in seconds.
	totpPeriod = 30
	// totpDigits is the number of code digits.
	totpDigits = 8
)

// TwoStepCode is one live TOTP code (vault-v3 codes wire shape).
type TwoStepCode struct {
	ID          string `json:"id"`
	Code        string `json:"code"`
	Period      int    `json:"period"`
	RemainingMs int64  `json:"remainingMs"`
}

// TwoStepCodes is the vault-v3 codes response.
type TwoStepCodes struct {
	Codes []TwoStepCode `json:"codes"`
}

// decodeBase32Secret decodes an otpauth secret: uppercase base32, spaces
// and dashes stripped, padding optional.
func decodeBase32Secret(secret string) ([]byte, error) {
	s := strings.ToUpper(secret)
	s = strings.ReplaceAll(s, " ", "")
	s = strings.ReplaceAll(s, "-", "")
	if rem := len(s) % 8; rem != 0 {
		s += strings.Repeat("=", 8-rem)
	}
	key, err := base32.StdEncoding.DecodeString(s)
	if err != nil {
		return nil, fmt.Errorf("vault: invalid two-step key: %w", err)
	}
	return key, nil
}

// totpAt returns the TOTP code for key at time t, plus the period and the
// milliseconds remaining in the current time-step.
func totpAt(key []byte, t time.Time) (code string, period int, remainingMs int64) {
	counter := uint64(t.Unix() / totpPeriod)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], counter)
	mac := hmac.New(sha1.New, key)
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	offset := sum[len(sum)-1] & 0x0f
	binCode := (uint32(sum[offset])&0x7f)<<24 |
		(uint32(sum[offset+1])&0xff)<<16 |
		(uint32(sum[offset+2])&0xff)<<8 |
		(uint32(sum[offset+3]) & 0xff)
	mod := uint32(1)
	for i := 0; i < totpDigits; i++ {
		mod *= 10
	}
	code = fmt.Sprintf("%0*d", totpDigits, binCode%mod)
	remainingMs = (totpPeriod - t.Unix()%totpPeriod) * 1000
	return code, totpPeriod, remainingMs
}
