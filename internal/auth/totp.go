package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"net/url"
	"strings"
	"time"
)

// Time-based codes as in RFC 6238, with the values every authenticator app uses:
// SHA-1, 6 digits, a new code every 30 seconds.
const (
	totpPeriod = 30
	totpDigits = 6
	totpWindow = 1 // steps accepted before and after the current one, for clocks that differ
)

var (
	ErrCodeWrong = errors.New("the code is wrong")
	ErrCodeUsed  = errors.New("this code was already used: wait for the next one")
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// NewTOTPSecret returns 160 random bits in base32, the form apps accept by hand.
func NewTOTPSecret() string { return b32.EncodeToString(randomBytes(20)) }

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

// TOTPStep is the number of the 30-second step t falls in.
func TOTPStep(t time.Time) int64 { return t.Unix() / totpPeriod }

// TOTPCode returns the code of one time step.
func TOTPCode(secret string, step int64) (string, error) {
	key, err := b32.DecodeString(secret)
	if err != nil || len(key) == 0 {
		return "", errors.New("the saved two-factor secret is not usable")
	}
	mac := hmac.New(sha1.New, key)
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	mac.Write(msg[:])
	sum := mac.Sum(nil)
	n := binary.BigEndian.Uint32(sum[sum[len(sum)-1]&0xf:]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, n%1_000_000), nil
}

// CheckTOTP returns the step code belongs to. A code of step last or older is refused,
// so a code seen over a shoulder or on the wire works for nobody else.
func CheckTOTP(secret, code string, now time.Time, last int64) (int64, error) {
	cur := TOTPStep(now)
	if last > cur+totpWindow {
		// The server's clock was ahead when that code was used and is right now.
		// Without this, every code would count as spent until time catches up.
		last = 0
	}
	code = cleanCode(code)
	found := int64(-1)
	for step := cur - totpWindow; step <= cur+totpWindow; step++ {
		want, err := TOTPCode(secret, step)
		if err != nil {
			return 0, err
		}
		if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
			found = step
		}
	}
	if found < 0 {
		return 0, ErrCodeWrong
	}
	if found <= last {
		return 0, ErrCodeUsed
	}
	return found, nil
}

// LooksLikeTOTP tells a code of the app from a recovery code: both go in one field.
func LooksLikeTOTP(code string) bool {
	code = cleanCode(code)
	return len(code) == totpDigits && strings.Trim(code, "0123456789") == ""
}

// cleanCode drops what people add when they copy a code: spaces, dashes, capitals.
func cleanCode(s string) string {
	return strings.ToLower(strings.NewReplacer(" ", "", "-", "", "\t", "", "\n", "", "\r", "").Replace(s))
}

// TOTPURI is the otpauth link authenticator apps read from a QR code. Neither name may
// hold a colon: it separates them.
func TOTPURI(issuer, account, secret string) string {
	esc := func(s string) string { return url.PathEscape(strings.ReplaceAll(s, ":", " ")) }
	return "otpauth://totp/" + esc(issuer) + ":" + esc(account) + "?secret=" + secret + "&issuer=" + esc(issuer)
}

const recoveryCodes = 10

// NewRecoveryCodes returns codes to show once, and their hashes to keep. Each has 80
// random bits, far too many to guess, so a plain SHA-256 protects them.
func NewRecoveryCodes() (codes, hashes []string) {
	for range recoveryCodes {
		c := strings.ToLower(b32.EncodeToString(randomBytes(10)))
		codes = append(codes, c[:4]+"-"+c[4:8]+"-"+c[8:12]+"-"+c[12:])
		hashes = append(hashes, hashRecovery(c))
	}
	return codes, hashes
}

func hashRecovery(code string) string {
	h := sha256.Sum256([]byte(cleanCode(code)))
	return hex.EncodeToString(h[:])
}

// UseRecoveryCode returns the hashes left once code is spent, and whether it was one.
func UseRecoveryCode(hashes []string, code string) (left []string, ok bool) {
	want := []byte(hashRecovery(code))
	left = []string{}
	for _, h := range hashes {
		if subtle.ConstantTimeCompare([]byte(h), want) == 1 {
			ok = true
			continue
		}
		left = append(left, h)
	}
	return left, ok
}
