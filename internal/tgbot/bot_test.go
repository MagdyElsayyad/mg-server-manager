package tgbot

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/bcrypt"
)

const (
	owner = int64(4242)
	pin   = "246810"
	token = "123456:not-a-real-token-only-for-tests"
)

type sent struct {
	method string
	params map[string]any
}

type rig struct {
	mu      sync.Mutex    // sent, calls and records, which slow jobs add to
	block   chan struct{} // when set, Call waits for it
	t       *testing.T
	bot     *Bot
	set     Settings
	on      bool
	now     time.Time
	servers []Server
	sent    []sent
	calls   []string // "server METHOD path body"
	records []string
	answers map[string]string // "METHOD path" -> JSON; a path without one answers 404
	updates [][]update        // one list per getUpdates
	offsets []any
	stop    context.CancelFunc
	nextID  int64
}

const storageJSON = `{"disk":{"total":107374182400,"used":85899345920},
"totals":{"images":6000000000,"volumes":5000000000,"containers":1000000,"logs":4000000000,"buildCache":4500000000},
"containers":[{"name":"small","own":2097152,"logs":0},{"name":"big","own":3000000000,"logs":2900000000}],
"images":[{"tags":["app:previous"],"size":700000000,"shared":0,"containers":0},
 {"tags":["<none>:<none>"],"size":300000000,"shared":100000000,"containers":0},
 {"tags":[],"size":50000000,"shared":0,"containers":1}],
"volumes":[{"name":"data","size":4000000000,"refs":1}],
"cleanup":{"buildCache":4400000000,"images":2,"imagesSize":900000000}}`

func newRig(t *testing.T) *rig {
	hash, err := bcrypt.GenerateFromPassword([]byte(pin), bcrypt.MinCost)
	if err != nil {
		t.Fatal(err)
	}
	r := &rig{t: t, set: Settings{Token: token, Chat: owner, PINHash: string(hash)}, on: true, now: time.Unix(1_800_000_000, 0),
		servers: []Server{{"local", "web-1"}},
		answers: map[string]string{
			"GET /docker/storage": storageJSON,
			"POST /docker/prune":  `{"reclaimed":1048576}`,
		}}
	r.bot = New(r, r.api)
	r.bot.now = func() time.Time { return r.now }
	r.bot.spawn = func(f func()) { f() }
	return r
}

func (r *rig) Bot() (Settings, bool) { return r.set, r.on }
func (r *rig) Servers() []Server     { return r.servers }

func (r *rig) Call(_ context.Context, server, method, path string, body any) (int, []byte, error) {
	if r.block != nil {
		<-r.block
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	b, _ := json.Marshal(body)
	r.calls = append(r.calls, server+" "+method+" "+path+" "+string(b))
	if a, ok := r.answers[method+" "+path]; ok {
		return 200, []byte(a), nil
	}
	return 404, []byte("404 page not found"), nil
}

func (r *rig) Record(server, action string, ok bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if !ok {
		action = "FAILED " + action
	}
	r.records = append(r.records, server+": "+action)
}

func (r *rig) api(_ context.Context, _, method string, params, out any) error {
	var p map[string]any
	b, _ := json.Marshal(params)
	_ = json.Unmarshal(b, &p)
	if method != "getUpdates" {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.sent = append(r.sent, sent{method, p})
		if m, ok := out.(*message); ok {
			m.Date = r.now.Unix() // Telegram's time of the message
		}
		return nil
	}
	r.offsets = append(r.offsets, p["offset"])
	if len(r.updates) == 0 {
		r.stop()
		return nil
	}
	b, _ = json.Marshal(r.updates[0])
	r.updates = r.updates[1:]
	return json.Unmarshal(b, out)
}

func (r *rig) message(chatID, from int64, kind, text string) update {
	r.nextID++
	return update{ID: r.nextID, Message: &message{ID: 100 + r.nextID, From: &user{from}, Chat: chat{chatID, kind}, Date: r.now.Unix(), Text: text}}
}

func (r *rig) button(chatID, from int64, kind, data string) update {
	r.nextID++
	var u update
	raw, _ := json.Marshal(map[string]any{"update_id": r.nextID, "callback_query": map[string]any{
		"id": "cb", "from": map[string]any{"id": from}, "data": data,
		"message": map[string]any{"message_id": 5, "chat": map[string]any{"id": chatID, "type": kind}},
	}})
	_ = json.Unmarshal(raw, &u)
	return u
}

func (r *rig) type_(text string) {
	r.bot.handle(context.Background(), r.set, r.message(owner, owner, "private", text))
}

func (r *rig) press(data string) {
	r.bot.handle(context.Background(), r.set, r.button(owner, owner, "private", data))
}

// said is the text of every message sent since the last call.
func (r *rig) said() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for _, s := range r.sent {
		if s.method == "sendMessage" {
			b, _ := json.Marshal(s.params["reply_markup"])
			out = append(out, s.params["text"].(string)+" "+string(b))
		}
	}
	r.sent = nil
	return strings.Join(out, "\n")
}

func (r *rig) prunes() (n int) {
	for _, c := range r.calls {
		if strings.Contains(c, "prune") || strings.Contains(c, "cleanup") {
			n++
		}
	}
	return n
}

func wants(t *testing.T, got string, parts ...string) {
	t.Helper()
	for _, p := range parts {
		if !strings.Contains(got, p) {
			t.Errorf("no %q in:\n%s", p, got)
		}
	}
}

// Anyone can write to a bot: only the chat's own person gets an answer or a cleanup.
func TestStrangersGetNothing(t *testing.T) {
	r := newRig(t)
	r.press("c:local") // the owner waits for a PIN
	r.sent, r.calls = nil, nil
	for name, u := range map[string]update{
		"another chat":              r.message(1, 1, "private", "/storage"),
		"another chat with the PIN": r.message(1, 1, "private", pin),
		"someone else in the chat":  r.message(owner, 7, "private", pin),
		"a group":                   r.message(owner, owner, "group", pin),
		"another's button":          r.button(1, 1, "private", "s:local"),
		"another in the chat":       r.button(owner, 7, "private", "c:local"),
	} {
		r.bot.handle(context.Background(), r.set, u)
		if len(r.sent) != 0 || len(r.calls) != 0 {
			t.Errorf("%s: sent %v, called %v", name, r.sent, r.calls)
		}
	}
	// The owner's cleanup still waits.
	r.type_(pin)
	if r.prunes() != 2 {
		t.Errorf("calls: %v", r.calls)
	}
}

func TestStorageDetails(t *testing.T) {
	r := newRig(t)
	r.type_("/storage")
	got := r.said()
	wants(t, got, "web-1: 80.0 GB of 100.0 GB used (80%)", "Container logs: 3.7 GB")
	wants(t, got, "build cache up to 4.1 GB", "untagged images 190.7 MB", "c:local", "f:local", "set max-size")
	// The biggest comes first, and a named image is not counted as removable.
	if strings.Index(got, "big:") > strings.Index(got, "small:") {
		t.Errorf("order:\n%s", got)
	}
	r.servers = append(r.servers, Server{"ab12", "worker"})
	r.type_("/storage")
	wants(t, r.said(), "Which server?", `"s:local"`, `"s:ab12"`)
	if r.prunes() != 0 {
		t.Error("looking removed something")
	}
}

func TestCleanupNeedsThePIN(t *testing.T) {
	r := newRig(t)
	r.press("c:local")
	wants(t, r.said(), "send the bot's PIN", `"force_reply":true`)
	if r.prunes() != 0 {
		t.Fatal("removed before the PIN")
	}

	r.type_("111111")
	if r.sent[0].method != "deleteMessage" {
		t.Errorf("first: %+v", r.sent[0])
	}
	wants(t, r.said(), "Wrong PIN")
	if r.prunes() != 0 {
		t.Fatal("removed with a wrong PIN")
	}

	r.type_(pin)
	if r.sent[0].method != "deleteMessage" {
		t.Errorf("first: %+v", r.sent[0])
	}
	wants(t, r.said(), "freed 2.0 MB")
	want := []string{`local POST /docker/prune {"what":"buildcache"}`, `local POST /docker/prune {"what":"images"}`}
	if strings.Join(r.calls, "|") != strings.Join(want, "|") {
		t.Errorf("calls: %v", r.calls)
	}
	wants(t, strings.Join(r.records, "|"), "FAILED Wrong PIN", "local: Removed unused Docker data")

	// One PIN, one cleanup.
	r.type_(pin)
	wants(t, r.said(), "Nothing waits for a PIN")
	if r.prunes() != 2 {
		t.Errorf("calls: %v", r.calls)
	}
}

func TestPINExpiresAndChanges(t *testing.T) {
	r := newRig(t)
	r.press("c:local")
	r.now = r.now.Add(pinFor + time.Second)
	r.type_(pin)
	wants(t, r.said(), "Nothing waits for a PIN")

	r.press("c:local")
	other, _ := bcrypt.GenerateFromPassword([]byte("999999"), bcrypt.MinCost)
	r.set.PINHash = string(other)
	r.type_("999999")
	wants(t, r.said(), "Nothing waits for a PIN")

	r.press("c:local")
	r.press("x")
	r.type_("999999")
	wants(t, r.said(), "Canceled", "Nothing waits for a PIN")
	if r.prunes() != 0 {
		t.Errorf("calls: %v", r.calls)
	}
}

func TestPINLockout(t *testing.T) {
	r := newRig(t)
	for range 5 {
		r.press("c:local")
		r.type_("111111")
	}
	r.press("c:local")
	r.type_(pin) // right, but too late
	wants(t, r.said(), "Too many tries")
	if r.prunes() != 0 {
		t.Errorf("calls: %v", r.calls)
	}
}

// What is typed while a cleanup waits is removed from the chat, digits or not.
func TestTextWhileWaiting(t *testing.T) {
	r := newRig(t)
	r.press("c:local")
	r.sent = nil
	r.type_("my pin is 246810")
	if r.sent[0].method != "deleteMessage" || r.prunes() != 0 {
		t.Errorf("sent %+v, calls %v", r.sent, r.calls)
	}
	wants(t, r.said(), "digits only")
}

func TestOldAgent(t *testing.T) {
	r := newRig(t)
	delete(r.answers, "GET /docker/storage")
	r.press("s:local")
	wants(t, r.said(), "Could not read the storage of web-1", "update it")
	r.press("f:local")
	wants(t, r.said(), "Could not measure the folders", "update it")
	r.press("s:gone")
	wants(t, r.said(), "no longer in the gate")
}

func TestFolders(t *testing.T) {
	r := newRig(t)
	r.answers["GET /disk/folders"] = `{"folders":[{"path":"/opt","size":200000000},
	 {"path":"/var","size":9000000000,"children":[{"path":"/var/log","size":2000000000},{"path":"/var/tmp","size":5}]}],"timedOut":true}`
	r.press("f:local")
	got := r.said()
	wants(t, got, "/var: 8.4 GB", "/var/log: 1.9 GB", "time limit")
	if strings.Contains(got, "/var/tmp") || strings.Index(got, "/opt") < strings.Index(got, "/var:") {
		t.Error(got)
	}
}

// A PIN is an answer only when it was typed after the question, and soon after it:
// Telegram may hand both over hours later.
func TestPINTypedAtAnotherTime(t *testing.T) {
	r := newRig(t)
	for _, ago := range []time.Duration{time.Second, -pinFor - time.Second} {
		r.press("c:local")
		u := r.message(owner, owner, "private", pin)
		u.Message.Date = r.now.Add(-ago).Unix()
		r.said()
		r.bot.handle(context.Background(), r.set, u)
		wants(t, r.said(), "within the 2 minutes")
	}
	if r.prunes() != 0 {
		t.Errorf("calls: %v", r.calls)
	}
}

// A slow job does not stop the bot from hearing the chat, and is not started twice.
func TestSlowJobsRunBesideTheChat(t *testing.T) {
	r := newRig(t)
	var wg sync.WaitGroup
	r.bot.spawn = func(f func()) { wg.Go(f) }
	r.block = make(chan struct{})
	r.press("s:local")
	r.press("s:local")
	r.type_("/help")
	wants(t, r.said(), "Still working", "/cancel")
	close(r.block)
	wg.Wait()
	wants(t, r.said(), "web-1: 80.0 GB")
	r.press("s:local") // done, so it may run again
	wg.Wait()
	wants(t, r.said(), "web-1: 80.0 GB")
}

// The greeting goes out once the bot hears the chat, not before it dropped the backlog.
func TestWelcomeAfterTheBacklog(t *testing.T) {
	r := newRig(t)
	r.bot.Welcome()
	r.updates = [][]update{{r.message(owner, owner, "private", "/storage")}, {}}
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	r.bot.Run(ctx)
	if got := r.said(); strings.Count(got, "bot is on") != 1 || len(r.calls) != 0 {
		t.Errorf("calls %v, said:\n%s", r.calls, got)
	}
}

// What was sent while the bot was off, and an old command, are not acted on.
func TestRunDropsTheBacklog(t *testing.T) {
	r := newRig(t)
	old := r.message(owner, owner, "private", "/storage")
	stale := r.message(owner, owner, "private", "/storage")
	stale.Message.Date = r.now.Add(-staleMsg - time.Second).Unix()
	fresh := r.message(owner, owner, "private", "/help")
	r.updates = [][]update{{old}, {stale, fresh}}
	ctx, cancel := context.WithCancel(context.Background())
	r.stop = cancel
	r.bot.Run(ctx)
	got := r.said()
	if len(r.calls) != 0 || strings.Count(got, "/cancel – ") != 1 || !strings.Contains(got, "more than 5 minutes old") {
		t.Errorf("calls %v, said:\n%s", r.calls, got)
	}
	// -1 first, then after what came.
	if r.offsets[0] != float64(-1) || r.offsets[1] != float64(old.ID+1) || r.offsets[2] != float64(fresh.ID+1) {
		t.Errorf("offsets: %v", r.offsets)
	}
}
