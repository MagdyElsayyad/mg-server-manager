package server

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/audit"
	"servergate/internal/fleet"
	"servergate/internal/store"
	"servergate/internal/uptime"
)

// ---- activity log -----------------------------------------------------------------

// activity is the log of what is done through the panel, and what recording it needs.
type activity struct {
	log *audit.Log
	ctx context.Context // ends when the gate stops

	mu   sync.Mutex
	seen map[string]time.Time // pages with a secret, by who had them open last and when
}

func newActivity(ctx context.Context, dir string) *activity {
	path := ""
	if dir != "" {
		path = filepath.Join(dir, "activity.jsonl")
	}
	a := &activity{log: audit.Open(path, audit.DefaultMax), ctx: ctx, seen: map[string]time.Time{}}
	context.AfterFunc(ctx, a.log.Flush)
	return a
}

// A deed is one kind of request worth a line. do starts with its verb and holds {it}
// where the thing it is done to is named.
type deed struct{ route, do string }

// deeds are the routes of the core, then those of one server (after /api/s/{sid}).
// Any other request that changes something is logged as its method and path.
var deeds = []deed{
	{"POST /api/logout", "sign out"},
	{"POST /api/servers", "add server {it}"},
	{"PUT /api/servers/{server}", "change server {it}"},
	{"DELETE /api/servers/{server}", "remove server {it}"},
	{"GET /api/servers/{server}/token", "view the install token of server {it}"},
	{"POST /api/servers/{server}/token", "make a new install token for server {it}"},
	{"POST /api/apps", "add app {it}"},
	{"GET /api/apps/{app}", openApp},
	{"PUT /api/apps/{app}", "change app {it}"},
	{"DELETE /api/apps/{app}", "delete app {it}"},
	{"POST /api/apps/{app}/key", "make a new deploy key for app {it}"},
	{"POST /api/apps/{app}/secret", "make a new webhook secret for app {it}"},
	{"POST /api/apps/{app}/auto", "switch auto-deploy of app {it}"},
	{"POST /api/apps/{app}/check", checkApp},
	{"POST /api/apps/{app}/deploy", "start a deploy of app {it}"},
	{"POST /api/apps/{app}/cancel", "cancel a deploy of app {it}"},
	{"POST /api/apps/{app}/targets", "add a server to app {it}"},
	{"PUT /api/apps/{app}/targets/{target}", "change {it}"},
	{"DELETE /api/apps/{app}/targets/{target}", "remove {it}"},
	{"PUT /api/security/allowlist", "change the allowlist"},
	{"PUT /api/security/cloudflare", "switch Cloudflare trust"},
	{"PUT /api/telegram-bot", "switch the Telegram bot on, with a new PIN"},
	{"DELETE /api/telegram-bot", "switch the Telegram bot off"},
	{"POST /api/backup", "download a settings backup"},
	{"POST /api/restore", restore},
	{"POST /api/2fa/setup", "start setting up two-factor sign-in"},
	{"POST /api/2fa/enable", "switch two-factor sign-in on"},
	{"POST /api/2fa/recovery-codes", "make new two-factor recovery codes"},
	{"POST /api/2fa/disable", "switch two-factor sign-in off"},
	{"POST /api/uptime/checks", addUptime},
	{"POST /api/uptime/watch", "start watching domains and sites"},
	{"PUT /api/uptime/checks/{check}", "change the uptime check of {it}"},
	{"DELETE /api/uptime/checks/{check}", "stop watching {it}"},

	{"POST /containers/{container}/start", "start container {it}"},
	{"POST /containers/{container}/stop", "stop container {it}"},
	{"POST /containers/{container}/restart", "restart container {it}"},
	{"POST /containers/{container}/memory-limit", "change the memory limit of container {it}"},
	{"DELETE /containers/{container}", "delete container {it}"},
	{"POST /docker/prune", "remove unused Docker data"},
	{"POST /docker/cleanup", cleanUp},
	{"DELETE /metrics/peaks", "clear the server's recorded peaks"},
	{"DELETE /metrics/containers/peaks", "clear the recorded peaks of every container"},
	{"DELETE /metrics/container/{name}/peaks", "clear the recorded peaks of container {it}"},
	// The app's name is only in the body, which is never read here.
	{"POST /pm2/{daemon}/{id}/start", "start PM2 app number {it}"},
	{"POST /pm2/{daemon}/{id}/stop", "stop PM2 app number {it}"},
	{"POST /pm2/{daemon}/{id}/restart", "restart PM2 app number {it}"},
	{"POST /pm2/{daemon}/{id}/delete", "delete PM2 app number {it}"},
	{"POST /domains", "add domain {it}"},
	{"PUT /domains/{domain}", "change domain {it}"},
	{"DELETE /domains/{domain}", "delete domain {it}"},
	{"POST /domains/{domain}/cert", "request a certificate for {it}"},
	{"POST /domains/{domain}/probe", probe},
	{"POST /domains/conflicts", ""}, // the domain form asks while a name is typed
	{"PUT /backup", "replace the domains with those of a backup"},
	{"POST /nginx/test", testNginx},
	{"POST /nginx/reload", "reload nginx"},
	{"PUT /alerts/settings", "change the alert settings"},
	{"POST /alerts/test", "send a test alert"},
	// Which of the two is only in the body as well.
	{"POST /update", "request an update or an update check"},
	{"POST /deploys/{id}/cancel", "cancel deploy run {it}"},
}

// openApp is the one read that is logged once per visit, not once per request: the
// page asks again every few seconds.
const openApp = "open app {it}, which shows its webhook secret"

// addUptime names the address once it is saved: before that it is only in the body.
const addUptime = "add {it} to the uptime checks"

// uptimeName is a watched address as the Uptime page names it: host and path, without
// the query, which may hold a key.
func uptimeName(raw string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	return u.Host + strings.TrimSuffix(u.EscapedPath(), "/")
}

// These answer 200 whatever came of them: finish reads the outcome in their answer.
const (
	checkApp  = "check app {it} for new commits"
	restore   = "restore a settings backup"
	cleanUp   = "clean up Docker"
	probe     = "check whether {it} reaches the server"
	testNginx = "test the nginx config"
)

// verbs has the past tense of each verb that starts a deed.
var verbs = map[string]string{
	"add": "Added", "cancel": "Canceled", "change": "Changed", "check": "Checked", "clean": "Cleaned",
	"clear": "Cleared", "delete": "Deleted", "download": "Downloaded", "make": "Made", "open": "Opened", "reload": "Reloaded",
	"remove": "Removed", "replace": "Replaced", "request": "Requested", "restart": "Restarted", "restore": "Restored",
	"send": "Sent", "sign": "Signed", "start": "Started", "stop": "Stopped", "switch": "Switched", "test": "Tested", "view": "Viewed",
}

// matchDeed finds the deed of a request and the variables in its path. known is false
// for a route that is not in deeds.
func matchDeed(method, path string) (do string, vars map[string]string, known bool) {
	sid := ""
	if rest, ok := strings.CutPrefix(path, "/api/s/"); ok {
		sid, path, _ = strings.Cut(rest, "/")
		path = "/" + path
	}
	got := strings.Split(path, "/")
next:
	for _, d := range deeds {
		m, route, _ := strings.Cut(d.route, " ")
		if m != method || strings.HasPrefix(route, "/api/") == (sid != "") {
			continue
		}
		want := strings.Split(route, "/")
		if len(want) != len(got) {
			continue
		}
		vars = map[string]string{"sid": sid}
		for i, w := range want {
			if strings.HasPrefix(w, "{") {
				vars[strings.Trim(w, "{}")] = got[i]
			} else if w != got[i] {
				continue next
			}
		}
		return d.do, vars, true
	}
	return "", map[string]string{"sid": sid}, false
}

// record logs every request that changes something, the sign-ins, and the pages that
// show a secret. It never logs or keeps a body, a query or a header.
func (s *Server) record(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		read := r.Method == http.MethodGet || r.Method == http.MethodHead
		switch {
		case strings.HasPrefix(p, "/hooks/") && !read:
			s.recordHook(next, w, r)
		case !strings.HasPrefix(p, "/api/"):
			next.ServeHTTP(w, r)
		case p == "/api/login" && !read:
			s.recordSignIn(next, w, r)
		default:
			do, vars, known := matchDeed(r.Method, p)
			if known && do == "" || read && !known {
				next.ServeHTTP(w, r)
				return
			}
			// Read now: signing out ends the session. Without one the request is refused
			// and changes nothing, so strangers cannot fill the log with it.
			ss, token, ok := s.session(r)
			if !ok {
				next.ServeHTTP(w, r)
				return
			}
			s.recordDeed(next, w, r, ss.User, token, do, vars)
		}
	})
}

func (s *Server) recordDeed(next http.Handler, w http.ResponseWriter, r *http.Request, user, token, do string, vars map[string]string) {
	e := audit.Entry{User: user, IP: s.clientIP(r).String()}
	visit := fmt.Sprintf("%x|%s|%s", sha256.Sum256([]byte(token)), e.IP, r.URL.Path)
	if do == openApp && s.acts.stillOpen(visit) {
		next.ServeHTTP(w, r)
		return
	}
	// Names are looked up before the action, which may remove what they belong to.
	sub := s.subject(r.Context(), vars)
	e.Server, e.Name = sub.server, sub.serverName
	rec := &recorder{ResponseWriter: w, ctx: r.Context(), head: capped{max: 4 << 10}}
	switch do {
	case checkApp, restore, cleanUp, probe: // long when there is much to tell
		rec.head.max = 1 << 20
	}
	ended := false
	save := func() {
		e.Status = rec.code
		if e.Status == 0 && ended && r.Context().Err() == nil {
			e.Status = http.StatusOK // what net/http sends for a handler that wrote nothing
		}
		s.finish(&e, r, do, vars, sub, rec)
		if do == openApp {
			if !e.OK {
				return
			}
			s.acts.opened(visit)
		}
		s.acts.log.Add(e)
	}
	// Restarting the gate's own container ends the gate while the request still waits.
	// Log it then, rather than never.
	stop := context.AfterFunc(s.acts.ctx, func() {
		e := e
		e.Action = phrase(do, r, sub.it, 0, false)
		s.acts.log.Add(e)
	})
	defer func() {
		if stop() {
			save()
		}
	}()
	next.ServeHTTP(rec, r)
	ended = true
}

// phrase says what was done, or, when it was not (or got no answer), what was tried.
func phrase(do string, r *http.Request, it string, status int, done bool) string {
	if do == "" {
		return r.Method + " " + r.URL.Path
	}
	do = strings.TrimSpace(strings.Replace(do, "{it}", it, 1))
	verb, rest, _ := strings.Cut(do, " ")
	switch {
	case status == 0:
		return "Asked to " + do
	case !done:
		return "Tried to " + do
	}
	return verbs[verb] + " " + rest
}

// finish fills in the outcome, and what is only known once the action ran.
func (s *Server) finish(e *audit.Entry, r *http.Request, do string, vars map[string]string, sub subject, rec *recorder) {
	e.OK = e.Status >= 200 && e.Status < 400
	done, answer := e.OK, rec.head.b // a test that finds a problem is done, but not OK
	it, more := sub.it, ""
	if do == addUptime {
		it = "an address" // only in the body until it is saved
	}
	if e.OK {
		switch do {
		case addUptime:
			if snap := s.st.Snapshot(); snap.Uptime != nil {
				var newest time.Time
				for _, c := range snap.Uptime.Checks {
					if c.Kind == uptime.KindURL && !c.Created.Before(newest) {
						newest, it = c.Created, uptimeName(c.URL)
					}
				}
			}
		case "add server {it}":
			answerField(answer, "id", &e.Server)
			answerField(answer, "name", &it)
			e.Name = it
		case "add app {it}":
			answerField(answer, "name", &it)
		case "add domain {it}":
			var names []string
			if answerField(answer, "names", &names) && len(names) > 0 {
				it = names[0]
			}
		case "start a deploy of app {it}":
			var n int // servers and folders
			if answerField(answer, "servers", &n) {
				more = " to " + count(n, "place")
			}
		case "add a server to app {it}":
			snap := s.st.Snapshot()
			if a := snap.App(vars["app"]); a != nil && len(a.Targets) > 0 {
				t := a.Targets[len(a.Targets)-1]
				e.Server, e.Name = t.Server, s.shownServer(&snap, t.Server)
				more = ": " + t.Dir
			}
		case "switch auto-deploy of app {it}":
			snap := s.st.Snapshot()
			if a := snap.App(vars["app"]); a != nil {
				more = onOff(!a.AutoPaused)
			}
		case "switch Cloudflare trust":
			more = onOff(s.cfSwitch.Load())
		case checkApp:
			answerField(answer, "ok", &e.OK)
			done = e.OK
		case testNginx:
			if answerField(answer, "ok", &e.OK); !e.OK {
				more = ": it has problems"
			}
		case probe:
			var names []struct{ OK bool }
			_ = json.Unmarshal(answer, &names)
			for _, n := range names {
				e.OK = e.OK && n.OK
			}
			if !e.OK {
				more = ": not every name does"
			}
		case restore:
			var servers []struct{ OK bool }
			answerField(answer, "servers", &servers)
			failed := 0
			for _, x := range servers {
				if !x.OK {
					failed++
				}
			}
			if failed > 0 {
				more = ", but not the domains of " + count(failed, "server")
			}
		case cleanUp:
			more, done = cleanedUp(answer)
			e.OK = done
		}
	}
	if !done && rec.gone {
		// The error may only say that nobody waited for the answer: Docker may have finished.
		e.Status = 0
	}
	e.Action = phrase(do, r, it, e.Status, done) + more
}

// cleanedUp names the volumes a cleanup deleted, whose data cannot be recovered. done is
// false when all it has to tell is what went wrong.
func cleanedUp(answer []byte) (more string, done bool) {
	var volumes, problems []string
	var freed uint64
	answerField(answer, "volumes", &volumes)
	answerField(answer, "errors", &problems)
	answerField(answer, "reclaimed", &freed)
	if len(problems) > 0 {
		more = " (" + count(len(problems), "problem") + ")"
	}
	if len(volumes) > 0 {
		for i, v := range volumes {
			if len(v) == 64 { // unnamed: its ID
				volumes[i] = v[:12]
			}
		}
		// The number first: a long line is cut off at its end.
		more += ", deleted " + count(len(volumes), "volume") + ": " + strings.Join(volumes, ", ")
	}
	return more, len(problems) == 0 || len(volumes) > 0 || freed > 0
}

func count(n int, what string) string {
	if n != 1 {
		what += "s"
	}
	return strconv.Itoa(n) + " " + what
}

func onOff(on bool) string {
	if on {
		return " on"
	}
	return " off"
}

// subject is what a request is about, by name.
type subject struct{ server, serverName, it string }

// lookupTimeout bounds the call that finds a name. An action never waits longer for it.
const lookupTimeout = 2 * time.Second

// pathIDRe is what the servers accept as an ID in a path.
var pathIDRe = regexp.MustCompile(`^[a-zA-Z0-9_-][a-zA-Z0-9_.-]{0,127}$`)

func (s *Server) subject(ctx context.Context, vars map[string]string) (sub subject) {
	snap := s.st.Snapshot()
	sub.server = vars["sid"]
	for _, k := range []string{"server", "app", "check", "container", "domain", "name", "id"} {
		if v := vars[k]; v != "" {
			sub.it = v // shown when there is no name
			break
		}
	}
	ctx, cancel := context.WithTimeout(ctx, lookupTimeout)
	defer cancel()
	switch {
	case vars["server"] != "":
		sub.server = vars["server"]
		if a := snap.Server(sub.server); a != nil {
			sub.it = a.Name
		}
	case vars["app"] != "":
		a := snap.App(vars["app"])
		if a == nil {
			break
		}
		sub.it = a.Name
		if id := vars["target"]; id != "" {
			sub.it = "a server of app " + a.Name
			if t := a.Target(id); t != nil {
				sub.server, sub.it = t.Server, t.Dir+" of app "+a.Name
			}
		}
	case vars["check"] != "":
		sub.it = "an address" // removed meanwhile, or never there: its ID tells nobody anything
		if snap.Uptime == nil {
			break
		}
		for _, c := range snap.Uptime.Checks {
			if c.ID == vars["check"] {
				sub.it = uptimeName(c.URL)
				if c.Kind != uptime.KindURL { // a domain or site of one of the servers
					sub.server = c.Server
				}
			}
		}
	case vars["container"] != "" && pathIDRe.MatchString(sub.it):
		var c struct{ Name string }
		if err := (nodeCaller{s}).Call(ctx, sub.server, http.MethodGet, "/containers/"+url.PathEscape(sub.it), nil, &c); err == nil && c.Name != "" {
			sub.it = c.Name
		} else if len(sub.it) == 64 {
			sub.it = sub.it[:12]
		}
	case vars["daemon"] != "":
		// An app's number is only unique within its PM2, and there is one per Linux user.
		of := "with process ID " + vars["daemon"]
		var mem struct {
			PM2 []struct {
				PID  int
				Home string
			}
		}
		_ = nodeCaller{s}.Call(ctx, sub.server, http.MethodGet, "/metrics/memory", nil, &mem)
		for _, d := range mem.PM2 {
			if strconv.Itoa(d.PID) == vars["daemon"] && d.Home != "" {
				of = "in " + d.Home
			}
		}
		sub.it += " of the PM2 " + of
	case vars["domain"] != "":
		list := snap.Domains
		if sub.server != fleet.LocalID { // an agent keeps its own domains
			var out struct{ Domains []store.Domain }
			_ = nodeCaller{s}.Call(ctx, sub.server, http.MethodGet, "/domains", nil, &out)
			list = out.Domains
		}
		for _, d := range list {
			if d.ID == vars["domain"] && d.Primary() != "" {
				sub.it = d.Primary()
			}
		}
	}
	sub.serverName = s.shownServer(&snap, sub.server)
	return sub
}

// shownServer is a server's name in the log, "" for one the core does not know.
func (s *Server) shownServer(snap *store.State, id string) string {
	if id == fleet.LocalID {
		if name := s.localStatus().Hostname; name != "" { // as the panel calls it
			return name
		}
		return "This server (core)"
	}
	if a := snap.Server(id); a != nil {
		return a.Name
	}
	return ""
}

// ---- sign-ins and webhooks ----------------------------------------------------------

// recordSignIn logs the outcome of a sign-in. It counts as one only when the answer
// starts a session: a sign-in may need a second step.
func (s *Server) recordSignIn(next http.Handler, w http.ResponseWriter, r *http.Request) {
	e := audit.Entry{IP: s.clientIP(r).String()}
	// The name that was typed is only in the body, next to the password.
	body := capped{max: 4 << 10}
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.TeeReader(r.Body, &body), r.Body}
	rec := &recorder{ResponseWriter: w, head: capped{max: 4 << 10}}
	defer func() {
		var in struct{ Username, Code string }
		_ = json.NewDecoder(bytes.NewReader(body.b)).Decode(&in)
		clear(body.b)
		e.Status = rec.code
		if user := s.newSession(w.Header()); user != "" {
			e.User, e.OK, e.Action = user, true, "Signed in"
			s.acts.log.Add(e)
			return
		}
		// People type passwords into the name box: only the admin's own name is kept.
		e.User = "unknown"
		if snap := s.st.Snapshot(); in.Username != "" && snap.User(in.Username) != nil {
			e.User = in.Username
		}
		e.Action = "Failed to sign in"
		if body.cut && in.Username == "" {
			e.Action += " with an oversized request" // the sign-in form never sends one
		}
		// The password was right, and the form now asks for the code.
		var needCode bool
		answerField(rec.head.b, "needCode", &needCode)
		// A body too long to read here leaves both empty: the code may well have been in it.
		asked := needCode && in.Username != "" && in.Code == "" && e.Status == http.StatusUnauthorized
		if e.OK = asked || e.Status >= 200 && e.Status < 300; e.OK {
			e.Action = "Began to sign in: another step is needed"
		}
		// A code was sent and refused: wrong, used already, or refused for a while. Only
		// the right password gets this far, so it must not look like a wrong password.
		if needCode && in.Username != "" && in.Code != "" {
			e.Action = "Gave the right password, but the two-factor code was refused"
			s.acts.log.AddUnlimited(e)
			return
		}
		s.acts.log.AddLimited(e)
	}()
	next.ServeHTTP(rec, r)
}

// newSession is the user an answer signs in, "" when it starts no session.
func (s *Server) newSession(h http.Header) string {
	for _, c := range (&http.Response{Header: h}).Cookies() {
		if c.Name == cookieName && c.Value != "" {
			if ss, ok := s.sessions.Get(c.Value); ok {
				return ss.User
			}
		}
	}
	return ""
}

// recordHook logs the webhooks of known apps. Those that start no deploy are folded:
// a git host may send every kind of event, and anyone can send one that is refused.
func (s *Server) recordHook(next http.Handler, w http.ResponseWriter, r *http.Request) {
	e := audit.Entry{User: "webhook", IP: s.clientIP(r).String()}
	rec := &recorder{ResponseWriter: w}
	next.ServeHTTP(rec, r)
	// An unknown app, or an address refused for a while after many bad signatures.
	if rec.code == http.StatusNotFound || rec.code == http.StatusTooManyRequests {
		return
	}
	snap := s.st.Snapshot()
	a := snap.App(strings.TrimPrefix(r.URL.Path, "/hooks/"))
	if a == nil {
		return
	}
	e.Status = rec.code
	e.OK = e.Status >= 200 && e.Status < 300
	switch {
	case e.Status == http.StatusAccepted:
		e.Action = "Started a deploy of app " + a.Name + " after a push"
		s.acts.log.Add(e)
		return
	case e.OK:
		e.Action = "Received a webhook for app " + a.Name + ", nothing to deploy"
	case e.Status >= 500:
		e.Action = "Could not start a deploy of app " + a.Name + " after a push"
	default:
		e.Action = "Refused a webhook for app " + a.Name
	}
	s.acts.log.AddRepeat(e)
}

// ---- pages that show a secret -------------------------------------------------------

// visitGap is how long a page must have been closed to count as opened again.
// The page asks every few seconds, but not while its tab is in the background.
const visitGap = 5 * time.Minute

// stillOpen reports whether this visit is logged already, and keeps it open.
func (a *activity) stillOpen(visit string) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	t, ok := a.seen[visit]
	if !ok || time.Since(t) > visitGap {
		return false
	}
	a.seen[visit] = time.Now()
	return true
}

func (a *activity) opened(visit string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	for k, t := range a.seen {
		if time.Since(t) > visitGap {
			delete(a.seen, k)
		}
	}
	a.seen[visit] = time.Now()
}

// ---- watching an answer -------------------------------------------------------------

// recorder passes an answer on as it is written and notes its status, and its first
// bytes when head has room for them.
type recorder struct {
	http.ResponseWriter
	ctx  context.Context // of the request; nil when gone is not needed
	code int
	gone bool // the client had left before the answer
	head capped
}

func (w *recorder) note(code int) {
	if w.code == 0 && code >= 200 { // 1xx is not the answer yet
		w.code, w.gone = code, w.ctx != nil && w.ctx.Err() != nil
	}
}

func (w *recorder) WriteHeader(code int) {
	w.note(code)
	w.ResponseWriter.WriteHeader(code)
}

func (w *recorder) Write(b []byte) (int, error) {
	w.note(http.StatusOK)
	_, _ = w.head.Write(b)
	return w.ResponseWriter.Write(b)
}

// Flush and FlushError keep streamed answers streaming; Unwrap gives
// http.ResponseController the rest.
func (w *recorder) Flush() { _ = w.FlushError() }

func (w *recorder) FlushError() error {
	w.note(http.StatusOK)
	return http.NewResponseController(w.ResponseWriter).Flush()
}

func (w *recorder) Unwrap() http.ResponseWriter { return w.ResponseWriter }

// capped keeps the first max bytes written to it.
type capped struct {
	b   []byte
	max int
	cut bool // there were more
}

func (c *capped) Write(p []byte) (int, error) {
	n := min(len(p), c.max-len(c.b))
	c.b = append(c.b, p[:n]...)
	c.cut = c.cut || n < len(p)
	return len(p), nil
}

// answerField reads one top-level field of a JSON object whose end may be cut off.
func answerField(b []byte, name string, v any) bool {
	dec := json.NewDecoder(bytes.NewReader(b))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return false
	}
	for dec.More() {
		k, err := dec.Token()
		if err != nil {
			return false
		}
		if k == name {
			return dec.Decode(v) == nil
		}
		var skip json.RawMessage
		if dec.Decode(&skip) != nil {
			return false
		}
	}
	return false
}

// ---- API ------------------------------------------------------------------------------

func (s *Server) getActivity(w http.ResponseWriter, r *http.Request, _ store.User) {
	q := r.URL.Query()
	f := audit.Filter{Server: q.Get("server"), User: q.Get("user"), Text: strings.TrimSpace(q.Get("q")), Limit: 100}
	if len(f.Server) > 64 || len(f.User) > 256 || len(f.Text) > 400 {
		writeErr(w, http.StatusBadRequest, "the filter is too long")
		return
	}
	if v := q.Get("before"); v != "" {
		n, err := strconv.ParseInt(v, 10, 64)
		if err != nil || n < 1 {
			writeErr(w, http.StatusBadRequest, "before must be the id of an entry")
			return
		}
		f.Before = n
	}
	if v := q.Get("limit"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			writeErr(w, http.StatusBadRequest, "limit must be a number")
			return
		}
		f.Limit = max(1, min(n, 200))
	}
	list, more, err := s.acts.log.Page(f)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, "cannot read the activity log: "+err.Error())
		return
	}
	if list == nil {
		list = []audit.Entry{}
	}
	out := map[string]any{"entries": list, "more": more, "maxBytes": 2 * audit.DefaultMax}
	if err := s.acts.log.Err(); err != nil {
		out["problem"] = err.Error()
	}
	writeJSON(w, http.StatusOK, out)
}
