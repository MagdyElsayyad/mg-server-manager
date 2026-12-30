package server

import (
	"log"
	"net/http"

	"servergate/internal/auth"
)

func (s *Server) getSession(w http.ResponseWriter, r *http.Request) {
	out := map[string]any{"authenticated": false, "version": s.Version}
	if ss, _, ok := s.session(r); ok {
		snap := s.st.Snapshot()
		if u := snap.User(ss.User); u != nil {
			out["authenticated"] = true
			out["user"] = u.Name
			out["twoFactor"] = u.TOTP != nil
			if u.TOTP != nil {
				out["recoveryLeft"] = len(u.TOTP.Recovery)
			}
		}
	}
	writeJSON(w, http.StatusOK, out)
}

func (s *Server) postLogin(w http.ResponseWriter, r *http.Request) {
	var in struct{ Username, Password, Code string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	ip := s.clientIP(r).String()
	if !s.limiter.Take(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many failed sign-ins, try again in 15 minutes")
		return
	}
	snap := s.st.Snapshot()
	u := snap.User(in.Username)
	hash := ""
	if u != nil {
		hash = u.PassHash
	}
	if !auth.CheckPasswordOrDummy(hash, in.Password) {
		log.Printf("auth: failed sign-in for %q from %s", in.Username, ip)
		writeErr(w, http.StatusUnauthorized, "username or password is wrong")
		return
	}
	// The limiter still counts this attempt: the right password alone must not buy
	// more tries at the code.
	if !s.passCode(w, u.Name, in.Code, http.StatusUnauthorized, func() { s.setSession(w, r, u.Name) }) {
		log.Printf("auth: %q gave the right password but no valid two-factor code, from %s", u.Name, ip)
		return
	}
	s.limiter.Reset(ip)
	log.Printf("auth: %q signed in from %s", u.Name, ip)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) postLogout(w http.ResponseWriter, r *http.Request) {
	if _, tok, ok := s.session(r); ok {
		s.sessions.Delete(tok)
	}
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", MaxAge: -1, HttpOnly: true,
		SameSite: http.SameSiteStrictMode, Secure: s.isHTTPS(r)})
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
