package store

import (
	"errors"
	"os"
	"path/filepath"
)

// TOTP is a user's second factor. It exists only once a first code was confirmed.
type TOTP struct {
	Secret   string   `json:"secret"`   // base32, shared with the authenticator app
	LastStep int64    `json:"lastStep"` // time step of the last accepted code: that code and older ones are spent
	Recovery []string `json:"recovery"` // SHA-256 of the unused recovery codes
}

// resetMarker is a file next to state.json that asks the gate to turn two-factor
// sign-in off. The running gate holds the state in memory and writes the whole file on
// every change, so another process must never edit state.json itself.
const resetMarker = "reset-2fa"

// RequestTOTPReset leaves the marker in the data folder dir.
func RequestTOTPReset(dir string) error {
	return WriteFileAtomic(filepath.Join(dir, resetMarker), nil, 0o600)
}

// HonourTOTPReset turns two-factor sign-in off when the marker is there, then deletes
// it, and reports whether it was. Deleting comes last: after a crash in between, the
// reset is done again rather than lost.
func (s *Store) HonourTOTPReset() (bool, error) {
	path := filepath.Join(filepath.Dir(s.path), resetMarker)
	if _, err := os.Lstat(path); errors.Is(err, os.ErrNotExist) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	err := s.Update(func(st *State) error {
		for i := range st.Users {
			st.Users[i].TOTP = nil
		}
		return nil
	})
	if err != nil {
		return false, err
	}
	return true, os.Remove(path)
}
