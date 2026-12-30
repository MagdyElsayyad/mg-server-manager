package server

import (
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"sync"
	"time"

	"servergate/internal/auth"
	"servergate/internal/store"
)

// ---- two-factor sign-in --------------------------------------------------------

const (
	// After maxWrongCodes wrong codes in a row, from any address, codes of the app are
	// refused for codeLock, and twice as long after every further wrong one, up to
	// maxCodeLock. Only somebody who knows the password gets this far, so a stranger
	// cannot lock the admin out, and somebody who does know it is soon down to one
	// guess a day. Recovery codes, which cannot be guessed, always work.
	maxWrongCodes = 10
	codeLock      = 15 * time.Minute
	maxCodeLock   = 24 * time.Hour

	setupTime  = 15 * time.Minute // to scan the QR code and confirm
	setupTries = 10

	twoFactorIssuer = "MG Server Gate"
)

// twoFactor is what the gate remembers of codes between requests. The gate has one
// admin account, so one set of counters is enough. The zero value is ready to use.
type twoFactor struct {
	mu    sync.Mutex // held while a code is checked and spent, so it works once
	last  int64      // last accepted step, also when it could not be saved
	wrong int        // wrong codes since the last right one
	until time.Time  // codes of the app are refused until then
	setup struct {   // turning it on: shown to the admin, not confirmed yet
		user, secret string
		expires      time.Time
		tries        int
	}
	clock func() time.Time // tests set it
}

func (t *twoFactor) now() time.Time {
	if t.clock != nil {
		return t.clock()
	}
	return time.Now()
}

// writeNeedCode refuses a request for its code; needCode makes the UI ask for one.
func writeNeedCode(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"error": msg, "needCode": true})
}

// passCode checks the second factor of a user whose password was right, and answers the
// request itself when it is refused, with the given status. With two-factor off every
// code passes. then runs before anybody can turn two-factor on, so no session made
// without a code outlives that.
func (s *Server) passCode(w http.ResponseWriter, name, code string, refused int, then func()) bool {
	status, msg := s.checkCode(name, code, refused, then)
	if status != 0 {
		writeNeedCode(w, status, msg)
	}
	return status == 0
}

func (s *Server) checkCode(name, code string, refused int, then func()) (int, string) {
	t := &s.tfa
	t.mu.Lock()
	defer t.mu.Unlock()
	done, resetErr := s.st.HonourTOTPReset()
	if resetErr != nil {
		log.Printf("auth: two-factor reset: %v", resetErr)
	} else if done {
		t.wrong, t.until = 0, time.Time{}
		log.Printf("auth: two-factor sign-in turned off by the reset-2fa command")
	}
	snap := s.st.Snapshot()
	u := snap.User(name)
	if u == nil {
		return refused, "sign in again"
	}
	if u.TOTP != nil {
		if status, msg := s.spendCode(u, code, refused); status != 0 {
			if resetErr != nil { // or the admin waits for a reset that never comes
				status = http.StatusInternalServerError // sign-in shows this at once, unlike the plain question for a code
				msg += ". The reset-2fa request could not be saved (is the disk full?): free some space on the server and try again"
			}
			return status, msg
		}
		t.wrong, t.until = 0, time.Time{}
	}
	if then != nil {
		then()
	}
	return 0, ""
}

// spendCode accepts a code of the app or a recovery code once. s.tfa.mu is held.
func (s *Server) spendCode(u *store.User, code string, refused int) (int, string) {
	t := &s.tfa
	if code == "" {
		return refused, "enter the 6-digit code from your authenticator app, or a recovery code"
	}
	save := func(fn func(*store.TOTP)) error {
		return s.st.Update(func(st *store.State) error {
			if x := st.User(u.Name); x != nil && x.TOTP != nil {
				fn(x.TOTP)
			}
			return nil
		})
	}

	if !auth.LooksLikeTOTP(code) {
		left, ok := auth.UseRecoveryCode(u.TOTP.Recovery, code)
		if !ok {
			log.Printf("auth: wrong recovery code for %q", u.Name)
			return refused, "the code is wrong, or this recovery code was already used"
		}
		if err := save(func(x *store.TOTP) { x.Recovery = left }); err != nil {
			log.Printf("auth: recovery code not accepted, saving failed: %v", err)
			return http.StatusInternalServerError, "the recovery code could not be marked as used (is the disk full?): try a code from the app"
		}
		log.Printf("auth: %q used a recovery code, %d left", u.Name, len(left))
		return 0, ""
	}

	now := t.now()
	if wait := t.until.Sub(now); wait > 0 {
		return http.StatusTooManyRequests, fmt.Sprintf("too many wrong codes: codes from the app are refused for another %d minutes, "+
			"but a recovery code works. If those were not you, somebody knows your password: change it", int(wait.Minutes())+1)
	}
	step, err := auth.CheckTOTP(u.TOTP.Secret, code, now, max(u.TOTP.LastStep, t.last))
	switch {
	case errors.Is(err, auth.ErrCodeUsed):
		return refused, err.Error()
	case errors.Is(err, auth.ErrCodeWrong):
		t.wrong++
		if t.wrong >= maxWrongCodes {
			t.until = now.Add(lockTime(t.wrong))
		}
		log.Printf("auth: wrong two-factor code for %q after the right password (%d in a row)", u.Name, t.wrong)
		return refused, "the code is wrong: enter the newest one. If that fails too, check the clocks of your phone and the server"
	case err != nil:
		return http.StatusInternalServerError, err.Error()
	}
	t.last = step
	if err := save(func(x *store.TOTP) { x.LastStep = step }); err != nil {
		// A full disk is when the panel is needed most, and t.last still refuses the
		// code a second time while the gate runs.
		log.Printf("auth: last two-factor code not saved: %v", err)
	}
	return 0, ""
}

func lockTime(wrong int) time.Duration {
	d := codeLock
	for ; wrong > maxWrongCodes && d < maxCodeLock; wrong-- {
		d *= 2
	}
	return min(d, maxCodeLock)
}

// reauth asks a signed-in user for the password again, and a code when two-factor is
// on: an open or stolen session alone must not change how the gate is locked.
func (s *Server) reauth(w http.ResponseWriter, r *http.Request, u store.User, password, code string) bool {
	ip := s.clientIP(r).String()
	if !s.limiter.Take(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many wrong passwords or codes, try again in 15 minutes")
		return false
	}
	if !auth.CheckPassword(u.PassHash, password) {
		log.Printf("auth: two-factor settings: wrong password from %s (%s)", u.Name, ip)
		writeErr(w, http.StatusForbidden, "the password is wrong")
		return false
	}
	if !s.passCode(w, u.Name, code, http.StatusForbidden, nil) {
		return false
	}
	s.limiter.Reset(ip)
	return true
}

// postTwoFactorSetup makes a secret for the authenticator app. Nothing changes until
// postTwoFactorEnable gets a code made with it; this is the only answer that holds it.
func (s *Server) postTwoFactorSetup(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct{ Password string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if u.TOTP != nil {
		writeErr(w, http.StatusConflict, "two-factor sign-in is already on: reload the page")
		return
	}
	if !s.reauth(w, r, u, in.Password, "") {
		return
	}
	// The host name tells entries of several gates apart in the app.
	account := u.Name
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	if host != "" {
		account += "@" + host
	}
	secret := auth.NewTOTPSecret()
	t := &s.tfa
	t.mu.Lock()
	t.setup.user, t.setup.secret, t.setup.expires, t.setup.tries = u.Name, secret, t.now().Add(setupTime), 0
	t.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{"secret": secret, "uri": auth.TOTPURI(twoFactorIssuer, account, secret)})
}

// postTwoFactorEnable turns two-factor on once the app shows the right code, and ends
// every other session: those were made with the password alone.
func (s *Server) postTwoFactorEnable(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct{ Code string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	codes, hashes := auth.NewRecoveryCodes()
	_, token, _ := s.session(r)
	if status, msg := s.enableTwoFactor(u.Name, in.Code, hashes, token); status != 0 {
		writeErr(w, status, msg)
		return
	}
	log.Printf("auth: %s turned two-factor sign-in on", u.Name)
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

func (s *Server) enableTwoFactor(name, code string, hashes []string, token string) (int, string) {
	t := &s.tfa
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	if t.setup.secret == "" || t.setup.user != name || now.After(t.setup.expires) {
		t.setup.secret = ""
		return http.StatusConflict, "this took too long or was replaced by another set-up: start again"
	}
	step, err := auth.CheckTOTP(t.setup.secret, code, now, 0)
	if err != nil {
		if t.setup.tries++; t.setup.tries >= setupTries {
			t.setup.secret = ""
			return http.StatusConflict, "too many wrong codes: start again"
		}
		return http.StatusBadRequest, "the code is wrong. Enter the newest one, and check that the clocks of your phone and this server are right"
	}
	// A reset asked for earlier must not turn this off at the next sign-in.
	if _, err := s.st.HonourTOTPReset(); err != nil {
		return http.StatusInternalServerError, "an earlier reset-2fa request could not be cleared: " + err.Error()
	}
	alreadyOn := errors.New("two-factor sign-in is already on: reload the page")
	err = s.st.Update(func(st *store.State) error {
		x := st.User(name)
		if x == nil || x.TOTP != nil {
			return alreadyOn
		}
		x.TOTP = &store.TOTP{Secret: t.setup.secret, LastStep: step, Recovery: hashes}
		return nil
	})
	if errors.Is(err, alreadyOn) {
		return http.StatusConflict, err.Error()
	}
	if err != nil {
		return http.StatusInternalServerError, err.Error()
	}
	t.setup.secret = ""
	t.last, t.wrong, t.until = 0, 0, time.Time{}
	s.sessions.DeleteUser(name, token)
	return 0, ""
}

// postTwoFactorCodes replaces the recovery codes, used and unused ones alike.
func (s *Server) postTwoFactorCodes(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct{ Password, Code string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.reauth(w, r, u, in.Password, in.Code) {
		return
	}
	codes, hashes := auth.NewRecoveryCodes()
	off := errors.New("two-factor sign-in is off: reload the page")
	s.tfa.mu.Lock() // a sign-in using an old recovery code must not put the old list back
	err := s.st.Update(func(st *store.State) error {
		x := st.User(u.Name)
		if x == nil || x.TOTP == nil {
			return off
		}
		x.TOTP.Recovery = hashes
		return nil
	})
	s.tfa.mu.Unlock()
	if errors.Is(err, off) {
		writeErr(w, http.StatusConflict, err.Error())
		return
	}
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("auth: %s made new recovery codes", u.Name)
	writeJSON(w, http.StatusOK, map[string]any{"recoveryCodes": codes})
}

func (s *Server) postTwoFactorDisable(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct{ Password, Code string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if !s.reauth(w, r, u, in.Password, in.Code) {
		return
	}
	err := s.st.Update(func(st *store.State) error {
		if x := st.User(u.Name); x != nil {
			x.TOTP = nil
		}
		return nil
	})
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	log.Printf("auth: %s turned two-factor sign-in off", u.Name)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
