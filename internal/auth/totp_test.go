package auth

import (
	"errors"
	"net/url"
	"strings"
	"testing"
	"time"
)

// rfcSecret is the SHA-1 key of RFC 6238 appendix B, "12345678901234567890".
const rfcSecret = "GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ"

// TestTOTPVectors: the RFC lists 8-digit codes; a 6-digit code is their last six digits.
func TestTOTPVectors(t *testing.T) {
	for sec, want := range map[int64]string{
		59:          "94287082",
		1111111109:  "07081804",
		1111111111:  "14050471",
		1234567890:  "89005924",
		2000000000:  "69279037",
		20000000000: "65353130",
	} {
		got, err := TOTPCode(rfcSecret, TOTPStep(time.Unix(sec, 0)))
		if err != nil || got != want[2:] {
			t.Errorf("T=%d: got %q (%v), want %q", sec, got, err, want[2:])
		}
	}
}

func TestCheckTOTP(t *testing.T) {
	now := time.Unix(1234567890, 0)
	cur := TOTPStep(now)
	code := func(step int64) string { c, _ := TOTPCode(rfcSecret, step); return c }

	for _, d := range []int64{-1, 0, 1} {
		if step, err := CheckTOTP(rfcSecret, code(cur+d), now, 0); err != nil || step != cur+d {
			t.Errorf("step %+d: %d %v", d, step-cur, err)
		}
	}
	for _, d := range []int64{-2, 2} {
		if _, err := CheckTOTP(rfcSecret, code(cur+d), now, 0); !errors.Is(err, ErrCodeWrong) {
			t.Errorf("step %+d accepted: %v", d, err)
		}
	}
	if _, err := CheckTOTP(rfcSecret, " "+code(cur)[:3]+" "+code(cur)[3:], now, 0); err != nil {
		t.Errorf("code with spaces: %v", err)
	}
	// A code is spent, and so is every older one.
	for _, d := range []int64{-1, 0} {
		if _, err := CheckTOTP(rfcSecret, code(cur+d), now, cur); !errors.Is(err, ErrCodeUsed) {
			t.Errorf("replay of step %+d: %v", d, err)
		}
	}
	if _, err := CheckTOTP(rfcSecret, code(cur+1), now, cur); err != nil {
		t.Errorf("the next code: %v", err)
	}
	// The clock was a year ahead at the last sign-in and has been put right since.
	if _, err := CheckTOTP(rfcSecret, code(cur), now, cur+365*24*120); err != nil {
		t.Errorf("after the clock went back: %v", err)
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, err := CheckTOTP(rfcSecret, bad, now, 0); !errors.Is(err, ErrCodeWrong) {
			t.Errorf("%q: %v", bad, err)
		}
	}
	if _, err := CheckTOTP("", "123456", now, 0); err == nil || errors.Is(err, ErrCodeWrong) {
		t.Errorf("no secret: %v", err)
	}
}

func TestTOTPSecretAndURI(t *testing.T) {
	a, b := NewTOTPSecret(), NewTOTPSecret()
	if len(a) != 32 || a == b { // 160 bits, 5 per character
		t.Fatalf("secrets %q %q", a, b)
	}
	u, err := url.Parse(TOTPURI("MG Server Gate", "admin@gate.example.com", a))
	if err != nil {
		t.Fatal(err)
	}
	if u.Scheme != "otpauth" || u.Host != "totp" || u.Path != "/MG Server Gate:admin@gate.example.com" ||
		u.Query().Get("secret") != a || u.Query().Get("issuer") != "MG Server Gate" || strings.Contains(u.String(), "+") {
		t.Fatalf("uri %s", u)
	}
	if uri := TOTPURI("X", "admin@::1", a); strings.Count(uri, ":") != 2 { // otpauth: and the separator
		t.Fatalf("colon in a name: %s", uri)
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, hashes := NewRecoveryCodes()
	if len(codes) != 10 || len(hashes) != 10 {
		t.Fatalf("%d codes, %d hashes", len(codes), len(hashes))
	}
	seen := map[string]bool{}
	for i, c := range codes {
		if len(c) != 19 || seen[c] || LooksLikeTOTP(c) || strings.Contains(strings.Join(hashes, " "), c) {
			t.Fatalf("code %d: %q", i, c)
		}
		seen[c] = true
	}
	// Typed without dashes and in capitals, it still works, once.
	left, ok := UseRecoveryCode(hashes, strings.ToUpper(strings.ReplaceAll(codes[3], "-", " ")))
	if !ok || len(left) != 9 {
		t.Fatalf("use: %v, %d left", ok, len(left))
	}
	if _, ok := UseRecoveryCode(left, codes[3]); ok {
		t.Fatal("a recovery code worked twice")
	}
	if left, ok := UseRecoveryCode(left, codes[4]); !ok || len(left) != 8 {
		t.Fatalf("another code: %v, %d left", ok, len(left))
	}
	if _, ok := UseRecoveryCode(hashes, ""); ok {
		t.Fatal("empty code accepted")
	}
}
