package security

import (
	"strings"
	"testing"
	"time"
)

// rfc4226Secret is RFC 4226 Appendix D's 20-byte ASCII test secret
// ("12345678901234567890") in canonical unpadded uppercase Base32.
const rfc4226Secret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

// rfc4226Vectors are the ten official RFC 4226 Appendix D HOTP values for
// counters 0..9 — the 6-digit dynamic truncation the RFC publishes.
var rfc4226Vectors = []string{
	"755224", "287082", "359152", "969429", "338314",
	"254676", "287922", "162583", "399871", "520489",
}

// rfc6238Times are RFC 6238 Appendix B SHA-1 test times. The official vectors
// are 8-digit; re-deriving the 6-digit form of the same dynamic truncation
// (value % 10^6, zero padded) yields these codes, cross-checked against an
// independent reference implementation.
var rfc6238Cases = []struct {
	unixTime int64
	code     string
}{
	{59, "287082"},
	{1111111109, "081804"},
	{1111111111, "050471"},
	{1234567890, "005924"},
	{2000000000, "279037"},
	{20000000000, "353130"},
}

func TestGenerateTOTPCodeMatchesRFC4226Vectors(t *testing.T) {
	for counter, expected := range rfc4226Vectors {
		code, err := GenerateTOTPCode(rfc4226Secret, int64(counter))
		if err != nil {
			t.Fatalf("counter %d: %v", counter, err)
		}
		if code != expected {
			t.Fatalf("RFC 4226 vector %d: got %s, want %s", counter, code, expected)
		}
	}
}

func TestGenerateTOTPCodeMatchesRFC6238TimeSteps(t *testing.T) {
	for _, tc := range rfc6238Cases {
		code, err := GenerateTOTPCode(rfc4226Secret, tc.unixTime/TOTPPeriod)
		if err != nil {
			t.Fatalf("T=%d: %v", tc.unixTime, err)
		}
		if code != tc.code {
			t.Fatalf("RFC 6238 T=%d: got %s, want %s", tc.unixTime, code, tc.code)
		}
	}
}

func TestGenerateTOTPCodeAcceptsDefensiveBase32Forms(t *testing.T) {
	canonical, err := GenerateTOTPCode(rfc4226Secret, 0)
	if err != nil {
		t.Fatal(err)
	}
	for _, variant := range []string{
		strings.ToLower(rfc4226Secret),
		rfc4226Secret + "====", // re-added padding
		" " + rfc4226Secret[:8] + " " + rfc4226Secret[8:] + " ",
	} {
		code, err := GenerateTOTPCode(variant, 0)
		if err != nil {
			t.Fatalf("variant %q: %v", variant, err)
		}
		if code != canonical {
			t.Fatalf("variant %q produced %s, want %s", variant, code, canonical)
		}
	}
	if _, err := GenerateTOTPCode("not-base32!!", 0); err == nil {
		t.Fatal("invalid Base32 secret must be rejected")
	}
	if _, err := GenerateTOTPCode("", 0); err == nil {
		t.Fatal("empty secret must be rejected")
	}
}

func TestGenerateTOTPSecretFormat(t *testing.T) {
	seen := make(map[string]bool)
	for i := 0; i < 50; i++ {
		secret, err := GenerateTOTPSecret()
		if err != nil {
			t.Fatal(err)
		}
		if len(secret) != 32 { // 20 bytes → ceil(160/5) Base32 chars, unpadded
			t.Fatalf("secret length %d: %q", len(secret), secret)
		}
		if strings.ContainsAny(secret, "=+/ \n") || strings.ToUpper(secret) != secret {
			t.Fatalf("secret must be unpadded uppercase Base32: %q", secret)
		}
		if seen[secret] {
			t.Fatalf("secret repeated across generations: %q", secret)
		}
		seen[secret] = true
		if _, err := GenerateTOTPCode(secret, 0); err != nil {
			t.Fatalf("generated secret must decode: %v", err)
		}
	}
}

func TestFormatTOTPAuthURI(t *testing.T) {
	uri := FormatTOTPAuthURI("Yumme 控制台", "admin@example.com", "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ")
	expected := "otpauth://totp/Yumme%20%E6%8E%A7%E5%88%B6%E5%8F%B0:admin@example.com?secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ&issuer=Yumme+%E6%8E%A7%E5%88%B6%E5%8F%B0&algorithm=SHA1&digits=6&period=30"
	if uri != expected {
		t.Fatalf("uri=%s\nwant=%s", uri, expected)
	}
	// Path separators in the label must not split the issuer/account pair.
	uri = FormatTOTPAuthURI("acme/corp", "user/one", "ABC")
	if !strings.HasPrefix(uri, "otpauth://totp/acme%2Fcorp:user%2Fone?") {
		t.Fatalf("path segment escaping failed: %s", uri)
	}
	// The query issuer must always be form-escaped.
	if !strings.Contains(uri, "&issuer=acme%2Fcorp&") {
		t.Fatalf("query issuer escaping failed: %s", uri)
	}
}

func TestValidateTOTPSkewWindowAndExactStep(t *testing.T) {
	now := time.Unix(1111111111, 0).UTC() // step 37037037
	// t-1, t, t+1 all match and return their exact step.
	for _, tc := range []struct {
		offset int64
	}{
		{-1}, {0}, {1},
	} {
		step := now.Unix()/TOTPPeriod + tc.offset
		code, err := GenerateTOTPCode(rfc4226Secret, step)
		if err != nil {
			t.Fatal(err)
		}
		matched, ok := ValidateTOTP(rfc4226Secret, code, now)
		if !ok || matched != step {
			t.Fatalf("offset %d: matchedStep=%d ok=%v, want %d true", tc.offset, matched, ok, step)
		}
	}
	// Codes from outside the ±1 window are rejected, including RFC 6238
	// vectors of adjacent-but-out-of-range steps.
	for _, offset := range []int64{-2, 2, -5, 5} {
		step := now.Unix()/TOTPPeriod + offset
		code, err := GenerateTOTPCode(rfc4226Secret, step)
		if err != nil {
			t.Fatal(err)
		}
		if matched, ok := ValidateTOTP(rfc4226Secret, code, now); ok {
			t.Fatalf("offset %d accepted with matchedStep=%d", offset, matched)
		}
	}
	// Timezone influence: a non-UTC location must produce the same result.
	local := time.FixedZone("test", 8*3600)
	if matched, ok := ValidateTOTP(rfc4226Secret, "287082", time.Unix(59, 0).In(local)); !ok || matched != 1 {
		t.Fatalf("non-UTC clock failed: matchedStep=%d ok=%v", matched, ok)
	}
}

func TestValidateTOTPRejectsMalformedCodes(t *testing.T) {
	now := time.Unix(1111111111, 0).UTC()
	for _, code := range []string{
		"", "12345", "1234567", "abcdef", "12345a", "12 456", "１２３４５６",
		"123456\n", "-12345", "+12345",
	} {
		if matched, ok := ValidateTOTP(rfc4226Secret, code, now); ok {
			t.Fatalf("malformed code %q accepted with step %d", code, matched)
		}
	}
	// A valid code is still accepted after malformed attempts.
	if _, ok := ValidateTOTP(rfc4226Secret, "050471", now); !ok {
		t.Fatal("valid code rejected after malformed attempts")
	}
	// An invalid secret fails closed even for a well-formed code.
	if _, ok := ValidateTOTP("!!invalid!!", "050471", now); ok {
		t.Fatal("invalid secret must not validate any code")
	}
}
