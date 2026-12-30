package uptime

import (
	"context"
	"slices"
	"strings"
	"sync"
	"time"

	"servergate/internal/store"
)

// Name is a host name one of the servers serves.
type Name struct {
	Name    string
	Primary string // the first name of the same domain or site
	Kind    string // KindDomain or KindSite
	HTTPS   bool
	Enabled bool
}

// Source reads the names a server serves.
type Source interface {
	Domains(ctx context.Context, server string) ([]Name, error)
	Sites(ctx context.Context, server string) ([]Name, error)
}

const (
	namesEvery = 10 * time.Minute // while something on that server is watched
	namesRetry = 2 * time.Minute  // after a failed read
	namesWait  = 15 * time.Second
	maxNames   = 2000 // of one server
)

// nameList is what a server said it serves. A failed read keeps the last answer.
type nameList struct {
	busy    sync.Mutex // one read at a time; a second caller waits for its result
	domains names
	sites   names
}

type names struct {
	list  []Name
	at    time.Time // the last good read
	tried time.Time
	err   string
}

func (n *names) old(now time.Time, maxAge time.Duration) bool {
	if n.err != "" {
		maxAge = min(maxAge, namesRetry)
	}
	return n.tried.IsZero() || now.Sub(n.tried) >= maxAge
}

// read asks a server for its names unless the last answer is younger than maxAge.
// Reading the sites makes its nginx print the whole config, so only when needed.
func (m *Manager) read(ctx context.Context, server string, sites bool, maxAge time.Duration) {
	m.mu.Lock()
	l := m.lists[server]
	if l == nil {
		l = &nameList{}
		m.lists[server] = l
	}
	m.mu.Unlock()
	l.busy.Lock()
	defer l.busy.Unlock()
	ask := func(n *names, fn func(context.Context, string) ([]Name, error)) {
		m.mu.Lock()
		old := n.old(m.now(), maxAge)
		m.mu.Unlock()
		if !old || ctx.Err() != nil {
			return
		}
		rctx, cancel := context.WithTimeout(ctx, namesWait)
		defer cancel()
		got, err := fn(rctx, server)
		m.mu.Lock()
		defer m.mu.Unlock()
		n.tried = m.now()
		if err != nil {
			n.err = err.Error()
			return
		}
		got = slices.DeleteFunc(got, func(x Name) bool { return len(x.Name) > 253 || !nameRe.MatchString(x.Name) })
		n.list, n.at, n.err = joinHTTPS(got[:min(len(got), maxNames)]), n.tried, ""
	}
	ask(&l.domains, m.src.Domains)
	if sites {
		ask(&l.sites, m.src.Sites)
	}
}

// joinHTTPS marks every entry of a name as HTTPS when one of them is. nginx may have a
// block for HTTP that only redirects, and the site itself in another: watching the
// first would call a site up because its redirect works.
func joinHTTPS(list []Name) []Name {
	https := map[string]bool{}
	for _, n := range list {
		https[n.Name] = https[n.Name] || (n.HTTPS && n.Enabled)
	}
	for i := range list {
		list[i].HTTPS = list[i].HTTPS || https[list[i].Name]
	}
	return list
}

// readAll reads several servers; the value says whether the sites are needed too.
func (m *Manager) readAll(ctx context.Context, servers map[string]bool, maxAge time.Duration) {
	ids := make([]string, 0, len(servers))
	for id := range servers {
		if m.serverName(id) != "" {
			ids = append(ids, id)
		}
	}
	each(len(ids), func(i int) { m.read(ctx, ids[i], servers[ids[i]], maxAge) })
}

func (m *Manager) serverName(id string) string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.nameOf(id)
}

// nameOf is serverName with m.mu held.
func (m *Manager) nameOf(id string) string {
	for _, s := range m.servers {
		if s.id == id {
			return s.name
		}
	}
	return ""
}

// syncLater refreshes the names of the servers with watched domains in the background:
// a server that does not answer must not hold up the checks. When the certificate of an
// address typed by hand ends soon, the domains of every server are needed too, to see
// whether the gate renews it.
func (m *Manager) syncLater(ctx context.Context) {
	m.mu.Lock()
	now := m.now()
	servers := map[string]bool{}
	for _, c := range m.checks {
		if c.Kind == KindURL && c.active() && m.certEnds(c, now) {
			for _, s := range m.servers {
				if l := m.lists[s.id]; l == nil || l.domains.old(now, namesEvery) {
					servers[s.id] = servers[s.id] || false
				}
			}
		}
		if c.Kind == KindURL || c.Off || (c.gone && m.nameOf(c.Server) == "") {
			continue
		}
		site := c.Kind == KindSite
		l := m.lists[c.Server]
		if l == nil || l.domains.old(now, namesEvery) || (site && l.sites.old(now, namesEvery)) {
			servers[c.Server] = servers[c.Server] || site
		}
	}
	if m.syncing || len(servers) == 0 {
		m.mu.Unlock()
		return
	}
	m.syncing = true
	m.mu.Unlock()
	m.background(func() {
		m.readAll(ctx, servers, namesEvery)
		if ctx.Err() == nil {
			m.settle()
		}
		m.mu.Lock()
		m.syncing = false
		m.mu.Unlock()
	})
}

// settle compares the watched domains with the names read last: it pauses the ones
// that were switched off or removed, resumes the ones that came back, and follows a
// domain that got its certificate or moved to another server.
func (m *Manager) settle() {
	type change struct{ kind, server, url, target string }
	changes := map[string]change{}
	m.mu.Lock()
	for id, c := range m.checks {
		if c.Kind == KindURL {
			continue
		}
		n, server, found, sure := m.find(c)
		if !found {
			if sure && !c.gone {
				c.reset()
				c.gone, m.dirty = true, true
			}
			continue
		}
		if c.gone {
			c.gone, c.next, m.dirty = false, m.now(), true
		}
		if u := scheme(n.HTTPS) + target(c.URL); u != c.URL || server != c.Server || n.Kind != c.Kind {
			changes[id] = change{n.Kind, server, u, target(c.URL)}
		}
	}
	m.mu.Unlock()
	if len(changes) == 0 {
		return
	}
	_ = m.update(func(list []store.UptimeCheck) ([]store.UptimeCheck, error) {
		for i := range list {
			c := &list[i]
			if x, ok := changes[c.ID]; ok && target(c.URL) == x.target {
				c.Kind, c.Server, c.URL = x.kind, x.server, x.url
			}
		}
		return list, nil
	})
}

func scheme(https bool) string {
	if https {
		return "https://"
	}
	return "http://"
}

// find looks for a check's name on its own server first, then on the others. sure is
// false while its server could not be read: then nothing is known. m.mu is held.
func (m *Manager) find(c *check) (n Name, server string, found, sure bool) {
	host := hostOf(c.URL)
	ids := []string{c.Server}
	for _, s := range m.servers {
		if s.id != c.Server {
			ids = append(ids, s.id)
		}
	}
	for _, id := range ids {
		if n, ok := m.lookup(id, host); ok {
			return n, id, true, true
		}
	}
	if m.nameOf(c.Server) == "" {
		return Name{}, "", false, true // the server was removed
	}
	l := m.lists[c.Server]
	return Name{}, "", false, l != nil && !l.domains.at.IsZero() && (c.Kind != KindSite || !l.sites.at.IsZero())
}

// lookup finds a name that is switched on in what a server said last. m.mu is held.
func (m *Manager) lookup(server, host string) (Name, bool) {
	l := m.lists[server]
	if l == nil || m.nameOf(server) == "" {
		return Name{}, false
	}
	for _, list := range [][]Name{l.domains.list, l.sites.list} {
		for _, n := range list {
			if n.Name == host && n.Enabled {
				return n, true
			}
		}
	}
	return Name{}, false
}

// ---- what can be watched ---------------------------------------------------------------

// Candidate is a name nothing watches yet.
type Candidate struct {
	Server     string `json:"server"`
	ServerName string `json:"serverName"`
	Name       string `json:"name"`
	Primary    string `json:"primary"`
	Kind       string `json:"kind"`
	HTTPS      bool   `json:"https"`
}

// Unread is a server whose names could not be listed.
type Unread struct {
	ServerName string `json:"serverName"`
	Error      string `json:"error"`
}

// Candidates lists the names of every server that no check watches yet.
func (m *Manager) Candidates(ctx context.Context) ([]Candidate, []Unread) {
	m.reload() // a server may have been added a moment ago
	m.mu.Lock()
	servers := map[string]bool{}
	for _, s := range m.servers {
		servers[s.id] = true
	}
	m.mu.Unlock()
	m.readAll(ctx, servers, 30*time.Second)
	m.settle()

	m.mu.Lock()
	defer m.mu.Unlock()
	taken := map[string]bool{}
	for _, c := range m.checks {
		taken[siteOf(c.URL)] = true
	}
	out, bad := []Candidate{}, []Unread{}
	for _, s := range m.servers {
		l := m.lists[s.id]
		if l == nil {
			continue
		}
		if l.domains.err != "" {
			bad = append(bad, Unread{s.name, l.domains.err})
		} else if l.sites.err != "" {
			bad = append(bad, Unread{s.name, "the other sites in its nginx: " + l.sites.err})
		}
		for _, n := range slices.Concat(l.domains.list, l.sites.list) {
			if n.Enabled && !taken[n.Name] {
				taken[n.Name] = true
				out = append(out, Candidate{s.id, s.name, n.Name, n.Primary, n.Kind, n.HTTPS})
			}
		}
	}
	slices.SortFunc(out, func(a, b Candidate) int { return strings.Compare(a.Name, b.Name) })
	return out, bad
}
