package store

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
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

// Two-factor sign-in is saved in its own file, not in state.json. A gate that went back
// to a version from before two-factor rewrites state.json without the fields it does not
// know; this file it never touches, so two-factor is on again after the next update.
const twoFactorFile = "twofactor.json"

type twoFactorSaved struct {
	Users map[string]*TOTP `json:"users"` // by user name
}

func (s *Store) twoFactorPath() string { return filepath.Join(filepath.Dir(s.path), twoFactorFile) }

// loadTwoFactor puts the saved two-factor records on the users of the state just read.
// It reports whether state.json still holds any, to be moved out at the next save.
func (s *Store) loadTwoFactor() (bool, error) {
	moved := false
	for _, u := range s.st.Users {
		moved = moved || u.TOTP != nil
	}
	b, err := os.ReadFile(s.twoFactorPath())
	if errors.Is(err, os.ErrNotExist) {
		return moved, nil
	}
	if err != nil {
		return false, err
	}
	var saved twoFactorSaved
	if err := json.Unmarshal(b, &saved); err != nil {
		// Starting without it would turn two-factor off: refuse instead.
		return false, fmt.Errorf("parse %s: %w", s.twoFactorPath(), err)
	}
	s.tfaSaved = b
	for i := range s.st.Users {
		if t := saved.Users[s.st.Users[i].Name]; t != nil {
			s.st.Users[i].TOTP = t
		}
	}
	return moved, nil
}

// saveTwoFactor writes twofactor.json when the records in st differ from the file, and
// removes it once no user has two-factor on.
func (s *Store) saveTwoFactor(st *State) error {
	saved := twoFactorSaved{Users: map[string]*TOTP{}}
	for _, u := range st.Users {
		if u.TOTP != nil {
			saved.Users[u.Name] = u.TOTP
		}
	}
	var b []byte
	if len(saved.Users) > 0 {
		var err error
		if b, err = json.MarshalIndent(saved, "", "  "); err != nil {
			return err
		}
	}
	if bytes.Equal(b, s.tfaSaved) {
		return nil
	}
	if err := s.writeTwoFactor(b); err != nil {
		return err
	}
	s.tfaSaved = b
	return nil
}

func (s *Store) writeTwoFactor(b []byte) error {
	if b == nil {
		if err := os.Remove(s.twoFactorPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		return nil
	}
	return WriteFileAtomic(s.twoFactorPath(), b, 0o600)
}

// restoreTwoFactor puts back the file as it was before a save that failed half way.
func (s *Store) restoreTwoFactor(prev []byte) {
	if bytes.Equal(prev, s.tfaSaved) {
		return
	}
	if err := s.writeTwoFactor(prev); err == nil {
		s.tfaSaved = prev
	}
}

// withoutTwoFactor is st as state.json holds it: st itself is not changed.
func withoutTwoFactor(st *State) *State {
	out := *st
	out.Users = make([]User, len(st.Users))
	for i, u := range st.Users {
		u.TOTP = nil
		out.Users[i] = u
	}
	return &out
}
