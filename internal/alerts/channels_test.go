package alerts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log"
	"net"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf16"
	"unicode/utf8"

	"servergate/internal/store"
)

// Made up, in the shape Telegram uses.
const (
	testToken = "123456:not-a-real-token-only-for-tests"
	ntfyToken = "tk_madeupfortests"
)

type got struct {
	path, auth, ctype string
	body              map[string]any
}

// fakeService records the one request it expects and gives a fixed answer.
func fakeService(t *testing.T, status int, answer string) (*httptest.Server, *got) {
	t.Helper()
	g := &got{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		g.path, g.auth, g.ctype = r.URL.Path, r.Header.Get("Authorization"), r.Header.Get("Content-Type")
		_ = json.NewDecoder(r.Body).Decode(&g.body)
		w.WriteHeader(status)
		_, _ = io.WriteString(w, answer)
	}))
	t.Cleanup(srv.Close)
	return srv, g
}

func useTelegram(t *testing.T, base string) {
	t.Helper()
	old := telegramAPI
	telegramAPI = base
	t.Cleanup(func() { telegramAPI = old })
}

func TestNotifyTelegram(t *testing.T) {
	for chat, want := range map[string]any{"-1001234567890": float64(-1001234567890), "@example_channel": "@example_channel"} {
		srv, g := fakeService(t, 200, `{"ok":true,"result":{}}`)
		useTelegram(t, srv.URL)
		a := store.AlertSettings{TelegramToken: testToken, TelegramChat: chat}
		e := Event{Key: "k", State: "firing", Message: "Container a_b*c is <down> & [out](x)"}
		if err := NotifyAs(context.Background(), a, "web-1", e); err != nil {
			t.Fatal(err)
		}
		if g.path != "/bot"+testToken+"/sendMessage" || g.ctype != "application/json" {
			t.Errorf("request: %+v", g)
		}
		wantBody := map[string]any{"chat_id": want, "text": "🔴 [web-1] " + e.Message,
			"link_preview_options": map[string]any{"is_disabled": true}}
		if !reflect.DeepEqual(g.body, wantBody) { // so also: no parse_mode
			t.Errorf("body: %v\nwant: %v", g.body, wantBody)
		}
	}
}

func TestNotifyNtfy(t *testing.T) {
	for _, c := range []struct {
		state    string
		priority float64
		tag      string
	}{{"firing", 4, "rotating_light"}, {"resolved", 3, "white_check_mark"}} {
		srv, g := fakeService(t, 200, `{"id":"abc","event":"message"}`)
		a := store.AlertSettings{NtfyURL: srv.URL + "/my-topic", NtfyToken: ntfyToken}
		if err := NotifyAs(context.Background(), a, "🚀 сервер", Event{State: c.state, Message: "Disk is 90% full"}); err != nil {
			t.Fatal(err)
		}
		want := map[string]any{"topic": "my-topic", "title": "🚀 сервер", "message": "Disk is 90% full",
			"priority": c.priority, "tags": []any{c.tag}}
		if g.path != "/" || g.auth != "Bearer "+ntfyToken || !reflect.DeepEqual(g.body, want) {
			t.Errorf("%s: %+v", c.state, g)
		}
	}

	// No token: no Authorization header.
	srv, g := fakeService(t, 200, `{"id":"abc"}`)
	if err := NotifyAs(context.Background(), store.AlertSettings{NtfyURL: srv.URL + "/t"}, "h", Event{Message: "m"}); err != nil || g.auth != "" {
		t.Errorf("without a token: %v, Authorization %q", err, g.auth)
	}
}

// A channel that fails does not stop the others, and the error says which one it was.
func TestNotifyNamesTheFailingChannel(t *testing.T) {
	hook, hg := fakeService(t, 200, "")
	tg, _ := fakeService(t, 400, `{"ok":false,"error_code":400,"description":"Bad Request: chat not found"}`)
	useTelegram(t, tg.URL)
	nt, ng := fakeService(t, 200, `{"id":"abc"}`)
	a := store.AlertSettings{WebhookURL: hook.URL, TelegramToken: testToken, TelegramChat: "42", NtfyURL: nt.URL + "/t"}
	err := NotifyAs(context.Background(), a, "h", Event{State: "firing", Message: "m"})
	if err == nil || err.Error() != "Telegram: Bad Request: chat not found (HTTP 400): check the chat ID, and that you sent the bot /start or added it to the chat" {
		t.Fatalf("error: %v", err)
	}
	if hg.body == nil || ng.body == nil {
		t.Fatal("the other channels were not used")
	}
	if got := Channels(a); !reflect.DeepEqual(got, []string{"webhook", "Telegram", "ntfy"}) {
		t.Fatalf("Channels: %v", got)
	}
}

func TestChannelErrors(t *testing.T) {
	for _, c := range []struct {
		status         int
		answer         string
		telegram, ntfy string // part of the error
	}{
		{401, `{"ok":false,"description":"Unauthorized","code":40101,"error":"unauthorized"}`, "Unauthorized (HTTP 401): check the bot token", "check the access token"},
		{404, `{"ok":false,"description":"Not Found","error":"page not found"}`, "Not Found (HTTP 404): check the bot token", "page not found (HTTP 404)"},
		{403, `{"ok":false,"description":"Forbidden: bot was blocked by the user","error":"forbidden"}`, "by the user (HTTP 403): check the chat ID", "check the access token"},
		{400, `{"ok":false,"description":"Bad Request: group chat was upgraded to a supergroup chat","parameters":{"migrate_to_chat_id":-100777},"error":"x"}`, "chat ID is now -100777", "x (HTTP 400)"},
		{502, "<html>bad gateway</html>", "HTTP 502", "HTTP 502"},
		{200, "<html>welcome</html>", "HTTP 200", "does not answer like an ntfy server"},
		{429, `{"ok":false,"description":"Too Many\nRequests","error":"limit\u001breached"}`, "Too Many Requests (HTTP 429)", "limit reached (HTTP 429)"},
		{400, `{"description":"echo ` + testToken + `","error":"echo ` + ntfyToken + `"}`, "echo *** (", "echo *** ("},
	} {
		srv, _ := fakeService(t, c.status, c.answer)
		useTelegram(t, srv.URL)
		if err := telegram(context.Background(), testToken, "42", "x"); err == nil || !strings.Contains(err.Error(), c.telegram) {
			t.Errorf("telegram, %d: %v", c.status, err)
		}
		if err := ntfy(context.Background(), srv.URL+"/t", ntfyToken, "h", Event{Message: "x"}); err == nil || !strings.Contains(err.Error(), c.ntfy) {
			t.Errorf("ntfy, %d: %v", c.status, err)
		}
	}
}

// Go's HTTP errors hold the address, and Telegram's address holds the token.
func TestTokensNeverLeak(t *testing.T) {
	var logged bytes.Buffer
	old := log.Writer()
	log.SetOutput(&logged)
	t.Cleanup(func() { log.SetOutput(old) })

	closed := httptest.NewServer(http.NotFoundHandler())
	closed.Close()

	followed := false
	elsewhere := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { followed = true }))
	t.Cleanup(elsewhere.Close)
	redirect := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, elsewhere.URL+r.URL.Path, http.StatusTemporaryRedirect)
	}))
	t.Cleanup(redirect.Close)

	release := make(chan struct{})
	silent := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { <-release }))
	t.Cleanup(silent.Close)
	t.Cleanup(func() { close(release) }) // before Close, which waits for the handlers

	garbage, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { garbage.Close() })
	go func() {
		for {
			c, err := garbage.Accept()
			if err != nil {
				return
			}
			// Answers only a request: bytes on a connection that has none yet make net/http
			// itself write a log line.
			go func() {
				defer c.Close()
				if n, _ := c.Read(make([]byte, 4096)); n > 0 {
					_, _ = c.Write([]byte("not http\r\n\r\n"))
				}
			}()
		}
	}()

	for name, base := range map[string]string{"refused": closed.URL, "redirect": redirect.URL, "timeout": silent.URL,
		"garbage": "http://" + garbage.Addr().String(), "bad address": "http://127.0.0.1:bad"} {
		t.Run(name, func(t *testing.T) {
			useTelegram(t, base)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			if name == "timeout" {
				ctx, cancel = context.WithTimeout(context.Background(), 50*time.Millisecond)
			}
			defer cancel()
			a := store.AlertSettings{TelegramToken: testToken, TelegramChat: "42", NtfyURL: base + "/secret-topic", NtfyToken: ntfyToken}
			err := NotifyAs(ctx, a, "h", Event{State: "firing", Message: "m"})
			if err == nil {
				t.Fatal("no error")
			}
			for _, s := range []string{testToken, "not-a-real-token", "/bot", ntfyToken, "secret-topic"} {
				if strings.Contains(err.Error(), s) {
					t.Errorf("the error holds %q: %v", s, err)
				}
			}
			for _, s := range []string{"Telegram: ", "ntfy: "} {
				if !strings.Contains(err.Error(), s) {
					t.Errorf("the error does not name %q: %v", s, err)
				}
			}
			if name == "timeout" && !strings.Contains(err.Error(), "no answer in time") {
				t.Errorf("timeout: %v", err)
			}
		})
	}
	if followed {
		t.Error("a redirect was followed")
	}
	if logged.Len() > 0 {
		t.Errorf("logged: %s", logged.String())
	}
}

func TestLongMessagesAreCut(t *testing.T) {
	srv, g := fakeService(t, 200, `{"ok":true,"id":"abc"}`)
	useTelegram(t, srv.URL)
	long := strings.Repeat("é😀", 3000)
	if err := telegram(context.Background(), testToken, "42", long); err != nil {
		t.Fatal(err)
	}
	text := g.body["text"].(string)
	if n := len(utf16.Encode([]rune(text))); n > telegramMax || n < telegramMax-2 || !strings.HasSuffix(text, "…") || strings.ContainsRune(text, utf8.RuneError) {
		t.Errorf("telegram text: %d units, ends %q", n, text[len(text)-8:])
	}
	if err := ntfy(context.Background(), srv.URL+"/t", "", strings.Repeat("ü", 500), Event{Message: long}); err != nil {
		t.Fatal(err)
	}
	msg, title := g.body["message"].(string), g.body["title"].(string)
	if len(msg) > ntfyMax || len(msg) < ntfyMax-6 || strings.ContainsRune(msg, utf8.RuneError) || len(title) > ntfyTitleMax {
		t.Errorf("ntfy message %d bytes, title %d bytes", len(msg), len(title))
	}

	one := func(rune) int { return 1 }
	for in, want := range map[string]string{"": "", "abc": "abc", "abcd": "ab…", "a\xffb": "a\uFFFDb"} {
		if got := shorten(in, 3, one); got != want {
			t.Errorf("shorten(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestCheckChannels(t *testing.T) {
	ok := []store.AlertSettings{
		{},
		{TelegramToken: testToken, TelegramChat: "42"},
		{TelegramToken: testToken, TelegramChat: "-1001234567890"},
		{TelegramToken: testToken, TelegramChat: "@example_channel"},
		{NtfyURL: "https://ntfy.sh/my_topic-1"},
		{NtfyURL: "http://203.0.113.5:8080/t/"},
		{NtfyURL: "http://192.168.1.20:8080/t/", NtfyToken: ntfyToken},
		{NtfyURL: "http://127.0.0.1/t", NtfyToken: ntfyToken},
		{NtfyURL: "http://[fd00::5]/t", NtfyToken: ntfyToken},
		{NtfyURL: "http://localhost:8080/t", NtfyToken: ntfyToken},
	}
	for _, a := range ok {
		if err := CheckChannels(a); err != nil {
			t.Errorf("%+v: %v", a, err)
		}
	}
	bad := []store.AlertSettings{
		{TelegramToken: testToken},
		{TelegramChat: "42"},
		{TelegramToken: "bot" + testToken, TelegramChat: "42"},
		{TelegramToken: testToken + "/../x", TelegramChat: "42"},
		{TelegramToken: testToken + "\n", TelegramChat: "42"},
		{TelegramToken: testToken, TelegramChat: "example"},
		{TelegramToken: testToken, TelegramChat: "4 2"},
		{NtfyToken: ntfyToken},
		{NtfyURL: "ntfy.sh/topic"},
		{NtfyURL: "ftp://ntfy.sh/topic"},
		{NtfyURL: "https://ntfy.sh"},
		{NtfyURL: "https://ntfy.sh/"},
		{NtfyURL: "https://ntfy.sh/a%2Fb"},
		{NtfyURL: "https://user:hunter2@ntfy.sh/topic"},
		{NtfyURL: "https://ntfy.sh/topic?auth=hunter2"},
		{NtfyURL: "https://ntfy.sh/topic", NtfyToken: "hunter2 x"},
		// A token in clear text over the internet.
		{NtfyURL: "http://ntfy.sh/topic", NtfyToken: "hunter2"},
		{NtfyURL: "http://203.0.113.5:8080/t/", NtfyToken: "hunter2"},
		{NtfyURL: "http://ntfy.lan/t", NtfyToken: "hunter2"},
	}
	for _, a := range bad {
		err := CheckChannels(a)
		if err == nil {
			t.Errorf("accepted %+v", a)
		} else if strings.Contains(err.Error(), "not-a-real-token") || strings.Contains(err.Error(), "hunter2") {
			t.Errorf("the error repeats a secret: %v", err)
		}
	}
	if root, topic, err := splitNtfy("https://example.com/push/alerts"); root != "https://example.com/push/" || topic != "alerts" || err != nil {
		t.Errorf("under a path: %q %q %v", root, topic, err)
	}
}

// Agents get the limits and nothing that could send or sign in anywhere.
// Every channel is tried and followed on its own: one that fails must not repeat messages
// on another, nor keep the end of an alert from it.
func TestSenderSeparatesTelegramAndNtfy(t *testing.T) {
	all := hookAndMail
	all.TelegramToken, all.TelegramChat = "123456:not-a-real-token-only-for-tests", "42"
	all.NtfyURL, all.NtfyToken = "https://ntfy.example.com/t", "tk_a"
	var names []string
	for _, p := range perChannel(all) {
		names = append(names, p.channel)
		if own := Channels(p.a); !p.retry || !slices.Equal(own, []string{p.channel}) {
			t.Errorf("the part for %s goes to %q, retry %v", p.channel, own, p.retry)
		}
	}
	if !slices.Equal(names, Channels(all)) {
		t.Errorf("parts %q, channels %q", names, Channels(all))
	}
	for _, half := range []store.AlertSettings{{TelegramToken: all.TelegramToken}, {TelegramChat: "42"}, {NtfyToken: "tk_a"}} {
		if parts := perChannel(half); len(parts) != 0 {
			t.Errorf("half a channel counts as %q", parts[0].channel)
		}
	}

	for _, broken := range []string{"Telegram", "ntfy"} {
		var mu sync.Mutex
		got := map[string][]string{}
		s := NewSender(context.Background(), func(_ context.Context, a store.AlertSettings, _ string, e Event) error {
			mu.Lock()
			defer mu.Unlock()
			ch := strings.Join(Channels(a), "+")
			got[ch] = append(got[ch], e.State)
			if ch == broken {
				return errors.New("no answer")
			}
			return nil
		})
		s.pauses = []time.Duration{time.Millisecond, time.Millisecond}
		both := all
		both.WebhookURL, both.SMTPHost, both.SMTPTo = "", "", ""

		// Through the tracker, since its rounds are what repeated the alert.
		var tr Tracker
		now := time.Now()
		for i := range 5 {
			cond := map[string]string{"host.cpu": "CPU"}
			if i == 4 {
				cond = nil
			}
			_, send := tr.Step(now.Add(time.Duration(i)*2*failedPause), 24*time.Hour, cond, allKnown)
			for _, e := range send {
				answered := make(chan Outcome, 1)
				s.Send(both, "h", e, func(o Outcome) { answered <- o })
				tr.Answer(e.Key, e, <-answered)
			}
			waitSent(t, s)
		}
		works := map[string]string{"Telegram": "ntfy", "ntfy": "Telegram"}[broken]
		if want := []string{"firing", "resolved"}; !slices.Equal(got[works], want) {
			t.Errorf("%s is down: %s got %q, want %q", broken, works, got[works], want)
		}
		if want := []string{"firing", "firing", "firing"}; !slices.Equal(got[broken], want) || len(got) != 2 {
			t.Errorf("%s is down: it was tried with %q, want %q; all: %q", broken, got[broken], want, got)
		}
	}
}

func TestThresholdsHoldNoChannel(t *testing.T) {
	var a store.AlertSettings
	v := reflect.ValueOf(&a).Elem()
	for i := range v.NumField() {
		if v.Field(i).Kind() == reflect.String {
			v.Field(i).SetString("SECRET")
		}
	}
	a.CPUPct = 70
	b, _ := json.Marshal(Thresholds(a))
	if strings.Contains(string(b), "SECRET") || !strings.Contains(string(b), `"cpuPct":70`) {
		t.Fatalf("an agent would get %s", b)
	}
}

// Settings that did not pass the form, as from a file, still keep a token off plain
// http:// across the internet, and say so without the token.
func TestNtfyTokenNotSentInClear(t *testing.T) {
	srv, g := fakeService(t, http.StatusOK, `{"id":"abc"}`)
	public := strings.Replace(srv.URL, "127.0.0.1", "ntfy.example.com", 1) + "/t"
	err := ntfy(context.Background(), public, ntfyToken, "h", Event{Message: "x"})
	if err == nil || !strings.Contains(err.Error(), "https://") || strings.Contains(err.Error(), ntfyToken) {
		t.Fatalf("sent in clear: %v", err)
	}
	if g.path != "" {
		t.Fatalf("a request went out: %+v", g)
	}
	// Loopback is this machine: allowed.
	if err := ntfy(context.Background(), srv.URL+"/t", ntfyToken, "h", Event{Message: "x"}); err != nil || g.auth != "Bearer "+ntfyToken {
		t.Fatalf("loopback: %v, Authorization %q", err, g.auth)
	}
}
