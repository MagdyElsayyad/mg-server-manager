package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"

	"servergate/internal/auth"
	"servergate/internal/store"
)

const testPass = "test-password-123"

// tfaRig is a test server whose clock for codes stands still until moved.
type tfaRig struct {
	t   *testing.T
	h   http.Handler
	s   *Server
	now time.Time
}

func newTFARig(t *testing.T) *tfaRig {
	h, s := newTestServer(t)
	hash, err := bcrypt.GenerateFromPassword([]byte(testPass), bcrypt.MinCost) // many sign-ins: keep them quick
	if err != nil {
		t.Fatal(err)
	}
	_ = s.st.Update(func(st *store.State) error { st.Users[0].PassHash = string(hash); return nil })
	r := &tfaRig{t: t, h: h, s: s, now: time.Unix(1_800_000_000, 0)}
	s.tfa.clock = func() time.Time { return r.now }
	return r
}

type tfaAnswer struct {
	code   int
	cookie *http.Cookie
	body   struct {
		Error         string   `json:"error"`
		NeedCode      bool     `json:"needCode"`
		Secret        string   `json:"secret"`
		URI           string   `json:"uri"`
		RecoveryCodes []string `json:"recoveryCodes"`
		TwoFactor     *bool    `json:"twoFactor"`
		RecoveryLeft  int      `json:"recoveryLeft"`
	}
	raw string
}

func (r *tfaRig) call(from string, c *http.Cookie, method, path string, body map[string]string) tfaAnswer {
	r.t.Helper()
	b, _ := json.Marshal(body)
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.RemoteAddr = from + ":1234"
	req.Host = "gate.example.com:7070"
	req.Header.Set("X-Gate", "1")
	if c != nil {
		req.AddCookie(c)
	}
	rec := httptest.NewRecorder()
	r.h.ServeHTTP(rec, req)
	a := tfaAnswer{code: rec.Code, raw: rec.Body.String()}
	_ = json.Unmarshal(rec.Body.Bytes(), &a.body)
	if cs := rec.Result().Cookies(); len(cs) > 0 {
		a.cookie = cs[0]
	}
	return a
}

func (r *tfaRig) signIn(from, password, code string) tfaAnswer {
	return r.call(from, nil, "POST", "/api/login", map[string]string{"username": "admin", "password": password, "code": code})
}

// code returns the app's current code, after moving to a time step not used before.
func (r *tfaRig) code(secret string) string {
	r.now = r.now.Add(30 * time.Second)
	c, err := auth.TOTPCode(secret, auth.TOTPStep(r.now))
	if err != nil {
		r.t.Fatal(err)
	}
	return c
}

// wrong returns a code that is not valid now.
func (r *tfaRig) wrong(secret string) string {
	step := auth.TOTPStep(r.now)
	valid := map[string]bool{}
	for i := int64(-1); i <= 1; i++ {
		c, _ := auth.TOTPCode(secret, step+i)
		valid[c] = true
	}
	for i := 0; ; i++ {
		if c := fmt.Sprintf("%06d", i); !valid[c] {
			return c
		}
	}
}

// enable turns two-factor on and returns the session, the secret and recovery codes.
func (r *tfaRig) enable() (*http.Cookie, string, []string) {
	r.t.Helper()
	c := r.signIn("203.0.113.1", testPass, "").cookie
	if c == nil {
		r.t.Fatal("no session")
	}
	a := r.call("203.0.113.1", c, "POST", "/api/2fa/setup", map[string]string{"password": testPass})
	if a.code != 200 || a.body.Secret == "" {
		r.t.Fatalf("setup: %d %s", a.code, a.raw)
	}
	b := r.call("203.0.113.1", c, "POST", "/api/2fa/enable", map[string]string{"code": r.code(a.body.Secret)})
	if b.code != 200 || len(b.body.RecoveryCodes) != 10 {
		r.t.Fatalf("enable: %d %s", b.code, b.raw)
	}
	return c, a.body.Secret, b.body.RecoveryCodes
}

// dataDir moves the state to a folder the test knows, and returns that folder.
func (r *tfaRig) dataDir() string {
	r.t.Helper()
	dir := r.t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		r.t.Fatal(err)
	}
	_ = st.Update(func(s *store.State) error { *s = r.s.st.Snapshot(); return nil })
	r.s.st = st
	return dir
}

func (r *tfaRig) totp() *store.TOTP { return r.s.st.Snapshot().Users[0].TOTP }

func TestTwoFactorEnable(t *testing.T) {
	r := newTFARig(t)
	other := r.signIn("203.0.113.2", testPass, "").cookie
	c := r.signIn("203.0.113.1", testPass, "").cookie
	post := func(path string, body map[string]string) tfaAnswer {
		t.Helper()
		return r.call("203.0.113.1", c, "POST", path, body)
	}
	if a := r.call("203.0.113.1", nil, "POST", "/api/2fa/setup", map[string]string{"password": testPass}); a.code != 401 {
		t.Fatalf("setup without a session: %d", a.code)
	}
	if a := post("/api/2fa/enable", map[string]string{"code": "123456"}); a.code != http.StatusConflict {
		t.Fatalf("enable before setup: %d", a.code)
	}
	if a := post("/api/2fa/setup", map[string]string{"password": "wrong-password-1"}); a.code != 403 || a.body.Secret != "" {
		t.Fatalf("setup with a wrong password: %d %s", a.code, a.raw)
	}
	a := post("/api/2fa/setup", map[string]string{"password": testPass})
	if a.code != 200 || !strings.Contains(a.body.URI, "admin@gate.example.com?secret="+a.body.Secret) {
		t.Fatalf("setup: %d %s", a.code, a.raw)
	}
	if b := post("/api/2fa/enable", map[string]string{"code": r.wrong(a.body.Secret)}); b.code != 400 || r.totp() != nil {
		t.Fatalf("a wrong code: %d, on: %v", b.code, r.totp() != nil)
	}
	// Starting again replaces the secret: codes of the first one are worth nothing.
	b := post("/api/2fa/setup", map[string]string{"password": testPass})
	if x := post("/api/2fa/enable", map[string]string{"code": r.code(a.body.Secret)}); x.code != 400 || r.totp() != nil {
		t.Fatalf("code of the replaced secret: %d", x.code)
	}
	code := r.code(b.body.Secret)
	x := post("/api/2fa/enable", map[string]string{"code": code})
	if x.code != 200 || len(x.body.RecoveryCodes) != 10 || r.totp() == nil {
		t.Fatalf("enable: %d %s", x.code, x.raw)
	}
	saved, _ := json.Marshal(r.s.st.Snapshot())
	for _, rc := range x.body.RecoveryCodes {
		if strings.Contains(string(saved), rc) || strings.Contains(string(saved), strings.ReplaceAll(rc, "-", "")) {
			t.Fatal("a recovery code is stored in the clear")
		}
	}

	// Only the session that did it is left, and it hears that two-factor is on.
	if a := r.call("203.0.113.2", other, "GET", "/api/servers", nil); a.code != 401 {
		t.Fatalf("another session after enabling: %d", a.code)
	}
	ss := r.call("203.0.113.1", c, "GET", "/api/session", nil)
	if ss.body.TwoFactor == nil || !*ss.body.TwoFactor || ss.body.RecoveryLeft != 10 || strings.Contains(ss.raw, b.body.Secret) {
		t.Fatalf("session: %s", ss.raw)
	}
	if ss := r.call("203.0.113.9", nil, "GET", "/api/session", nil); ss.body.TwoFactor != nil {
		t.Fatalf("a stranger learns about two-factor: %s", ss.raw)
	}
	if a := post("/api/2fa/setup", map[string]string{"password": testPass}); a.code != http.StatusConflict || a.body.Secret != "" {
		t.Fatalf("setup while on: %d %s", a.code, a.raw)
	}
	// The code that turned it on is spent too.
	if a := r.signIn("203.0.113.3", testPass, code); a.code != 401 || a.cookie != nil {
		t.Fatalf("the set-up code signed in: %d", a.code)
	}
}

func TestTwoFactorSetupEnds(t *testing.T) {
	r := newTFARig(t)
	c := r.signIn("203.0.113.1", testPass, "").cookie
	setup := func() string {
		t.Helper()
		a := r.call("203.0.113.1", c, "POST", "/api/2fa/setup", map[string]string{"password": testPass})
		if a.code != 200 {
			t.Fatalf("setup: %d %s", a.code, a.raw)
		}
		return a.body.Secret
	}
	enable := func(code string) int {
		return r.call("203.0.113.1", c, "POST", "/api/2fa/enable", map[string]string{"code": code}).code
	}
	secret := setup()
	r.now = r.now.Add(setupTime + time.Minute)
	if code := enable(r.code(secret)); code != http.StatusConflict {
		t.Fatalf("after the set-up expired: %d", code)
	}
	secret = setup()
	for range setupTries {
		enable(r.wrong(secret))
	}
	if code := enable(r.code(secret)); code != http.StatusConflict || r.totp() != nil {
		t.Fatalf("after %d wrong codes: %d", setupTries, code)
	}
}

func TestTwoFactorSignIn(t *testing.T) {
	r := newTFARig(t)
	_, secret, recovery := r.enable()

	// A wrong password gets the answer it always got, with or without a code.
	for _, code := range []string{"", r.code(secret), recovery[0]} {
		a := r.signIn("203.0.113.5", "wrong-password-1", code)
		if a.code != 401 || a.body.NeedCode || a.body.Error != "username or password is wrong" || a.cookie != nil {
			t.Fatalf("wrong password: %d %s", a.code, a.raw)
		}
	}
	// The right one without a code gets a question, not a session.
	if a := r.signIn("203.0.113.6", testPass, ""); a.code != 401 || !a.body.NeedCode || a.cookie != nil {
		t.Fatalf("no code: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.6", testPass, r.wrong(secret)); a.code != 401 || !a.body.NeedCode || a.cookie != nil || !strings.Contains(a.body.Error, "clocks") {
		t.Fatalf("wrong code: %d %s", a.code, a.raw)
	}
	code := r.code(secret)
	a := r.signIn("203.0.113.6", testPass, code)
	if a.code != 200 || a.cookie == nil {
		t.Fatalf("right code: %d %s", a.code, a.raw)
	}
	if x := r.call("203.0.113.6", a.cookie, "GET", "/api/servers", nil); x.code != 200 {
		t.Fatalf("the session does not work: %d", x.code)
	}
	if a := r.signIn("203.0.113.6", testPass, code); a.code != 401 || a.cookie != nil || !strings.Contains(a.body.Error, "already used") {
		t.Fatalf("replay: %d %s", a.code, a.raw)
	}

	// A recovery code goes in the same field and works once.
	if a := r.signIn("203.0.113.6", testPass, strings.ToUpper(recovery[0])); a.code != 200 || a.cookie == nil {
		t.Fatalf("recovery code: %d %s", a.code, a.raw)
	}
	if n := len(r.totp().Recovery); n != 9 {
		t.Fatalf("%d recovery codes left", n)
	}
	if a := r.signIn("203.0.113.6", testPass, recovery[0]); a.code != 401 || a.cookie != nil {
		t.Fatalf("recovery code again: %d", a.code)
	}
}

// A restart forgets what is in memory: only the saved step refuses the last code then.
func TestTwoFactorReplayAfterRestart(t *testing.T) {
	r := newTFARig(t)
	dir := r.dataDir()
	_, secret, _ := r.enable()
	code := r.code(secret)
	if a := r.signIn("203.0.113.6", testPass, code); a.code != 200 {
		t.Fatalf("right code: %d %s", a.code, a.raw)
	}
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	r.s.st, r.s.tfa = st, twoFactor{clock: r.s.tfa.clock}
	if a := r.signIn("203.0.113.6", testPass, code); a.code != 401 || a.cookie != nil || !strings.Contains(a.body.Error, "already used") {
		t.Fatalf("replay after a restart: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.6", testPass, r.code(secret)); a.code != 200 {
		t.Fatalf("the next code: %d %s", a.code, a.raw)
	}
}

// Two requests with the same code at the same time make one session.
func TestTwoFactorCodeOnceInParallel(t *testing.T) {
	r := newTFARig(t)
	_, secret, recovery := r.enable()
	for _, code := range []string{r.code(secret), recovery[0]} {
		var wg sync.WaitGroup
		var mu sync.Mutex
		ok := 0
		for i := range 6 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				if a := r.signIn(fmt.Sprintf("203.0.113.%d", 20+i), testPass, code); a.code == 200 {
					mu.Lock()
					ok++
					mu.Unlock()
				}
			}()
		}
		wg.Wait()
		if ok != 1 {
			t.Fatalf("%d sessions from one code", ok)
		}
	}
}

// Right passwords without a right code use up the address's tries like wrong ones.
func TestTwoFactorAddressLimit(t *testing.T) {
	r := newTFARig(t)
	_, secret, _ := r.enable()
	for i := range 8 {
		code := ""
		if i%2 == 1 {
			code = r.wrong(secret)
		}
		if a := r.signIn("203.0.113.7", testPass, code); a.code != 401 {
			t.Fatalf("attempt %d: %d", i, a.code)
		}
	}
	if a := r.signIn("203.0.113.7", testPass, r.code(secret)); a.code != http.StatusTooManyRequests || a.cookie != nil {
		t.Fatalf("after 8 failures: %d", a.code)
	}
	if a := r.signIn("203.0.113.8", testPass, r.code(secret)); a.code != 200 {
		t.Fatalf("another address: %d %s", a.code, a.raw)
	}
}

// Somebody who knows the password and has many addresses still gets few guesses, and
// somebody who does not know it cannot get the admin's codes refused.
func TestTwoFactorGuessLimit(t *testing.T) {
	r := newTFARig(t)
	_, secret, recovery := r.enable()
	addr := 0
	from := func() string { addr++; return fmt.Sprintf("198.51.100.%d", addr) }

	for range maxWrongCodes + 5 {
		r.signIn(from(), "wrong-password-1", r.wrong(secret))
	}
	if a := r.signIn(from(), testPass, r.code(secret)); a.code != 200 {
		t.Fatalf("a stranger locked the admin out: %d %s", a.code, a.raw)
	}

	for i := range maxWrongCodes {
		if a := r.signIn(from(), testPass, r.wrong(secret)); a.code != 401 {
			t.Fatalf("guess %d: %d", i, a.code)
		}
	}
	if a := r.signIn(from(), testPass, r.code(secret)); a.code != http.StatusTooManyRequests || a.cookie != nil || !a.body.NeedCode {
		t.Fatalf("after %d wrong codes: %d %s", maxWrongCodes, a.code, a.raw)
	}
	// Each further wrong code doubles the wait.
	r.now = r.now.Add(codeLock)
	if a := r.signIn(from(), testPass, r.wrong(secret)); a.code != 401 {
		t.Fatalf("after the wait: %d", a.code)
	}
	r.now = r.now.Add(codeLock + time.Minute)
	if a := r.signIn(from(), testPass, r.code(secret)); a.code != http.StatusTooManyRequests {
		t.Fatalf("the second wait is not longer: %d", a.code)
	}
	// The admin gets in with a recovery code, which ends the wait.
	if a := r.signIn(from(), testPass, recovery[0]); a.code != 200 {
		t.Fatalf("recovery code while codes are refused: %d %s", a.code, a.raw)
	}
	if a := r.signIn(from(), testPass, r.code(secret)); a.code != 200 {
		t.Fatalf("code after a good sign-in: %d %s", a.code, a.raw)
	}
	for n, want := range map[int]time.Duration{10: codeLock, 11: 2 * codeLock, 13: 8 * codeLock, 40: maxCodeLock, 1 << 30: maxCodeLock} {
		if got := lockTime(n); got != want {
			t.Errorf("lockTime(%d) = %s, want %s", n, got, want)
		}
	}
}

func TestTwoFactorNewCodesAndOff(t *testing.T) {
	r := newTFARig(t)
	c, secret, old := r.enable()
	post := func(path, password, code string) tfaAnswer {
		t.Helper()
		return r.call("203.0.113.1", c, "POST", path, map[string]string{"password": password, "code": code})
	}
	for _, path := range []string{"/api/2fa/recovery-codes", "/api/2fa/disable"} {
		if a := post(path, "wrong-password-1", r.code(secret)); a.code != 403 || a.body.NeedCode {
			t.Fatalf("%s, wrong password: %d %s", path, a.code, a.raw)
		}
		if a := post(path, testPass, ""); a.code != 403 || !a.body.NeedCode {
			t.Fatalf("%s, no code: %d %s", path, a.code, a.raw)
		}
		if a := post(path, testPass, r.wrong(secret)); a.code != 403 {
			t.Fatalf("%s, wrong code: %d", path, a.code)
		}
	}
	if x := r.totp(); x == nil || len(x.Recovery) != 10 {
		t.Fatalf("changed by a refused request: %+v", x)
	}
	a := post("/api/2fa/recovery-codes", testPass, r.code(secret))
	if a.code != 200 || len(a.body.RecoveryCodes) != 10 {
		t.Fatalf("new codes: %d %s", a.code, a.raw)
	}
	if x := r.signIn("203.0.113.2", testPass, old[0]); x.code != 401 {
		t.Fatalf("a replaced recovery code: %d", x.code)
	}
	if x := r.signIn("203.0.113.2", testPass, a.body.RecoveryCodes[0]); x.code != 200 {
		t.Fatalf("a new recovery code: %d", x.code)
	}

	if a := post("/api/2fa/disable", testPass, r.code(secret)); a.code != 200 || r.totp() != nil {
		t.Fatalf("turn off: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.2", testPass, ""); a.code != 200 {
		t.Fatalf("sign-in once off: %d", a.code)
	}
	if a := post("/api/2fa/recovery-codes", testPass, ""); a.code != http.StatusConflict {
		t.Fatalf("new codes while off: %d", a.code)
	}

	// On again with a new secret: the old one's codes are worth nothing.
	_, fresh, _ := r.enable()
	if a := r.signIn("203.0.113.2", testPass, r.code(secret)); fresh == secret || a.code != 401 {
		t.Fatalf("code of the old secret: %d", a.code)
	}
	if a := r.signIn("203.0.113.2", testPass, r.code(fresh)); a.code != 200 {
		t.Fatalf("code of the new secret: %d %s", a.code, a.raw)
	}
}

// A stolen session cannot be used to guess the password through the settings.
func TestTwoFactorSettingsLimit(t *testing.T) {
	r := newTFARig(t)
	c, secret, _ := r.enable()
	post := func(path, password, code string) int {
		return r.call("203.0.113.1", c, "POST", path, map[string]string{"password": password, "code": code}).code
	}
	for i := range 8 {
		if code := post("/api/2fa/disable", "wrong-password-1", ""); code != 403 {
			t.Fatalf("attempt %d: %d", i, code)
		}
	}
	for _, path := range []string{"/api/2fa/disable", "/api/2fa/recovery-codes"} {
		if code := post(path, testPass, r.code(secret)); code != http.StatusTooManyRequests {
			t.Fatalf("%s after 8 wrong passwords: %d", path, code)
		}
	}
	if r.totp() == nil {
		t.Fatal("two-factor was turned off")
	}
}

// Somebody with a session and the password cannot guess codes there either: the right
// password alone must not clear the count.
func TestTwoFactorSettingsCodeLimit(t *testing.T) {
	for _, path := range []string{"/api/2fa/disable", "/api/2fa/recovery-codes", "/api/backup"} {
		r := newTFARig(t)
		c, secret, _ := r.enable()
		post := func(code string) tfaAnswer {
			return r.call("203.0.113.1", c, "POST", path,
				map[string]string{"password": testPass, "passphrase": "correct horse battery", "code": code})
		}
		for i := range 8 {
			// Not 6 digits, so the limit across addresses stays out of it.
			if a := post("bad-code"); a.code != 403 || !a.body.NeedCode {
				t.Fatalf("%s, attempt %d: %d %s", path, i, a.code, a.raw)
			}
		}
		if a := post(r.code(secret)); a.code != http.StatusTooManyRequests || a.body.NeedCode {
			t.Fatalf("%s after 8 wrong codes: %d %s", path, a.code, a.raw)
		}
		if x := r.totp(); x == nil || len(x.Recovery) != 10 {
			t.Fatalf("%s changed two-factor: %+v", path, x)
		}
	}
}

func TestTwoFactorBackup(t *testing.T) {
	r := newTFARig(t)
	c, secret, _ := r.enable()
	backup := func(code string) tfaAnswer {
		return r.call("203.0.113.1", c, "POST", "/api/backup",
			map[string]string{"password": testPass, "passphrase": "correct horse battery", "code": code})
	}
	for _, code := range []string{"", r.wrong(secret)} {
		if a := backup(code); a.code != 403 || !a.body.NeedCode || strings.Contains(a.raw, `"file"`) {
			t.Fatalf("backup with code %q: %d %s", code, a.code, a.raw)
		}
	}
	a := backup(r.code(secret))
	if a.code != 200 {
		t.Fatalf("backup: %d %s", a.code, a.raw)
	}
	var dl struct{ File json.RawMessage }
	_ = json.Unmarshal([]byte(a.raw), &dl)
	plain, err := openBackup(dl.File, "correct horse battery")
	if err != nil || strings.Contains(string(plain), secret) || strings.Contains(string(plain), "totp") {
		t.Fatalf("the backup carries the second factor (%v)", err)
	}
}

// The running gate honours reset-2fa at the next sign-in with the right password.
func TestTwoFactorReset(t *testing.T) {
	r := newTFARig(t)
	dir := r.dataDir()
	_, secret, _ := r.enable()
	for range maxWrongCodes {
		r.signIn("203.0.113.1", testPass, r.wrong(secret))
		r.s.limiter.Reset("203.0.113.1")
	}
	if err := store.RequestTOTPReset(dir); err != nil {
		t.Fatal(err)
	}
	if a := r.signIn("203.0.113.3", "wrong-password-1", ""); a.code != 401 || a.cookie != nil {
		t.Fatalf("wrong password after a reset: %d", a.code)
	}
	if a := r.signIn("203.0.113.3", testPass, ""); a.code != 200 || a.cookie == nil || r.totp() != nil {
		t.Fatalf("sign-in after a reset: %d %s", a.code, a.raw)
	}
	if e, _ := os.ReadDir(dir); len(e) != 1 {
		t.Fatalf("the marker is still there: %v", e)
	}

	// A request made while two-factor was off does not turn it off later.
	if err := store.RequestTOTPReset(dir); err != nil {
		t.Fatal(err)
	}
	c := r.signIn("203.0.113.1", testPass, "").cookie
	a := r.call("203.0.113.1", c, "POST", "/api/2fa/setup", map[string]string{"password": testPass})
	_ = store.RequestTOTPReset(dir)
	if b := r.call("203.0.113.1", c, "POST", "/api/2fa/enable", map[string]string{"code": r.code(a.body.Secret)}); b.code != 200 {
		t.Fatalf("enable: %d %s", b.code, b.raw)
	}
	if a := r.signIn("203.0.113.3", testPass, ""); a.code != 401 || r.totp() == nil {
		t.Fatalf("an old reset request turned it off: %d", a.code)
	}
}

// With a full disk the state cannot be saved. The admin still gets in with the app,
// each code still works once, and a recovery code is refused rather than reusable. A
// reset asked for with reset-2fa waits, and the answer says why.
func TestTwoFactorWithoutDisk(t *testing.T) {
	if os.Getuid() == 0 {
		t.Skip("root writes to read-only folders")
	}
	r := newTFARig(t)
	dir := r.dataDir()
	_, secret, recovery := r.enable()
	if err := os.Chmod(dir, 0o500); err != nil {
		t.Fatal(err)
	}
	defer os.Chmod(dir, 0o700)
	code := r.code(secret)
	if a := r.signIn("203.0.113.3", testPass, code); a.code != 200 {
		t.Fatalf("code: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.3", testPass, code); a.code != 401 {
		t.Fatalf("replay: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.3", testPass, recovery[0]); a.code != 500 || a.cookie != nil {
		t.Fatalf("recovery code: %d %s", a.code, a.raw)
	}

	if a := r.signIn("203.0.113.4", testPass, ""); a.code != 401 || strings.Contains(a.body.Error, "reset-2fa") {
		t.Fatalf("no code, no reset asked for: %d %s", a.code, a.raw)
	}
	_ = os.Chmod(dir, 0o700)
	if err := store.RequestTOTPReset(dir); err != nil {
		t.Fatal(err)
	}
	_ = os.Chmod(dir, 0o500)
	for _, bad := range []string{"", r.wrong(secret)} {
		a := r.signIn("203.0.113.4", testPass, bad)
		if a.code != 500 || a.cookie != nil || !a.body.NeedCode || !strings.Contains(a.body.Error, "reset-2fa request could not be saved") || strings.Contains(a.raw, dir) {
			t.Fatalf("reset that cannot be saved, code %q: %d %s", bad, a.code, a.raw)
		}
	}
	if a := r.signIn("203.0.113.4", "wrong-password-1", ""); a.code != 401 || a.body.Error != "username or password is wrong" {
		t.Fatalf("a stranger learns about the reset: %d %s", a.code, a.raw)
	}
	if a := r.signIn("203.0.113.4", testPass, r.code(secret)); a.code != 200 {
		t.Fatalf("code while the reset waits: %d %s", a.code, a.raw)
	}
	_ = os.Chmod(dir, 0o700)
	if a := r.signIn("203.0.113.4", testPass, ""); a.code != 200 || r.totp() != nil {
		t.Fatalf("once there is space: %d %s", a.code, a.raw)
	}
}

func TestTwoFactorNotLogged(t *testing.T) {
	var buf bytes.Buffer
	log.SetOutput(&buf)
	defer log.SetOutput(os.Stderr)
	r := newTFARig(t)
	c, secret, recovery := r.enable()
	code, bad := r.code(secret), r.wrong(secret)
	r.signIn("203.0.113.3", testPass, bad)
	r.signIn("203.0.113.3", testPass, code)
	r.signIn("203.0.113.3", testPass, recovery[0])
	r.signIn("203.0.113.3", testPass, "not-a-recovery-code")
	off := r.call("203.0.113.1", c, "POST", "/api/2fa/disable", map[string]string{"password": testPass, "code": r.code(secret)})
	if off.code != 200 {
		t.Fatalf("turn off: %d", off.code)
	}
	out := buf.String()
	for _, s := range []string{secret, code, bad, recovery[0], strings.ReplaceAll(recovery[0], "-", ""), "not-a-recovery", testPass} {
		if strings.Contains(out, s) {
			t.Errorf("the log holds %q", s)
		}
	}
	for _, s := range []string{"turned two-factor sign-in on", "used a recovery code, 9 left", "wrong two-factor code", "turned two-factor sign-in off"} {
		if !strings.Contains(out, s) {
			t.Errorf("the log does not say %q", s)
		}
	}
}
