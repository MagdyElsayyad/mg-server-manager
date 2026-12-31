// Package uptime opens the watched addresses from the core once a minute, so that a
// server that died is noticed too, and tells the admin when one stops answering.
//
// One goroutine runs it in short rounds that never wait for a site: start what is due, at
// most 8 at a time, decide, send what there is to say, and sleep until the next check is
// due or a result came in.
package uptime

import (
	"cmp"
	"context"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

const (
	MaxChecks = 200

	interval  = time.Minute      // between two tries of a check
	retry     = 20 * time.Second // after a first and second failure
	downAfter = 3                // failures in a row that make a check down
	atOnce    = 8                // tries running at the same time
	slowAt    = 6                // of these, for sites that may take until the time limit
	maxGap    = 20 * time.Minute // a longer time between two tries is not counted: the core slept
	saveEvery = 5 * time.Minute

	// Local is the id of the core's own server, as in /api/s/local/.
	Local = "local"

	KindDomain = "domain"
	KindSite   = "site"
	KindURL    = "url"
)

// Notify sends an alert about a server (its id) to the core's alert channels.
type Notify func(ctx context.Context, server string, a store.AlertSettings, e alerts.Event) error

type Manager struct {
	st     *store.Store
	src    Source
	path   string // the history file
	notify Notify

	// Replaced in tests.
	now     func() time.Time
	probe   func(ctx context.Context, url string, expect int, quick bool) result
	answers func(ctx context.Context, name string, public bool) bool
	send    func(a store.AlertSettings, list []message)
	// background runs what may be slow without holding up the checks.
	background func(func())

	kick   chan struct{}
	sendMu sync.Mutex // alerts leave one after the other, in order
	loadMu sync.Mutex // one reload at a time, or an older snapshot could win; taken before mu

	mu      sync.Mutex
	checks  map[string]*check
	servers []serverRef
	alerts  store.AlertSettings
	lists   map[string]*nameList
	old     map[string]record // from the file, until the checks they belong to are set up
	out     []message         // waiting to be sent

	busy, slow int  // tries running now, and those of them that may take long
	deciding   bool // one decision at a time,
	redo       bool // and something happened during it

	offline notice    // the core itself has no network
	tried   time.Time // when that was last looked at

	loaded  time.Time // when the settings were last read
	syncing bool
	dirty   bool // something was decided that a crash must not forget
	saved   time.Time
}

type serverRef struct{ id, name string }

// check is a watched address and what is known about it.
type check struct {
	store.UptimeCheck
	hist history
	gone bool      // its domain is switched off or removed
	next time.Time // when it is tried again

	trying bool // right now

	checked time.Time // the last try, and what it found
	status  int
	took    time.Duration
	reason  string
	noRoute bool
	noConn  bool   // it did not even accept the connection
	addr    string // the IP it was found at
	certEnd time.Time
	certFor time.Time // the certificate end that was already told about

	counted   time.Time // up to here the time is in the history
	fails     int       // in a row
	failSince time.Time
	lastOK    time.Time
	pending   []failure // not in the history yet: it may be the core that is offline

	down, cert notice
}

type failure struct {
	at   time.Time
	secs uint32
}

func (c *check) active() bool { return !c.Off && !c.gone }

// reset forgets the current state but not the history.
func (c *check) reset() {
	c.checked, c.status, c.took, c.reason, c.noRoute, c.noConn = time.Time{}, 0, 0, "", false, false
	c.certEnd, c.counted, c.lastOK = time.Time{}, time.Time{}, time.Time{}
	c.clearFails()
	c.down.close()
	c.cert.close()
}

func (c *check) clearFails() { c.fails, c.failSince, c.pending = 0, time.Time{}, nil }

func (c *check) record() record {
	return record{Target: target(c.URL), Recent: pack(c.hist.recent[:]), Daily: pack(c.hist.daily[:]), Gone: c.gone,
		Checked: c.checked, Status: c.status, Ms: c.took.Milliseconds(), Reason: c.reason,
		CertEnd: c.certEnd, CertFor: c.certFor, Down: c.down.saved(), Cert: c.cert.saved()}
}

func (c *check) restore(r record) {
	unpack(c.hist.recent[:], r.Recent)
	unpack(c.hist.daily[:], r.Daily)
	if r.Target != target(c.URL) {
		return // edited since: only the history still counts
	}
	c.gone, c.checked, c.status, c.took, c.reason = r.Gone, r.Checked, r.Status, time.Duration(r.Ms)*time.Millisecond, r.Reason
	c.certEnd, c.certFor, c.down, c.cert = r.CertEnd, r.CertFor, r.Down, r.Cert
}

// New loads the checks and their history. path is the history file.
func New(st *store.Store, src Source, path string, notify Notify) *Manager {
	p := newProber()
	m := &Manager{st: st, src: src, path: path, notify: notify, now: time.Now, probe: p.probe, answers: answers,
		kick: make(chan struct{}, 1), checks: map[string]*check{}, lists: map[string]*nameList{}}
	m.background = func(fn func()) { go fn() }
	m.send = func(a store.AlertSettings, list []message) { m.background(func() { m.deliver(a, list) }) }
	m.load()
	m.reload()
	m.saved = m.now()
	return m
}

// Run checks until ctx ends, then saves.
func (m *Manager) Run(ctx context.Context) {
	defer m.save()
	for ctx.Err() == nil {
		t := time.NewTimer(m.round(ctx))
		select {
		case <-ctx.Done():
		case <-t.C:
		case <-m.kick:
		}
		t.Stop()
	}
}

// Kick starts a round now, for a result that came in or a check that was just added.
func (m *Manager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// reload brings the checks in line with the settings, which the panel or a restored
// backup may have changed. Entries nobody could have saved in the panel are left out.
func (m *Manager) reload() {
	m.loadMu.Lock()
	defer m.loadMu.Unlock()
	snap := m.st.Snapshot()
	now := m.now()
	m.mu.Lock()
	defer m.mu.Unlock()
	m.loaded, m.alerts = now, snap.Alerts
	m.servers = []serverRef{{Local, "This server (core)"}}
	known := map[string]bool{Local: true}
	for _, a := range snap.Servers {
		m.servers = append(m.servers, serverRef{a.ID, a.Name})
		known[a.ID] = true
	}
	for id := range m.lists {
		if !known[id] {
			delete(m.lists, id)
		}
	}
	keep := map[string]bool{}
	var added []*check
	if snap.Uptime != nil {
		for _, sc := range snap.Uptime.Checks {
			clean, err := CheckURL(sc.URL)
			if err != nil || sc.ID == "" || keep[sc.ID] || checkExpect(sc.Expect) != nil || len(keep) >= MaxChecks {
				continue
			}
			sc.URL = clean
			keep[sc.ID] = true
			c := m.checks[sc.ID]
			if c == nil {
				c = &check{UptimeCheck: sc}
				if r, ok := m.old[sc.ID]; ok {
					c.restore(r)
				}
				m.checks[sc.ID] = c
				added = append(added, c)
				continue
			}
			before := c.UptimeCheck
			c.UptimeCheck = sc
			if target(before.URL) != target(sc.URL) || before.Expect != sc.Expect || before.Off != sc.Off {
				c.reset()
				c.next = now
			}
			if hostOf(before.URL) != hostOf(sc.URL) {
				c.hist = history{}
			}
		}
	}
	for id := range m.checks {
		if !keep[id] {
			delete(m.checks, id)
			m.dirty = true
		}
	}
	m.old = nil
	// Spread over the minute, so 200 checks are 3 or 4 a second and not a burst. A
	// single new one runs right away.
	for i, c := range added {
		c.next = now.Add(interval * time.Duration(i) / time.Duration(len(added)))
	}
}

// round starts what is due, decides, and returns how long to sleep unless something
// happens before.
func (m *Manager) round(ctx context.Context) time.Duration {
	m.mu.Lock()
	stale := m.now().Sub(m.loaded) >= interval
	m.mu.Unlock()
	if stale {
		m.reload()
	}
	m.syncLater(ctx)
	wait := m.start(ctx)
	m.decideLater(ctx)
	m.tell()
	m.mu.Lock()
	old := m.now().Sub(m.saved)
	save := (len(m.checks) > 0 && old >= saveEvery) || (m.dirty && old >= retry)
	m.mu.Unlock()
	if save && ctx.Err() == nil {
		m.save()
	}
	return wait
}

// start opens the checks that are due, as far as there is room, and returns when the
// next one is. What is left over starts when a running try ends and wakes the scheduler.
//
// A site that does not answer holds its place until the time limit, and a dead server
// can have a hundred of them. They share a part of the places, so the others are still
// checked every minute.
func (m *Manager) start(ctx context.Context) time.Duration {
	m.mu.Lock()
	defer m.mu.Unlock()
	now, wait := m.now(), interval
	var due []*check
	last := map[string]*check{} // the latest try on each server
	for _, c := range m.checks {
		switch {
		case !c.active() || c.trying:
		case c.next.After(now):
			wait = min(wait, c.next.Sub(now))
		default:
			due = append(due, c)
		}
		if l := last[c.place()]; !c.checked.IsZero() && (l == nil || c.checked.After(l.checked)) {
			last[c.place()] = c
		}
	}
	slices.SortFunc(due, func(a, b *check) int {
		return cmp.Or(a.rank()-b.rank(), a.next.Compare(b.next), strings.Compare(a.ID, b.ID))
	})
	for _, c := range due {
		l := last[c.place()]
		slow := c.reason != "" || (l != nil && l.reason != "")
		if m.busy == atOnce || (slow && m.slow == slowAt) {
			continue
		}
		// Once a server did not accept a connection, the next tries give up sooner.
		quick := c.noConn || (l != nil && l.noConn)
		c.trying = true
		m.busy++
		if slow {
			m.slow++
		}
		sc := c.UptimeCheck
		go func() {
			began := m.now()
			r := m.probe(ctx, sc.URL, sc.Expect, quick)
			r.began, r.at = began, m.now()
			m.mu.Lock()
			c.trying = false
			m.busy--
			if slow {
				m.slow--
			}
			// Cut off by the shutdown, it says nothing about the site. And the check may
			// have been edited, paused or removed in the meantime.
			if ctx.Err() == nil && m.checks[sc.ID] == c && c.active() && c.URL == sc.URL && c.Expect == sc.Expect {
				m.take(c, r)
			}
			m.Kick()
			m.mu.Unlock()
		}()
	}
	return wait
}

// place is what checks have in common that fail together: their server. For an address
// typed by hand that is the IP it was found at.
func (c *check) place() string {
	if c.Kind == KindURL {
		return cmp.Or(c.addr, hostOf(c.URL))
	}
	return c.Server + "/" // unlike any host
}

// rank orders the checks that are due: first those that are about to be called down, so
// that the first alert does not wait for all the others, and last those known to fail.
func (c *check) rank() int {
	switch {
	case c.fails > 0 && c.fails < downAfter:
		return -c.fails
	case c.reason == "":
		return 0
	}
	return 1
}

// each calls fn for 0 to n-1, a few at the same time.
func each(n int, fn func(int)) {
	var wg sync.WaitGroup
	next := make(chan int)
	for range min(n, atOnce) {
		wg.Go(func() {
			for i := range next {
				fn(i)
			}
		})
	}
	for i := range n {
		next <- i
	}
	close(next)
	wg.Wait()
}

// take adds one result to a check. m.mu is held.
func (m *Manager) take(c *check, r result) {
	lastReason := c.reason
	d := r.at.Sub(c.counted)
	if d >= 2*interval && d < maxGap {
		// It had to wait for others that hold their places. What was true before
		// still was for most of that time.
		m.count(c, r.at.Add(-interval), d-interval, lastReason == "", 0)
		d = interval
	}
	c.checked, c.status, c.took, c.reason, c.noRoute, c.noConn = r.at, r.status, r.took, r.reason, r.noRoute, r.noConn
	if !r.certEnd.IsZero() {
		c.certEnd = r.certEnd
	}
	if r.addr != "" {
		c.addr = r.addr
	}
	if d <= 0 || d >= maxGap {
		d = interval
	}
	c.counted = r.at

	from, wait := c.next, interval
	if r.ok() {
		if m.offline.Open {
			m.backOnline(r.at)
		}
		c.lastOK = r.at
		m.countFailures(c)
		c.clearFails()
		m.count(c, r.at, d, true, r.took)
		if c.down.Open {
			m.sayUp(c, r.at, lastReason)
		}
	} else if !m.offline.Open {
		if c.fails++; c.fails == 1 {
			c.failSince = r.at
		}
		m.count(c, r.at, d, false, 0)
		if !c.down.Open && c.fails < downAfter {
			from, wait = r.began, retry
		}
	}
	// Keep to the check's own rhythm, so that checks stay spread over the minute.
	next := from.Add(wait)
	if c.next.After(r.at) || !next.After(r.at) {
		next = r.at.Add(wait)
	}
	c.next = next
}

// count puts the time up to at into the history, a failure only once it is clear that it
// is not the core that is offline. m.mu is held.
func (m *Manager) count(c *check, at time.Time, d time.Duration, ok bool, took time.Duration) {
	secs := max(uint32(d/time.Second), 1)
	switch {
	case ok || c.down.Open:
		c.hist.add(at, secs, ok, took)
	case !m.offline.Open:
		c.pending = append(c.pending, failure{at, secs})
	}
}

// countFailures puts the failures held back into the history. m.mu is held.
func (m *Manager) countFailures(c *check) {
	for _, f := range c.pending {
		c.hist.add(f.at, f.secs, false, 0)
	}
	c.pending = nil
}

// failed lists the checks that failed often enough to be called down. m.mu is held.
func (m *Manager) failed() []*check {
	var out []*check
	for _, c := range m.checks {
		if c.active() && c.fails >= downAfter && !c.down.Open {
			out = append(out, c)
		}
	}
	return out
}

// decideLater decides in the background when there is something to decide: it may have
// to wait for a server or for DNS.
func (m *Manager) decideLater(ctx context.Context) {
	m.mu.Lock()
	offline := m.offline.Open
	needed := len(m.failed()) > 0
	if offline {
		needed = m.now().Sub(m.tried) >= interval
	}
	if m.deciding || !needed {
		m.redo = m.redo || needed
		m.mu.Unlock()
		return
	}
	m.deciding, m.redo = true, false
	m.mu.Unlock()
	m.background(func() {
		again := true
		if offline {
			m.lookForNetwork(ctx)
		} else {
			again = m.decide(ctx)
		}
		m.mu.Lock()
		m.deciding = false
		again = again || m.redo
		m.mu.Unlock()
		if again {
			m.Kick()
		}
	})
}

// decide calls checks down after their third failure, unless their domain was switched
// off meanwhile or it is the core that has no network. It reports whether there is
// something to do now; if not, it has to wait for the result of a try.
func (m *Manager) decide(ctx context.Context) bool {
	m.mu.Lock()
	list := m.failed()
	servers := map[string]bool{} // and whether its sites are needed too
	for _, c := range list {
		if c.Kind != KindURL {
			servers[c.Server] = servers[c.Server] || c.Kind == KindSite
		}
	}
	m.mu.Unlock()
	if len(servers) > 0 {
		m.readAll(ctx, servers, 30*time.Second)
		m.settle()
	}
	all, sure, asked := m.allFail()
	if !sure {
		return asked
	}
	offline := all && !m.hasNetwork(ctx)
	if ctx.Err() != nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.dirty = true
	if offline {
		m.goOffline()
		return true
	}
	// Only those whose domain was looked at above; more may have failed since.
	for _, c := range m.failed() {
		if slices.Contains(list, c) {
			m.countFailures(c)
			c.down.open(c.failSince)
		}
	}
	return true
}

// allFail reports whether every watched host fails right now. The checks are spread
// over a minute, so the last try of the others can be older than this outage. Then it is
// not sure, and some of them are made due; asked reports whether that is new.
func (m *Manager) allFail() (all, sure, asked bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var since time.Time
	for _, c := range m.failed() {
		if c.failSince.After(since) {
			since = c.failSince
		}
	}
	hosts := map[string]bool{} // and whether it was tried since
	var others []*check
	for _, c := range m.checks {
		if !c.active() {
			continue
		}
		if !c.lastOK.Before(since) {
			return false, true, false
		}
		host := hostOf(c.URL)
		hosts[host] = hosts[host] || !c.checked.Before(since)
		others = append(others, c)
	}
	// One host cannot tell a dead site from a dead network: it is simply down.
	if since.IsZero() || len(hosts) < 2 {
		return false, true, false
	}
	need := min(len(hosts), atOnce)
	for _, tried := range hosts {
		if tried {
			need--
		}
	}
	if need <= 0 {
		return true, true, false
	}
	now := m.now()
	slices.SortFunc(others, func(a, b *check) int { return cmp.Or(a.rank()-b.rank(), strings.Compare(a.ID, b.ID)) })
	for _, c := range others {
		if host := hostOf(c.URL); need > 0 && !hosts[host] {
			hosts[host] = true
			need--
			if !c.trying && c.next.After(now) {
				c.next, asked = now, true
			}
		}
	}
	return false, false, asked
}

// hasNetwork is the control for "everything fails". It asks no third party: only the
// DNS server the core uses anyway, for names it uses anyway. Any answer, even "no such
// name", means the network works and the sites are really down. An error does not count
// as one: Docker's own DNS server gives the same error when it can't reach the next.
// So that one broken zone does not look like a dead network, the hosts the alerts go to
// are asked for as well. Without a watched name to ask for, only "no route" from every
// check counts as no network.
func (m *Manager) hasNetwork(ctx context.Context) bool {
	m.mu.Lock()
	var names []string
	routed, watched := false, false
	for _, c := range m.checks {
		if !c.active() {
			continue
		}
		watched = true
		routed = routed || (c.reason != "" && !c.noRoute)
		// A name without a dot is a container or a machine nearby, found without
		// leaving the server.
		host := hostOf(c.URL)
		if _, err := netip.ParseAddr(host); err != nil && strings.Contains(host, ".") && !slices.Contains(names, host) {
			names = append(names, host)
		}
	}
	m.tried = m.now()
	channels := []string{hostOf(m.alerts.WebhookURL), m.alerts.SMTPHost, hostOf(m.alerts.NtfyURL)}
	if m.alerts.TelegramToken != "" {
		channels = append(channels, "api.telegram.org")
	}
	m.mu.Unlock()
	if len(names) == 0 {
		return routed || !watched
	}
	slices.Sort(names)
	names = names[:min(len(names), 3)]
	watchedNames := len(names)
	for _, host := range channels {
		if _, err := netip.ParseAddr(host); err != nil && strings.Contains(host, ".") {
			names = append(names, host)
		}
	}
	ok := make([]bool, len(names))
	each(len(names), func(i int) { ok[i] = m.answers(ctx, names[i], i >= watchedNames) })
	return slices.Contains(ok, true)
}

// goOffline holds everything until the network is back: what failed so far was not the
// sites' fault. m.mu is held.
func (m *Manager) goOffline() {
	since := m.now()
	for _, c := range m.checks {
		if c.fails > 0 && !c.down.Open && c.failSince.Before(since) {
			since = c.failSince
		}
	}
	for _, c := range m.checks {
		if !c.down.Open {
			c.clearFails()
		}
	}
	m.offline.open(since)
}

// lookForNetwork ends the offline state once names resolve again. A site that answers
// ends it too, see take.
func (m *Manager) lookForNetwork(ctx context.Context) {
	m.mu.Lock()
	wait := m.now().Sub(m.tried) < interval
	m.mu.Unlock()
	if wait || !m.hasNetwork(ctx) || ctx.Err() != nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.offline.Open {
		m.backOnline(m.now())
	}
}

// backOnline starts counting from zero, soon, so a site that is really down is told
// about within a minute or so. m.mu is held.
func (m *Manager) backOnline(now time.Time) {
	m.sayOnline(now)
	i := 0
	for _, c := range m.checks {
		c.clearFails()
		c.counted = time.Time{}
		if c.active() {
			c.next = now.Add(retry * time.Duration(i) / time.Duration(len(m.checks)))
			i++
		}
	}
}
