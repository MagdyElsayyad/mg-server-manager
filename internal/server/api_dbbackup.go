package server

import (
	"log"
	"net/http"

	"servergate/internal/auth"
	"servergate/internal/store"
)

// dbBackupPasswordPath is the node route that shows the password of a server's database
// backups (see node.postDBBackupPassword).
const dbBackupPasswordPath = "db-backups/password"

// recheckPassword asks for the admin's password again, and the second factor when it is on,
// as postBackup does: the password of the database backups opens every dump, also the ones
// kept away from the server, so a session alone (one left open, or stolen) must not be
// enough. It answers the request itself when it refuses.
func (s *Server) recheckPassword(w http.ResponseWriter, r *http.Request, u store.User) bool {
	var in struct {
		Password string `json:"password"`
		Code     string `json:"code"` // with two-factor sign-in on
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return false
	}
	ip := s.clientIP(r).String()
	if !s.limiter.Take(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many wrong passwords, try again in 15 minutes")
		return false
	}
	if !auth.CheckPassword(u.PassHash, in.Password) {
		log.Printf("db-backup: wrong password from %s (%s)", u.Name, ip)
		writeErr(w, http.StatusForbidden, "the password is wrong")
		return false
	}
	if !s.passCode(w, u.Name, in.Code, http.StatusForbidden, nil) {
		return false
	}
	s.limiter.Reset(ip)
	return true
}
