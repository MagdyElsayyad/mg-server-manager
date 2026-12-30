package node

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"strings"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/dbbackup"
	"servergate/internal/httpx"
	"servergate/internal/store"
)

// Database backups of this server, see package dbbackup.

func (s *Node) startDBBackups(ctx context.Context) {
	s.dbs = dbbackup.New(dbbackup.Deps{Docker: s.dc, Store: s.st, DataDir: s.cfg.DataDir, Image: s.cfg.RunnerImage,
		HostRoot: s.cfg.HostRoot, Socket: s.hostSocket, Notify: s.notifyDBBackup})
	go s.dbs.Run(ctx)
}

// notifyDBBackup sends through this server's own channels. Only the core has any: on an
// agent this does nothing, and the page shows the problem.
func (s *Node) notifyDBBackup(key, message string, firing bool) {
	e := alerts.Event{T: time.Now(), Key: key, State: "firing", Message: message}
	if !firing {
		e.State = "resolved"
	}
	a := s.st.Snapshot().Alerts
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		if err := alerts.Notify(ctx, a, e); err != nil {
			log.Printf("alerts: notify %s: %s", key, withoutURLs(err))
		}
	}()
}

// withoutURLs is the text of a failed notification without the addresses it went to: a
// webhook's URL is its secret, and net/http puts it into its errors.
func withoutURLs(err error) string {
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	var out []string
	for _, e := range errs {
		text := e.Error()
		var u *url.Error
		if errors.As(e, &u) {
			text = strings.ReplaceAll(text, u.Error(), u.Err.Error())
		}
		out = append(out, text)
	}
	return strings.Join(out, "; ")
}

func (s *Node) getDBBackups(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 30*time.Second)
	defer cancel()
	o, err := s.dbs.Overview(ctx)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, o)
}

// badInput is an error whose text tells the person what to change.
type badInput struct{ error }

// updateDBBackup changes the stored settings; what fn refuses is the person's to correct.
func (s *Node) updateDBBackup(w http.ResponseWriter, fn func(*store.State) error) bool {
	err := s.st.Update(func(st *store.State) error {
		if err := fn(st); err != nil {
			return badInput{err}
		}
		return nil
	})
	var bad badInput
	switch {
	case errors.As(err, &bad):
		httpx.WriteErr(w, http.StatusBadRequest, bad.Error())
	case err != nil:
		httpx.WriteErr(w, http.StatusInternalServerError, err.Error())
	}
	return err == nil
}

// putDBBackupSettings saves the destination and the schedule. A repository password it had
// to generate is in the answer, for the person to keep.
func (s *Node) putDBBackupSettings(w http.ResponseWriter, r *http.Request) {
	var in dbbackup.Input
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err := s.dbs.CheckFolder(in.Settings); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	password := ""
	ok := s.updateDBBackup(w, func(st *store.State) error {
		next, generated, err := dbbackup.Apply(st.DBBackup, in, time.Now())
		if err == nil {
			st.DBBackup, password = next, generated
		}
		return err
	})
	if !ok {
		return
	}
	log.Printf("db-backup: %s changed the settings", user(r))
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "password": password})
}

// postDBBackupPassword shows the repository password: without it no backup can be read, so
// it has to be kept outside this server.
func (s *Node) postDBBackupPassword(w http.ResponseWriter, r *http.Request) {
	b := s.st.Snapshot().DBBackup
	if b == nil || b.Password == "" {
		httpx.WriteErr(w, http.StatusConflict, "save the backup settings first: that makes the password")
		return
	}
	log.Printf("db-backup: %s looked at the backup password", user(r))
	w.Header().Set("Cache-Control", "no-store")
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"password": b.Password})
}

func dbName(w http.ResponseWriter, r *http.Request) (string, bool) {
	name := r.PathValue("name")
	if !dbbackup.ValidName(name) {
		httpx.WriteErr(w, http.StatusBadRequest, "invalid container name")
		return "", false
	}
	return name, true
}

// knownDB answers and returns false when name is no database container of this server.
func (s *Node) knownDB(w http.ResponseWriter, r *http.Request, name string) bool {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	err := s.dbs.CheckKnown(ctx, name)
	switch {
	case errors.Is(err, dbbackup.ErrUnknown):
		httpx.WriteErr(w, http.StatusConflict, err.Error())
	case err != nil:
		httpx.WriteFail(w, err)
	}
	return err == nil
}

func (s *Node) getDBBackup(w http.ResponseWriter, r *http.Request) {
	if name, ok := dbName(w, r); ok {
		httpx.WriteJSON(w, http.StatusOK, s.dbs.History(name))
	}
}

// putDBBackup switches one database's daily backup on or off, or gives it its own time.
func (s *Node) putDBBackup(w http.ResponseWriter, r *http.Request) {
	name, ok := dbName(w, r)
	if !ok {
		return
	}
	var in struct {
		On bool   `json:"on"`
		At string `json:"at"`
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if in.On && !s.knownDB(w, r, name) {
		return
	}
	if !s.updateDBBackup(w, func(st *store.State) error {
		return dbbackup.SetDatabase(st.DBBackup, name, in.On, in.At, time.Now())
	}) {
		return
	}
	if !in.On {
		s.dbs.Forget(name)
	}
	log.Printf("db-backup: %s set the daily backup of %s to %t", user(r), name, in.On)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// postDBBackupRun starts a backup or a restore test now.
func (s *Node) postDBBackupRun(w http.ResponseWriter, r *http.Request) {
	name, ok := dbName(w, r)
	if !ok {
		return
	}
	kind := r.PathValue("action")
	if kind != dbbackup.KindBackup && kind != dbbackup.KindTest {
		httpx.WriteErr(w, http.StatusNotFound, "unknown action")
		return
	}
	// The backup of a container that is gone can still be tested.
	if kind == dbbackup.KindBackup && !s.knownDB(w, r, name) {
		return
	}
	if err := s.dbs.Start(s.bg, name, kind, user(r)); err != nil {
		httpx.WriteErr(w, http.StatusConflict, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusAccepted, map[string]any{"ok": true})
}

// getDBBackupLogs streams the running job's log.
func (s *Node) getDBBackupLogs(w http.ResponseWriter, r *http.Request) {
	_, container := s.dbs.Current()
	if container == "" {
		httpx.WriteErr(w, http.StatusNotFound, "no backup is running now")
		return
	}
	s.streamLogs(w, r, container)
}
