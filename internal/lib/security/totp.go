package security

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// RFC 6238 defaults for the SHA-1 algorithm: 30-second steps and 6 digits.
// TOTPSecretBytes is RFC 4226's recommended 160-bit secret length.
const (
	TOTPPeriod      = 30
	TOTPDigits      = 6
	TOTPSecretBytes = 20
)

// totpEncoding is unpadded uppercase Base32, the canonical alphabet used by
// authenticator apps when a secret is entered by hand.
var totpEncoding = base32.StdEncoding.WithPadding(base32.NoPadding)

// GenerateTOTPSecret returns a fresh 20-byte CSPRNG secret encoded as
// unpadded uppercase Base32.
func GenerateTOTPSecret() (string, error) {
	raw := make([]byte, TOTPSecretBytes)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	return totpEncoding.EncodeToString(raw), nil
}

// normalizeTOTPSecret defensively accepts padded or spaced Base32 input and
// always decodes from the canonical uppercase unpadded form.
func normalizeTOTPSecret(secret string) ([]byte, error) {
	cleaned := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(secret), " ", ""), "=", ""))
	return totpEncoding.DecodeString(cleaned)
}

// FormatTOTPAuthURI renders the otpauth:// enrollment URI that authenticator
// apps scan as a QR code. RFC 6238 parameters are pinned to the SHA-1/6/30
// profile implemented here.
func FormatTOTPAuthURI(issuer, account, secret string) string {
	return "otpauth://totp/" + url.PathEscape(issuer) + ":" + url.PathEscape(account) +
		"?secret=" + secret + "&issuer=" + url.QueryEscape(issuer) +
		"&algorithm=SHA1&digits=6&period=30"
}

// GenerateTOTPCode computes the RFC 4226 HOTP value at the exact time step
// (RFC 6238: T = floor(unix_time / period)) and returns it zero-padded to
// TOTPDigits. The secret is normalized uppercase Base32.
func GenerateTOTPCode(secret string, step int64) (string, error) {
	key, err := normalizeTOTPSecret(secret)
	if err != nil {
		return "", err
	}
	if len(key) == 0 {
		return "", fmt.Errorf("TOTP 密钥不能为空")
	}
	var message [8]byte
	binary.BigEndian.PutUint64(message[:], uint64(step))
	mac := hmac.New(sha1.New, key)
	mac.Write(message[:])
	sum := mac.Sum(nil)
	// RFC 4226 dynamic truncation: the low nibble of the last byte selects the
	// 4-byte window, whose top bit is masked off before the digit reduction.
	offset := sum[len(sum)-1] & 0x0f
	value := (uint32(sum[offset])&0x7f)<<24 | uint32(sum[offset+1])<<16 | uint32(sum[offset+2])<<8 | uint32(sum[offset+3])
	const modulus = 10 * 10 * 10 * 10 * 10 * 10 // 10^TOTPDigits
	return fmt.Sprintf("%0*d", TOTPDigits, value%modulus), nil
}

// ValidateTOTP accepts a code generated within ±1 step (±30s clock skew) of
// now and returns the EXACT matched step. Callers must persist the returned
// step and reject later codes at or below it, so a skewed client cannot replay
// the same code across a step boundary.
func ValidateTOTP(secret, code string, now time.Time) (matchedStep int64, ok bool) {
	if len(code) != TOTPDigits {
		return 0, false
	}
	for i := 0; i < len(code); i++ {
		if code[i] < '0' || code[i] > '9' {
			return 0, false
		}
	}
	currentStep := now.UTC().Unix() / TOTPPeriod
	for _, step := range []int64{currentStep - 1, currentStep, currentStep + 1} {
		expected, err := GenerateTOTPCode(secret, step)
		if err != nil {
			return 0, false
		}
		if subtle.ConstantTimeCompare([]byte(expected), []byte(code)) == 1 {
			return step, true
		}
	}
	return 0, false
}
