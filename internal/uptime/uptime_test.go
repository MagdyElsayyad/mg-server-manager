package uptime

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

// rig runs a manager on a fake clock, with fake sites, servers, DNS and alerts.
type rig struct {
	t    *testing.T
	m    *Manager
	st   *store.Store
	path string

	mu       sync.Mutex
	clock    time.Time
	bad      map[string]string // host -> reason it fails
	noRoute  bool
	certEnd  map[string]time.Time
	dnsDown  bool
	resolves string            // the one name that is found all the same
	names    map[string][]Name // server -> what it serves
	offline  map[string]bool   // servers that do not answer
	siteRead int
	tries    []string // hosts, in order
	busy     int
	most     int
	sent     []string // "server|state|message"
	sendErr  error
}

func (r *rig) Domains(_ context.Context, server string) ([]Name, error) {
	return r.list(server, KindDomain)
}
func (r *rig) Sites(_ context.Context, server string) ([]Name, error) {
	r.mu.Lock()
	r.siteRead++
	r.mu.Unlock()
	return r.list(server, KindSite)
}

func (r *rig) list(server, kind string) ([]Name, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.offline[server] {
		return nil, errors.New("it is offline")
	}
	var out []Name
	for _, n := range r.names[server] {
		if n.Kind == kind {
			out = append(out, n)
		}
	}
	return out, nil
}

func newRig(t *testing.T) *rig {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(filepath.Join(dir, "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	_ = st.Update(func(s *store.State) error {
		s.Servers = []store.Agent{{ID: "web1", Name: "web-1"}}
		s.Alerts.WebhookURL = "https://hooks.example/secret"
		return nil
	})
	r := &rig{t: t, st: st, path: filepath.Join(dir, "uptime.json.gz"), clock: time.Date(2027, 1, 10, 12, 0, 0, 0, time.UTC),
		bad: map[string]string{}, certEnd: map[string]time.Time{}, names: map[string][]Name{}, offline: map[string]bool{}}
	r.start()
	return r
}

// start makes a manager as a fresh process would.
func (r *rig) start() {
	r.m = New(r.st, r, r.path, func(_ context.Context, server string, _ store.AlertSettings, e alerts.Event) error {
		r.mu.Lock()
		defer r.mu.Unlock()
		if r.sendErr != nil {
			return r.sendErr
		}
		r.sent = append(r.sent, server+"|"+e.State+"|"+e.Message)
		return nil
	})
	r.m.now = r.now
	r.m.background = func(fn func()) { fn() }
	r.m.answers = func(_ context.Context, name string, _ bool) bool {
		r.mu.Lock()
		defer r.mu.Unlock()
		return !r.dnsDown || name == r.resolves
	}
	r.m.probe = func(_ context.Context, u string, _ int, _ bool) result {
		host := hostOf(u)
		r.mu.Lock()
		r.busy++
		r.most = max(r.most, r.busy)
		r.tries = append(r.tries, host)
		out := result{status: 200, took: 80 * time.Millisecond, reason: r.bad[host], certEnd: r.certEnd[host]}
		out.noRoute = r.noRoute && out.reason != ""
		r.mu.Unlock()
		time.Sleep(time.Millisecond)
		r.mu.Lock()
		r.busy--
		r.mu.Unlock()
		return out
	}
	r.m.mu.Lock()
	r.m.loaded, r.m.saved = r.now(), r.now()
	for _, c := range r.m.checks { // New spread them with the real clock
		c.next = r.now()
	}
	r.m.mu.Unlock()
}

func (r *rig) now() time.Time { r.mu.Lock(); defer r.mu.Unlock(); return r.clock }

// run lets d go by, waking the manager as its own timer would.
func (r *rig) run(d time.Duration) {
	end := r.now().Add(d)
	for {
		wait := max(r.m.round(context.Background()), time.Second)
		if r.idle(); len(r.m.kick) > 0 {
			<-r.m.kick
			continue
		}
		if next := r.now().Add(wait); next.After(end) {
			r.mu.Lock()
			r.clock = end
			r.mu.Unlock()
			return
		}
		r.mu.Lock()
		r.clock = r.clock.Add(wait)
		r.mu.Unlock()
	}
}

// idle waits until every try has ended. The clock stands still meanwhile.
func (r *rig) idle() {
	for busy := true; busy; {
		time.Sleep(50 * time.Microsecond)
		r.m.mu.Lock()
		busy = r.m.busy > 0
		r.m.mu.Unlock()
	}
}

func (r *rig) set(host, reason string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.bad[host] = reason; reason == "" {
		delete(r.bad, host)
	}
}

func (r *rig) add(urls ...string) {
	r.t.Helper()
	for _, u := range urls {
		if err := r.m.Add(Input{URL: &u}); err != nil {
			r.t.Fatal(err)
		}
	}
}

// want compares the alerts sent since the last call; each needs only to contain the text.
func (r *rig) want(texts ...string) {
	r.t.Helper()
	r.mu.Lock()
	got := r.sent
	r.sent = nil
	r.mu.Unlock()
	ok := len(got) == len(texts)
	for i := 0; ok && i < len(got); i++ {
		ok = strings.Contains(got[i], texts[i])
	}
	if !ok {
		r.t.Fatalf("alerts sent:\n  %s\nwant:\n  %s", strings.Join(got, "\n  "), strings.Join(texts, "\n  "))
	}
}

func (r *rig) view(name string) View {
	r.t.Helper()
	for _, v := range r.m.Status().Checks {
		if v.Name == name {
			return v
		}
	}
	r.t.Fatalf("no check named %s", name)
	return View{}
}

func (r *rig) state(name, want string) {
	r.t.Helper()
	if v := r.view(name); v.State != want {
		r.t.Fatalf("%s is %q (%s), want %q", name, v.State, v.Reason, want)
	}
}

func domain(name string) Name {
	return Name{Name: name, Primary: name, Kind: KindDomain, HTTPS: true, Enabled: true}
}

func TestDownAndUp(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com/health?key=hush", "https://b.example.com")
	r.state("a.example.com/health", "waiting")
	r.run(5 * time.Minute)
	r.state("a.example.com/health", "up")
	r.want()

	r.set("a.example.com", "it answered HTTP 502 Bad Gateway")
	r.run(time.Minute + 5*time.Second)
	r.state("a.example.com/health", "failing")
	r.want() // one or two failures say nothing yet
	r.run(45 * time.Second)
	r.state("a.example.com/health", "down")
	r.want("local|firing|a.example.com/health is down: it answered HTTP 502 Bad Gateway (since 2027-01-10 12:0")
	r.run(10 * time.Minute)
	r.want()
	r.set("a.example.com", "")
	r.run(time.Minute)
	r.want("local|resolved|a.example.com/health is up again after 12 min")
	r.state("a.example.com/health", "up")
	v := r.view("a.example.com/health")
	if v.Day < 25 || v.Day > 45 || v.Month != v.Day || v.AvgMs != 80 {
		t.Fatalf("uptime after 6 good and 11 bad minutes: %.1f%% / %.1f%%, %d ms", v.Day, v.Month, v.AvgMs)
	}
	if v := r.view("b.example.com"); v.Day != 100 {
		t.Fatalf("the other site: %v", v.Day)
	}
}

func TestShortFailuresCountButDoNotAlert(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com")
	r.run(3 * time.Minute)
	for i := range 6 {
		r.set("a.example.com", "the connection was refused")
		for r.view("a.example.com").Fails < 1+i%2 { // one or two failed tries
			r.run(time.Second)
		}
		r.set("a.example.com", "")
		r.run(2 * time.Minute)
	}
	r.want()
	r.state("a.example.com", "up")
	if v := r.view("a.example.com"); v.Day >= 100 || v.Day < 50 {
		t.Fatalf("the failed tries must show in the history: %v", v.Day)
	}
}

func TestCooldownDelaysButNeverLoses(t *testing.T) {
	r := newRig(t) // the default cooldown is 60 minutes
	r.add("https://a.example.com", "https://b.example.com")
	r.run(time.Minute)
	r.set("a.example.com", "the connection was refused")
	r.run(3 * time.Minute)
	r.want("firing|a.example.com is down")
	r.set("a.example.com", "")
	r.run(3 * time.Minute)
	r.want("resolved|a.example.com is up again")

	// Down again and back within the cooldown: nothing, also no "up again".
	r.set("a.example.com", "the connection was refused")
	r.run(5 * time.Minute)
	r.set("a.example.com", "")
	r.run(5 * time.Minute)
	r.want()
	// Down again, and still down when the cooldown ends: told then.
	r.set("a.example.com", "the connection was refused")
	r.run(20 * time.Minute)
	r.want()
	r.run(30 * time.Minute)
	r.want("firing|a.example.com is down: the connection was refused (since 2027-01-10 12:")
	r.run(3 * time.Hour)
	r.want()
	r.set("a.example.com", "")
	r.run(2 * time.Minute)
	r.want("resolved|a.example.com is up again after 3 h")
}

func TestOfflineCore(t *testing.T) {
	r := newRig(t)
	var urls []string
	for i := range 20 {
		urls = append(urls, fmt.Sprintf("https://site%02d.example.com", i))
	}
	r.add(urls...)
	r.run(10 * time.Minute)
	for i := range 20 {
		r.set(fmt.Sprintf("site%02d.example.com", i), "the core's DNS server gave no answer for its name")
	}
	r.dnsDown = true
	r.run(15 * time.Minute)
	r.want("local|firing|The core seems to be offline")
	r.state("site03.example.com", "unknown")
	if r.m.Status().Offline.IsZero() {
		t.Fatal("the page does not say so")
	}
	r.dnsDown = false
	for i := range 19 {
		r.set(fmt.Sprintf("site%02d.example.com", i), "")
	}
	r.run(3 * time.Minute)
	// The last one is really down: it gets its own alert once the network is back.
	r.want("local|resolved|The core is online again after 1", "local|firing|site19.example.com is down")
	for i := range 19 {
		if v := r.view(fmt.Sprintf("site%02d.example.com", i)); v.Day != 100 || v.State != "up" {
			t.Fatalf("%s: %v%% %s, the core's outage must not count", v.Name, v.Day, v.State)
		}
	}
}

func TestEverySiteDownIsNotOffline(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com", "https://c.example.com")
	r.run(5 * time.Minute)
	for _, h := range []string{"a", "b", "c"} { // their one server died; DNS still works
		r.set(h+".example.com", "no answer within 10 seconds")
	}
	r.run(3 * time.Minute)
	r.mu.Lock()
	slices.Sort(r.sent)
	r.mu.Unlock()
	r.want("a.example.com is down", "b.example.com is down", "c.example.com is down")
}

func TestOthersAreTriedBeforeCallingItOffline(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com")
	r.run(50 * time.Second)
	r.add("http://203.0.113.6") // comes up 50 seconds after the first, so after its third try
	r.run(2*time.Minute + 5*time.Second)
	r.set("a.example.com", "the core's DNS server gave no answer for its name")
	r.dnsDown = true
	r.run(2 * time.Minute)
	r.want("firing|a.example.com is down")
}

func TestOneHostIsNeverOffline(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://a.example.com/api")
	r.run(2 * time.Minute)
	r.set("a.example.com", "the core's DNS server gave no answer for its name")
	r.dnsDown = true
	r.run(3 * time.Minute)
	r.want("a.example.com", "a.example.com")
}

func TestOfflineWithAddressesOnly(t *testing.T) {
	r := newRig(t)
	r.add("http://203.0.113.5", "http://203.0.113.6")
	r.run(2 * time.Minute)
	r.dnsDown = true // nobody asks it: there is no name to ask for
	r.noRoute = true
	r.set("203.0.113.5", "the core has no route to it")
	r.set("203.0.113.6", "the core has no route to it")
	r.run(4 * time.Minute)
	r.want("The core seems to be offline")
	r.noRoute = false
	r.set("203.0.113.5", "")
	r.set("203.0.113.6", "")
	r.run(2 * time.Minute)
	r.want("The core is online again")
}

func TestAlertThatReachedNobody(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com")
	r.run(2 * time.Minute)
	r.set("a.example.com", "the connection was refused")
	r.sendErr = errors.Join(fmt.Errorf("webhook: %w", &url.Error{Op: "Post", URL: "https://hooks.example/secret", Err: errors.New("EOF")}))
	if s := quiet(r.sendErr); strings.Contains(s, "secret") || !strings.Contains(s, "EOF") {
		t.Fatalf("logged: %s", s)
	}
	r.run(2*time.Minute + 30*time.Second)
	r.want()
	r.sendErr = nil
	r.run(3 * time.Minute)
	r.want("firing|a.example.com is down") // sent again, whatever the cooldown
	r.set("a.example.com", "")
	r.run(2 * time.Minute)
	r.want("is up again")

	// Never delivered while it lasted: told once it is over.
	r.set("b.example.com", "the connection was refused")
	r.sendErr = errors.New("EOF")
	r.run(30 * time.Minute)
	r.sendErr = nil
	r.set("b.example.com", "")
	r.run(2 * time.Minute)
	r.want("resolved|b.example.com was down for 30 min and is up again: the connection was refused")

	// One of two channels worked: sending again would only repeat it there.
	both := store.AlertSettings{WebhookURL: "https://hooks.example/x", SMTPHost: "mail.example.com", SMTPTo: "a@example.com"}
	if reachedNobody(both, errors.Join(errors.New("webhook: EOF"))) || !reachedNobody(both, errors.Join(errors.New("a"), errors.New("b"))) {
		t.Fatal("reachedNobody")
	}
	four := both
	four.TelegramToken, four.TelegramChat, four.NtfyURL = "t", "1", "https://ntfy.example/x"
	a, b, c, d := errors.New("webhook: EOF"), errors.New("email: EOF"), errors.New("telegram: EOF"), errors.New("ntfy: EOF")
	if reachedNobody(four, errors.Join(a, b)) || !reachedNobody(four, errors.Join(a, b, c, d)) {
		t.Fatal("reachedNobody does not count Telegram and ntfy")
	}
}

func TestRestartKeepsState(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com")
	r.run(3 * time.Minute)
	r.set("a.example.com", "the connection was refused")
	r.run(3 * time.Minute)
	r.want("a.example.com is down")
	before := r.view("a.example.com")
	r.m.save()
	if fi, err := os.Stat(r.path); err != nil || fi.Mode().Perm() != 0o600 {
		t.Fatalf("history file: %v %v", fi, err)
	}

	r.start()
	after := r.view("a.example.com")
	if after.State != "down" || !after.Since.Equal(before.Since) || after.Day != before.Day || !slices.Equal(after.Bars, before.Bars) {
		t.Fatalf("after a restart: %+v\nbefore: %+v", after, before)
	}
	r.run(5 * time.Minute)
	r.want() // told already
	r.set("a.example.com", "")
	r.run(2 * time.Minute)
	r.want("a.example.com is up again after")

	// Stopped after a first failure: not "up", and not counted as down either.
	r.set("b.example.com", "the connection was refused")
	for r.view("b.example.com").Fails == 0 {
		r.run(time.Second)
	}
	r.m.save()
	r.start()
	r.state("b.example.com", "failing")
	r.set("b.example.com", "")

	// A damaged file costs the history, nothing else.
	if err := os.WriteFile(r.path, []byte("not gzip"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.start()
	r.run(2 * time.Minute)
	r.state("a.example.com", "up")
}

func TestRunSavesAtTheEnd(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { r.m.Run(ctx); close(done) }()
	for i := 0; r.view("a.example.com").State != "up"; i++ {
		if i > 500 {
			t.Fatal("never checked")
		}
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-done
	r.start()
	r.state("a.example.com", "up")
}

func TestWatchedDomains(t *testing.T) {
	r := newRig(t)
	r.names[Local] = []Name{domain("panel.example.com"), {Name: "off.example.com", Kind: KindDomain},
		{Name: "*.example.com", Kind: KindSite, Enabled: true}, {Name: `~^(.+)\.example\.com$`, Kind: KindSite, Enabled: true},
		{Name: ".example.com", Kind: KindSite, Enabled: true}, {Name: "_", Kind: KindSite, Enabled: true},
		{Name: "old.example.com", Primary: "old.example.com", Kind: KindSite, Enabled: true}}
	r.names["web1"] = []Name{domain("shop.example.com")}
	got, unread := r.m.Candidates(context.Background())
	var names []string
	for _, c := range got {
		names = append(names, c.Server+"/"+c.Name+"/"+c.Kind)
	}
	if want := "local/old.example.com/site local/panel.example.com/domain web1/shop.example.com/domain"; strings.Join(names, " ") != want || len(unread) != 0 {
		t.Fatalf("candidates: %v %v, want %s", names, unread, want)
	}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "old.example.com"}, {Local, "panel.example.com"}, {"web1", "shop.example.com"}}); err != nil {
		t.Fatal(err)
	}
	if got, _ := r.m.Candidates(context.Background()); len(got) != 0 {
		t.Fatalf("still offered: %v", got)
	}
	r.run(2 * time.Minute)
	if u := r.view("old.example.com").URL; u != "http://old.example.com/" {
		t.Fatalf("a site without HTTPS: %s", u)
	}

	// The alert carries the server's name.
	r.set("shop.example.com", "the connection was refused")
	r.run(2 * time.Minute)
	r.want("web1|firing|shop.example.com is down")

	// Switched off in the gate: no alert, no history, and no "up again".
	r.set("panel.example.com", "the connection was refused")
	r.names[Local][0].Enabled = false
	r.run(5 * time.Minute)
	r.want()
	r.state("panel.example.com", "gone")
	// The first two failed tries came from switching it off, not from an outage.
	if v := r.view("panel.example.com"); v.Day != 100 {
		t.Fatalf("switching a domain off counted as downtime: %v", v.Day)
	}
	r.names["web1"] = nil // removed while it is down
	r.run(20 * time.Minute)
	r.state("shop.example.com", "gone")
	r.want()

	// Back on: checked again.
	r.set("panel.example.com", "")
	r.names[Local][0].Enabled = true
	r.run(15 * time.Minute)
	r.state("panel.example.com", "up")
	r.want()
}

func TestServerThatDied(t *testing.T) {
	r := newRig(t)
	r.names["web1"] = []Name{domain("shop.example.com")}
	r.names[Local] = []Name{domain("panel.example.com")}
	if err := r.m.Watch(context.Background(), []Pick{{"web1", "shop.example.com"}, {Local, "panel.example.com"}}); err != nil {
		t.Fatal(err)
	}
	r.run(time.Minute)
	r.offline["web1"] = true
	r.set("shop.example.com", "no answer within 10 seconds")
	r.run(3 * time.Minute)
	r.want("web1|firing|shop.example.com is down")
	// Also when the core restarts while the server is gone, and so knows no names of it.
	r.m.save()
	r.start()
	r.run(30 * time.Minute)
	r.state("shop.example.com", "down")
	r.want()
}

func TestDomainGetsCertificateAndMoves(t *testing.T) {
	r := newRig(t)
	d := domain("shop.example.com")
	d.HTTPS = false
	r.names[Local] = []Name{d}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "shop.example.com"}}); err != nil {
		t.Fatal(err)
	}
	id := r.view("shop.example.com").ID
	p := "/health"
	if err := r.m.Edit(id, Input{Path: &p}); err != nil {
		t.Fatal(err)
	}
	r.run(2 * time.Minute)
	r.names[Local] = nil
	r.names["web1"] = []Name{domain("shop.example.com")}
	_, _ = r.m.Candidates(context.Background())
	r.run(11 * time.Minute)
	_, _ = r.m.Candidates(context.Background())
	v := r.view("shop.example.com/health")
	if v.URL != "https://shop.example.com/health" || v.Server != "web1" || v.State != "up" || v.ID != id || v.Day != 100 {
		t.Fatalf("after the move: %+v", v)
	}
}

func TestSitesAreReadRarely(t *testing.T) {
	r := newRig(t)
	r.names[Local] = []Name{domain("a.example.com")}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "a.example.com"}}); err != nil {
		t.Fatal(err)
	}
	r.siteRead = 0
	r.run(time.Hour)
	if r.siteRead != 0 {
		t.Fatalf("nginx -T ran %d times for a domain the gate manages itself", r.siteRead)
	}
}

func TestCertificateWarning(t *testing.T) {
	r := newRig(t)
	r.names[Local] = []Name{domain("own.example.com")}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "own.example.com"}}); err != nil {
		t.Fatal(err)
	}
	r.add("https://old.example.com", "https://own.example.com/health")
	end := r.now().Add(5*24*time.Hour + time.Hour)
	r.certEnd["old.example.com"], r.certEnd["own.example.com"] = end, end
	r.run(3 * time.Hour)
	r.want("local|firing|The certificate of old.example.com ends in 5 days (2027-01-15)") // own.example.com has its own alert
	if !r.view("old.example.com").CertSoon || r.view("own.example.com").CertSoon {
		t.Fatal("certSoon")
	}
	r.m.save()
	r.start()
	r.run(time.Hour)
	r.want()
	r.certEnd["old.example.com"] = end.Add(90 * 24 * time.Hour)
	r.run(2 * time.Minute)
	r.want("resolved|The certificate of old.example.com was renewed and now ends on 2027-04-15")
}

func TestMutePauseEditRemove(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com")
	r.run(time.Minute)
	a, yes, no := r.view("a.example.com").ID, true, false
	if err := r.m.Edit(a, Input{Mute: &yes}); err != nil {
		t.Fatal(err)
	}
	r.set("a.example.com", "the connection was refused")
	r.run(5 * time.Minute)
	r.want()
	r.state("a.example.com", "down")
	if err := r.m.Edit(a, Input{Off: &yes}); err != nil {
		t.Fatal(err)
	}
	r.tries = nil
	r.run(5 * time.Minute)
	if r.state("a.example.com", "off"); slices.Contains(r.tries, "a.example.com") {
		t.Fatal("a paused check was tried")
	}
	if err := r.m.Edit(a, Input{Off: &no, Mute: &no}); err != nil {
		t.Fatal(err)
	}
	r.run(2 * time.Minute)
	r.want("a.example.com is down")
	// Another address is another site: nothing of the old state counts.
	u := "https://c.example.com"
	if err := r.m.Edit(a, Input{URL: &u}); err != nil {
		t.Fatal(err)
	}
	r.run(2 * time.Minute)
	r.want()
	if v := r.view("c.example.com"); v.State != "up" || v.Day != 100 {
		t.Fatalf("after the edit: %+v", v)
	}
	b := "https://b.example.com/"
	var in *InputError
	if err := r.m.Edit(a, Input{URL: &b}); !errors.As(err, &in) {
		t.Fatalf("the same address twice: %v", err)
	}
	if err := r.m.Remove(a); err != nil {
		t.Fatal(err)
	}
	if err := r.m.Remove(a); !errors.Is(err, ErrNotFound) {
		t.Fatalf("removed twice: %v", err)
	}
	r.m.save()
	if n := len(r.m.Status().Checks); n != 1 {
		t.Fatalf("%d checks left", n)
	}
}

func TestLimitsAndSpread(t *testing.T) {
	r := newRig(t)
	for i := range MaxChecks + 5 {
		r.names["web1"] = append(r.names["web1"], domain(fmt.Sprintf("s%03d.example.com", i)))
	}
	var picks []Pick
	for _, n := range r.names["web1"] {
		picks = append(picks, Pick{"web1", n.Name})
	}
	var in *InputError
	if err := r.m.Watch(context.Background(), picks); !errors.As(err, &in) {
		t.Fatalf("too many: %v", err)
	}
	if err := r.m.Watch(context.Background(), picks[:MaxChecks]); err != nil {
		t.Fatal(err)
	}
	u := "https://one.more.example"
	if err := r.m.Add(Input{URL: &u}); !errors.As(err, &in) || len(r.m.Status().Checks) != MaxChecks {
		t.Fatalf("one more: %v", err)
	}
	r.run(2 * time.Minute)
	first := r.now()
	r.tries, r.most = nil, 0
	r.run(10 * time.Second)
	if n := len(r.tries); n < 20 || n > 60 {
		t.Fatalf("%d of %d checks in %s: not spread over the minute", n, MaxChecks, r.now().Sub(first))
	}
	// After a long sleep everything is due at once.
	r.clock = r.clock.Add(time.Hour)
	r.run(time.Second)
	if r.most > atOnce {
		t.Fatalf("%d tries at the same time", r.most)
	}

	// A hand-edited backup cannot bring in what the panel refuses.
	_ = r.st.Update(func(s *store.State) error {
		s.Uptime.Checks = []store.UptimeCheck{{ID: "x", URL: "file:///etc/passwd"}, {ID: "", URL: "http://a.example.com/"},
			{ID: "y", URL: "http://user:hush@a.example.com/"}, {ID: "z", URL: "http://ok.example.com/", Kind: KindURL}}
		return nil
	})
	r.run(2 * time.Minute)
	if l := r.m.Status().Checks; len(l) != 1 || l[0].ID != "z" {
		t.Fatalf("loaded: %+v", l)
	}

	// One with too many entries still lets the panel remove and change them.
	_ = r.st.Update(func(s *store.State) error {
		s.Uptime.Checks = nil
		for i := range MaxChecks + 2 {
			s.Uptime.Checks = append(s.Uptime.Checks, store.UptimeCheck{ID: fmt.Sprint(i), Kind: KindURL, URL: fmt.Sprintf("http://s%03d.example.com/", i)})
		}
		return nil
	})
	mute := true
	if err := r.m.Edit("1", Input{Mute: &mute}); err != nil {
		t.Errorf("edit with too many: %v", err)
	}
	if err := r.m.Remove("1"); err != nil {
		t.Errorf("remove with too many: %v", err)
	}
	if err := r.m.Add(Input{URL: &u}); !errors.As(err, &in) {
		t.Errorf("add with too many: %v", err)
	}
}

func TestSpan(t *testing.T) {
	for d, want := range map[time.Duration]string{20 * time.Second: "less than a minute", 12 * time.Minute: "12 min", 60 * time.Minute: "1 h",
		125 * time.Minute: "2 h 5 min", 25 * time.Hour: "1 day 1 h", 48 * time.Hour: "2 days", 76 * time.Hour: "3 days 4 h", 70 * time.Minute: "1 h 10 min"} {
		if got := span(d); got != want {
			t.Errorf("%s: %q, want %q", d, got, want)
		}
	}
}

// nginx often has one block for HTTP that only redirects, for several names, and one
// for HTTPS per name. The site is what HTTPS visitors get.
func TestSiteWithSeparateHTTPSBlock(t *testing.T) {
	r := newRig(t)
	site := func(name string, https bool) Name {
		return Name{Name: name, Primary: "example.com", Kind: KindSite, HTTPS: https, Enabled: true}
	}
	r.names[Local] = []Name{site("example.com", false), site("www.example.com", false)}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "example.com"}}); err != nil {
		t.Fatal(err)
	}
	r.names[Local] = append(r.names[Local], site("example.com", true), site("www.example.com", true))
	r.run(15 * time.Minute) // the names are read again
	if u := r.view("example.com").URL; u != "https://example.com/" {
		t.Fatalf("a check from before the HTTPS block: %s", u)
	}
	if got, _ := r.m.Candidates(context.Background()); len(got) != 1 || !got[0].HTTPS {
		t.Fatalf("offered: %+v", got)
	}
	if err := r.m.Watch(context.Background(), []Pick{{Local, "www.example.com"}}); err != nil {
		t.Fatal(err)
	}
	if u := r.view("www.example.com").URL; u != "https://www.example.com/" {
		t.Fatalf("a new check: %s", u)
	}
}

// The process stops while alerts are still on their way: they are sent after the start.
func TestRestartWhileSending(t *testing.T) {
	r := newRig(t)
	r.add("https://a.example.com", "https://b.example.com", "https://old.example.com")
	r.run(2 * time.Minute)
	r.m.send = func(store.AlertSettings, []message) {} // never gets to it
	r.set("a.example.com", "the connection was refused")
	r.certEnd["old.example.com"] = r.now().Add(5*24*time.Hour + time.Hour)
	r.run(3 * time.Minute)
	r.want()
	r.m.save()
	r.start()
	r.run(2 * time.Minute)
	r.mu.Lock()
	slices.Sort(r.sent)
	r.mu.Unlock()
	r.want("firing|The certificate of old.example.com", "firing|a.example.com is down")
	r.m.save()
	r.start()
	r.run(2 * time.Hour)
	r.want() // delivered, so once is enough
}

// Another port of a domain is another service: watching it says nothing about the domain,
// and its certificate is not the one the gate renews.
func TestOtherPortOfOwnDomain(t *testing.T) {
	r := newRig(t)
	r.names[Local] = []Name{domain("own.example.com"), domain("two.example.com")}
	r.add("http://own.example.com:3000/health", "https://two.example.com/health")
	if got, _ := r.m.Candidates(context.Background()); len(got) != 1 || got[0].Name != "own.example.com" {
		t.Fatalf("candidates %+v", got)
	}
	r.add("https://two.example.com:9443")
	r.certEnd["two.example.com"] = r.now().Add(5*24*time.Hour + time.Hour)
	r.run(10 * time.Minute)
	if !r.view("two.example.com:9443").CertSoon || r.view("two.example.com/health").CertSoon {
		t.Fatal("certSoon")
	}
}

func TestCertificateOfTypedAddressOnOwnDomain(t *testing.T) {
	r := newRig(t)
	r.names["web1"] = []Name{domain("own.example.com")}
	r.add("https://own.example.com/health", "https://old.example.com")
	end := r.now().Add(5*24*time.Hour + time.Hour)
	r.certEnd["own.example.com"], r.certEnd["old.example.com"] = end, end
	var later []func() // the servers take a while to answer
	r.m.background = func(fn func()) { later = append(later, fn) }
	r.run(2 * time.Minute)
	if len(later) != 1 || r.view("own.example.com/health").CertSoon {
		t.Fatalf("%d reads started, and it warns before it knows", len(later))
	}
	r.m.background = func(fn func()) { fn() }
	later[0]()
	r.run(time.Hour)
	r.want("The certificate of old.example.com ends")
	if r.siteRead != 0 {
		t.Fatal("the sites were read too")
	}
	// A server that can't be asked must not hold the warning back for good.
	r.offline["web1"] = true
	r.start()
	r.add("https://late.example.com")
	r.certEnd["late.example.com"] = end
	r.run(5 * time.Minute)
	r.mu.Lock()
	sent := strings.Join(r.sent, "\n")
	r.mu.Unlock()
	if !strings.Contains(sent, "The certificate of late.example.com ends") {
		t.Fatalf("sent: %s", sent)
	}
}

// All sites are in one DNS zone and that zone is broken. The core still finds the host
// its alerts go to, so it is not offline.
func TestBrokenZoneIsNotOffline(t *testing.T) {
	for _, host := range []string{"hooks.example", "ntfy.example", "api.telegram.org"} {
		t.Run(host, func(t *testing.T) {
			r := newRig(t)
			_ = r.st.Update(func(s *store.State) error {
				s.Alerts.NtfyURL, s.Alerts.TelegramToken, s.Alerts.TelegramChat = "https://ntfy.example/x", "t", "1"
				return nil
			})
			r.start()
			r.add("https://a.example.com", "https://b.example.com")
			r.run(2 * time.Minute)
			r.dnsDown, r.resolves = true, host
			for _, h := range []string{"a", "b"} {
				r.set(h+".example.com", "the core's DNS server gave no answer for its name")
			}
			r.run(3 * time.Minute)
			r.mu.Lock()
			slices.Sort(r.sent)
			r.mu.Unlock()
			r.want("a.example.com is down", "b.example.com is down")
		})
	}
}

func TestReloadsAtOnce(t *testing.T) {
	r := newRig(t)
	stop := make(chan struct{})
	var wg sync.WaitGroup
	for range 3 {
		wg.Go(func() {
			for {
				select {
				case <-stop:
					return
				default:
					r.m.reload()
				}
			}
		})
	}
	lost := 0
	for i := range 150 {
		r.add(fmt.Sprintf("https://s%03d.example.com", i))
		if len(r.m.Status().Checks) != i+1 {
			lost++
		}
	}
	close(stop)
	wg.Wait()
	if lost > 0 {
		t.Fatalf("%d of 150 new checks were not there right after they were added", lost)
	}
}
