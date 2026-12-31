package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/netip"
	"sort"
	"sync"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/auth"
	"servergate/internal/config"
	"servergate/internal/deploy"
	"servergate/internal/fleet"
	"servergate/internal/link"
	"servergate/internal/node"
	"servergate/internal/store"
)

// A backup is one JSON file with everything the gate was set up with: the core's own
// settings (servers and their tokens, apps and their keys, alerts, allowlist, the
// core's certificate that agents trust) and the domains of every server.
//
// It leaves out the sign-in (the admin user comes from .env), the Let's Encrypt
// account (made again on first use), certificates (issued again) and metrics history.
const (
	backupKind   = "mg-server-gate-backup"
	backupFormat = 1
	maxBackup    = 32 << 20
)

type backupFile struct {
	Kind    string     `json:"kind"`
	Format  int        `json:"format"`
	Created time.Time  `json:"created"`
	Version string     `json:"version"`
	Core    backupCore `json:"core"`
	// Servers holds each server's own settings by server ID ("local" is the core's).
	Servers map[string]node.NodeBackup `json:"servers"`
	// Missing lists servers that could not be read when the backup was made.
	Missing map[string]string `json:"missing,omitempty"`
}

type backupCore struct {
	Alerts     store.AlertSettings `json:"alerts"`
	AllowedIPs []string            `json:"allowedIPs"`
	Servers    []store.Agent       `json:"servers"`
	CoreTLS    *store.KeyPair      `json:"coreTLS,omitempty"`
	Apps       []store.App         `json:"apps"`

	Uptime *store.UptimeSettings `json:"uptime,omitempty"`
}

// postBackup makes an encrypted backup. It asks for the admin's password again: a
// session alone (one left open, or stolen) does not hand out every secret at once.
func (s *Server) postBackup(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct {
		Password   string `json:"password"`
		Passphrase string `json:"passphrase"`
		Code       string `json:"code"` // with two-factor sign-in on
	}
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len([]rune(in.Passphrase)) < minPassphrase {
		writeErr(w, http.StatusBadRequest, fmt.Sprintf("choose a passphrase of at least %d characters to encrypt the file", minPassphrase))
		return
	}
	ip := s.clientIP(r).String()
	if !s.limiter.Take(ip) {
		writeErr(w, http.StatusTooManyRequests, "too many wrong passwords, try again in 15 minutes")
		return
	}
	if !auth.CheckPassword(u.PassHash, in.Password) {
		log.Printf("backup: wrong password from %s (%s)", u.Name, ip)
		writeErr(w, http.StatusForbidden, "the password is wrong")
		return
	}
	if !s.passCode(w, u.Name, in.Code, http.StatusForbidden, nil) {
		return
	}
	s.limiter.Reset(ip)
	out := s.buildBackup(r)
	env, err := sealBackup(&out, in.Passphrase)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	missing := make([]string, 0, len(out.Missing))
	for _, m := range out.Missing {
		missing = append(missing, m)
	}
	sort.Strings(missing)
	log.Printf("backup: downloaded by %s (%d servers, %d unreachable)", u.Name, len(out.Servers), len(out.Missing))
	name := "mg-server-gate-backup-" + out.Created.Format("20060102-150405") + ".json"
	writeJSON(w, http.StatusOK, map[string]any{"name": name, "file": env, "missing": missing})
}

// buildBackup gathers the core's settings and every server's domains.
func (s *Server) buildBackup(r *http.Request) backupFile {
	snap := s.st.Snapshot()
	out := backupFile{Kind: backupKind, Format: backupFormat, Created: time.Now().UTC(), Version: s.Version,
		Core:    backupCore{Alerts: snap.Alerts, AllowedIPs: snap.AllowedIPs, Servers: snap.Servers, CoreTLS: snap.CoreTLS, Apps: snap.Apps},
		Servers: map[string]node.NodeBackup{}, Missing: map[string]string{}}
	out.Core.Uptime = snap.Uptime
	if out.Core.AllowedIPs == nil {
		out.Core.AllowedIPs = []string{}
	}
	if out.Core.Servers == nil {
		out.Core.Servers = []store.Agent{}
	}
	if out.Core.Apps == nil {
		out.Core.Apps = []store.App{}
	}

	ids := []string{fleet.LocalID}
	for _, a := range snap.Servers {
		ids = append(ids, a.ID)
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	call := nodeCaller{s}
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
			defer cancel()
			var nb node.NodeBackup
			err := call.Call(ctx, id, http.MethodGet, "/backup", nil, &nb)
			mu.Lock()
			defer mu.Unlock()
			if err != nil {
				out.Missing[id] = call.Name(id) + ": " + err.Error()
				return
			}
			if nb.Domains == nil {
				nb.Domains = []store.Domain{}
			}
			out.Servers[id] = nb
		}()
	}
	wg.Wait()
	if _, ok := out.Servers[fleet.LocalID]; !ok {
		// The core's own domains are in its store: never leave them out.
		ds := snap.Domains
		if ds == nil {
			ds = []store.Domain{}
		}
		out.Servers[fleet.LocalID] = node.NodeBackup{Domains: ds}
		delete(out.Missing, fleet.LocalID)
	}
	return out
}

type restoreResult struct {
	ID       string   `json:"id"`
	Name     string   `json:"name"`
	OK       bool     `json:"ok"`
	Error    string   `json:"error,omitempty"`
	Domains  int      `json:"domains"`
	Disabled []string `json:"disabled,omitempty"`
}

// checkBackup refuses a file that is not a backup, or whose servers or certificate
// could not be used, before anything is changed.
func (s *Server) checkBackup(in *backupFile, client netip.Addr) error {
	if in.Kind != backupKind {
		return errors.New("this file is not an MG Server Gate backup")
	}
	if in.Format < 1 || in.Format > backupFormat {
		return fmt.Errorf("this backup has format %d; this gate reads format %d or older: update the gate first", in.Format, backupFormat)
	}
	c := &in.Core
	// The same rules as in the Alerts form, which a file did not go through.
	if err := alerts.CheckChannels(c.Alerts); err != nil {
		return fmt.Errorf("the alert settings in the backup: %w", err)
	}
	all := append([]netip.Prefix(nil), s.cfg.AllowedIPs...)
	clean := []string{}
	for _, v := range c.AllowedIPs {
		p, err := config.ParsePrefix(v)
		if err != nil {
			return fmt.Errorf("allowlist: %w", err)
		}
		clean = append(clean, p.String())
		all = append(all, p)
	}
	c.AllowedIPs = clean
	if len(all) > 0 && !contains(all, client) {
		return errors.New("the backup's allowlist would lock you out: it does not include your IP (" + client.String() +
			"). Add it to the file's \"allowedIPs\" or to GATE_ALLOWED_IPS, then restore again")
	}
	if c.CoreTLS != nil {
		if _, _, err := link.Load(*c.CoreTLS); err != nil {
			return fmt.Errorf("the core certificate in the backup is not usable: %w", err)
		}
	}
	if len(c.Servers) > 200 {
		return errors.New("at most 200 servers")
	}
	seen := map[string]bool{}
	for i := range c.Servers {
		a := &c.Servers[i]
		if a.ID == "" || a.ID == fleet.LocalID || seen[a.ID] {
			return fmt.Errorf("server %d (%s) has a missing or repeated id", i+1, a.Name)
		}
		seen[a.ID] = true
		in := serverInput{Name: a.Name, Address: a.Address, Port: a.Port}
		name, addr, err := in.check()
		if err != nil {
			return fmt.Errorf("server %s: %w", a.Name, err)
		}
		a.Name, a.Address = name, addr
	}
	appIDs := map[string]bool{}
	for i := range c.Apps {
		a := &c.Apps[i]
		if a.ID == "" || appIDs[a.ID] {
			return fmt.Errorf("app %d (%s) has a missing or repeated id", i+1, a.Name)
		}
		appIDs[a.ID] = true
		// Targets on servers the backup does not have are dropped, as when a server is removed.
		kept := a.Targets[:0]
		for _, t := range a.Targets {
			if t.Server == fleet.LocalID || seen[t.Server] {
				// The same rule as the form: a wait that cannot work is refused.
				timeout := t.TimeoutMin
				if timeout < 1 || timeout > deploy.MaxTimeout {
					timeout = deploy.DefaultTimeout
				}
				if err := deploy.CheckUpLimit(t.CheckUp, timeout); err != nil {
					return fmt.Errorf("app %s, folder %s: %w", a.Name, t.Dir, err)
				}
				if t.Last != nil && !deploy.Finished(t.Last.State) {
					t.Last.State, t.Last.Message, t.Last.Finished = deploy.StateFailed, "Interrupted: the gate was restored from a backup", time.Now()
				}
				kept = append(kept, t)
			}
		}
		a.Targets = kept
	}
	return nil
}

// postRestore puts a backup back: first the core's own domains (nginx checks them,
// and a refusal changes nothing), then the core's settings, then each agent's domains.
func (s *Server) postRestore(w http.ResponseWriter, r *http.Request, u store.User) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBackup+1))
	if err != nil || len(raw) > maxBackup {
		writeErr(w, http.StatusBadRequest, "the file is larger than 32 MB")
		return
	}
	// The panel sends an encrypted backup with its passphrase added; a backup made
	// before backups were encrypted is plain JSON and still restores.
	var peek struct {
		Kind       string `json:"kind"`
		Passphrase string `json:"passphrase"`
	}
	if json.Unmarshal(raw, &peek) != nil {
		writeErr(w, http.StatusBadRequest, "the file is not valid JSON")
		return
	}
	if peek.Kind == encryptedKind {
		if raw, err = openBackup(raw, peek.Passphrase); err != nil {
			writeErr(w, http.StatusBadRequest, err.Error())
			return
		}
	}
	var in backupFile
	if err := json.Unmarshal(raw, &in); err != nil {
		writeErr(w, http.StatusBadRequest, "the file is not valid JSON")
		return
	}
	if err := s.checkBackup(&in, s.clientIP(r)); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	call := nodeCaller{s}
	results := []restoreResult{}
	push := func(id string, nb node.NodeBackup) restoreResult {
		res := restoreResult{ID: id, Name: call.Name(id)}
		ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
		defer cancel()
		var out struct {
			Domains  int      `json:"domains"`
			Disabled []string `json:"disabled"`
		}
		if nb.Domains == nil {
			nb.Domains = []store.Domain{}
		}
		if err := call.Call(ctx, id, http.MethodPut, "/backup", nb, &out); err != nil {
			res.Error = err.Error()
			var ce *deploy.CallError
			if errors.As(err, &ce) && ce.Status == http.StatusNotFound {
				res.Error = "its agent is too old to restore domains: update it, then restore again"
			}
			return res
		}
		res.OK, res.Domains, res.Disabled = true, out.Domains, out.Disabled
		return res
	}

	if nb, ok := in.Servers[fleet.LocalID]; ok {
		res := push(fleet.LocalID, nb)
		if !res.OK {
			writeErr(w, http.StatusUnprocessableEntity, "nothing was restored: the domains of this server were refused: "+res.Error)
			return
		}
		results = append(results, res)
	}

	c := in.Core
	var oldServers []store.Agent
	var oldTLS *store.KeyPair
	if err := s.st.Update(func(st *store.State) error {
		oldServers, oldTLS = st.Servers, st.CoreTLS
		st.Alerts, st.AllowedIPs, st.Servers, st.Apps = c.Alerts, c.AllowedIPs, c.Servers, c.Apps
		st.Normalize() // a backup from before targets had their own folders
		if c.CoreTLS != nil {
			st.CoreTLS = c.CoreTLS
		}
		if c.Uptime != nil { // a backup from before uptime checks leaves them alone
			st.Uptime = c.Uptime
		}
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	s.reloadAllowlist()
	if c.CoreTLS != nil && (oldTLS == nil || oldTLS.Cert != c.CoreTLS.Cert) {
		if err := s.fleet.SetCert(*c.CoreTLS); err != nil { // checked above: should not happen
			log.Printf("restore: core certificate: %v", err)
		}
	}
	for _, a := range oldServers {
		s.fleet.Changed(a.ID)
	}
	for _, a := range c.Servers {
		s.fleet.Changed(a.ID)
	}

	var mu sync.Mutex
	var wg sync.WaitGroup
	for _, a := range c.Servers {
		nb, ok := in.Servers[a.ID]
		if !ok {
			continue
		}
		if a.AgentFP == "" {
			results = append(results, restoreResult{ID: a.ID, Name: a.Name,
				Error: "not linked yet: set up its agent with the server's token, then restore again"})
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := push(a.ID, nb)
			mu.Lock()
			results = append(results, res)
			mu.Unlock()
		}()
	}
	wg.Wait()
	log.Printf("restore: backup from %s restored by %s (%d servers, %d apps)", in.Created.Format(time.RFC3339), u.Name, len(c.Servers), len(c.Apps))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "servers": results, "apps": len(c.Apps)})
}
