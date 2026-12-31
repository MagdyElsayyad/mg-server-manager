package node

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

const (
	tgToken  = "123456:not-a-real-token-only-for-tests"
	tgToken2 = "654321:another-made-up-token-for-tests"
)

func channelNode(t *testing.T) (*Node, func(method, path, body string) *httptest.ResponseRecorder) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	s := &Node{st: st, al: alerts.New(st, nil)}
	return s, func(method, path, body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h := map[string]http.HandlerFunc{"GET /alerts": s.getAlerts, "PUT /alerts/settings": s.putAlertSettings,
			"POST /alerts/test": s.postAlertTest}[method+" "+path]
		h(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
		return rec
	}
}

func TestChannelTokensKeepClearReplace(t *testing.T) {
	s, do := channelNode(t)
	for _, c := range []struct {
		name, body string
		code       int
		tg, nt     string // what is saved afterwards
	}{
		{"a chat without a token", `{"telegramChat":"42"}`, 400, "", ""},
		{"save", `{"telegramToken":" ` + tgToken + ` ","telegramChat":"42","ntfyURL":"https://ntfy.example.com/t","ntfyToken":"tk_a"}`, 200, tgToken, "tk_a"},
		{"keep", `{"telegramChat":"43","ntfyURL":"https://NTFY.example.com:443/other"}`, 200, tgToken, "tk_a"},
		{"replace", `{"telegramToken":"` + tgToken2 + `","telegramChat":"43","ntfyURL":"https://ntfy.example.com/t","ntfyToken":"tk_b"}`, 200, tgToken2, "tk_b"},
		{"bad token", `{"telegramToken":"nonsense","telegramChat":"43","ntfyURL":"https://ntfy.example.com/t"}`, 400, tgToken2, "tk_b"},
		{"token without a chat", `{"telegramToken":"` + tgToken + `","ntfyURL":"https://ntfy.example.com/t"}`, 400, tgToken2, "tk_b"},
		{"another ntfy server", `{"telegramChat":"43","ntfyURL":"https://evil.example.net/t"}`, 400, tgToken2, "tk_b"},
		{"without encryption", `{"telegramChat":"43","ntfyURL":"http://ntfy.example.com/t"}`, 400, tgToken2, "tk_b"},
		{"another server with its own token", `{"telegramChat":"43","ntfyURL":"https://push.example.net:8443/t","ntfyToken":"tk_c"}`, 200, tgToken2, "tk_c"},
		{"the same port without encryption", `{"telegramChat":"43","ntfyURL":"http://push.example.net:8443/t"}`, 400, tgToken2, "tk_c"},
		{"forget", `{"telegramChat":"43","ntfyURL":"https://ntfy.example.com/t","ntfyForget":true}`, 200, tgToken2, ""},
		{"clear Telegram", `{"ntfyURL":"https://ntfy.example.com/t","ntfyToken":"tk_d"}`, 200, "", "tk_d"},
		{"clear ntfy", `{}`, 200, "", ""},
	} {
		rec := do(http.MethodPut, "/alerts/settings", c.body)
		a := s.st.Snapshot().Alerts
		if rec.Code != c.code || a.TelegramToken != c.tg || a.NtfyToken != c.nt {
			t.Fatalf("%s: %d %s, saved %q %q", c.name, rec.Code, rec.Body, a.TelegramToken, a.NtfyToken)
		}
		answers := rec.Body.String()
		rec = do(http.MethodGet, "/alerts", "")
		answers += rec.Body.String()
		for _, secret := range []string{tgToken, tgToken2, "tk_"} {
			// An ntfy error may explain what a token looks like, with "tk_…".
			if strings.Contains(strings.ReplaceAll(answers, "tk_…", ""), secret) {
				t.Fatalf("%s: an answer holds %q: %s", c.name, secret, answers)
			}
		}
		var view struct {
			Settings map[string]any `json:"settings"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &view); err != nil {
			t.Fatal(err)
		}
		if v := view.Settings; v["telegramHasToken"] != (c.tg != "") || v["ntfyHasToken"] != (c.nt != "") || v["telegramToken"] != "" || v["ntfyToken"] != "" {
			t.Fatalf("%s: view %v", c.name, v)
		}
	}
}

func TestAlertTestNamesChannels(t *testing.T) {
	s, do := channelNode(t)
	if rec := do(http.MethodPost, "/alerts/test", ""); rec.Code != 400 || !strings.Contains(rec.Body.String(), "ntfy") {
		t.Fatalf("nothing set: %d %s", rec.Code, rec.Body)
	}
	status := 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(status)
		_, _ = io.WriteString(w, `{"id":"abc","error":"forbidden"}`)
	}))
	defer srv.Close()
	_ = s.st.Update(func(st *store.State) error {
		st.Alerts.WebhookURL, st.Alerts.NtfyURL = srv.URL, srv.URL+"/t"
		return nil
	})
	if rec := do(http.MethodPost, "/alerts/test", ""); rec.Code != 200 || !strings.Contains(rec.Body.String(), `"channels":["webhook","ntfy"]`) {
		t.Fatalf("both work: %d %s", rec.Code, rec.Body)
	}
	status = 403
	if rec := do(http.MethodPost, "/alerts/test", ""); rec.Code != 502 || !strings.Contains(rec.Body.String(), "webhook: HTTP 403; ntfy: forbidden (HTTP 403)") {
		t.Fatalf("both fail: %d %s", rec.Code, rec.Body)
	}
}
