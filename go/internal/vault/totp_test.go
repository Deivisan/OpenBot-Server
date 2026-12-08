package vault

import (
	"testing"
	"time"
)

// RFC 6238 Appendix B test values (SHA1, 8 digits) for the ASCII secret
// "12345678901234567890".
func TestTOTP_RFC6238(t *testing.T) {
	key := []byte("12345678901234567890")
	cases := []struct {
		unix int64
		want string
	}{
		{59, "94287082"},
		{1111111109, "07081804"},
		{1111111111, "89005924"},
		{1234567890, "69279037"},
		{2000000000, "65353130"},
		{20000000000, "91608896"},
	}
	for _, tc := range cases {
		code, period, _ := totpAt(key, time.Unix(tc.unix, 0))
		if code != tc.want {
			t.Errorf("totpAt(%d) = %q, want %q", tc.unix, code, tc.want)
		}
		if period != 30 {
			t.Errorf("totpAt(%d) period = %d, want 30", tc.unix, period)
		}
	}
}

func TestDecodeBase32Secret(t *testing.T) {
	key, err := decodeBase32Secret("GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
	if err != nil {
		t.Fatalf("decode: %v", err)
	}
	if string(key) != "12345678901234567890" {
		t.Fatalf("decoded = %q, want 12345678901234567890", key)
	}
	// Lowercase and spaces are tolerated.
	key2, err := decodeBase32Secret("gezdgnbv gy3tqojq gezdgnbv gy3tqojq")
	if err != nil || string(key2) != "12345678901234567890" {
		t.Fatalf("decode tolerant = %q, %v", key2, err)
	}
	if _, err := decodeBase32Secret("!!!not-base32!!!"); err == nil {
		t.Fatalf("invalid secret: want an error")
	}
}
