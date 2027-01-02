package server

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

func TestTelegramBotSettings(t *testing.T) {
	h, s := newTestServer(t)
	c := login(t, h)
	const body = `{"pin":"246810","password":"test-password-123"}`

	if r := do(h, nil, http.MethodPut, "/api/telegram-bot", body); r.Code != http.StatusUnauthorized {
		t.Fatalf("no session: %d", r.Code)
	}
	if r := do(h, c, http.MethodPut, "/api/telegram-bot", body); r.Code != http.StatusConflict {
		t.Fatalf("without a chat: %d %s", r.Code, r.Body)
	}
	set := func(chat string) {
		_ = s.st.Update(func(st *store.State) error {
			st.Alerts.TelegramToken, st.Alerts.TelegramChat = "123456:not-a-real-token-only-for-tests", chat
			return nil
		})
	}
	set("-100200300")
	if r := do(h, c, http.MethodPut, "/api/telegram-bot", body); r.Code != http.StatusConflict {
		t.Fatalf("a group: %d %s", r.Code, r.Body)
	}
	set("42")
	for name, bad := range map[string]struct {
		body string
		code int
	}{
		"a wrong password": {`{"pin":"246810","password":"nope-nope-nope"}`, http.StatusForbidden},
		"no password":      {`{"pin":"246810"}`, http.StatusForbidden},
		"a short PIN":      {`{"pin":"123","password":"test-password-123"}`, http.StatusBadRequest},
		"letters":          {`{"pin":"abcdef","password":"test-password-123"}`, http.StatusBadRequest},
	} {
		if r := do(h, c, http.MethodPut, "/api/telegram-bot", bad.body); r.Code != bad.code {
			t.Errorf("%s: %d %s", name, r.Code, r.Body)
		}
	}
	if s.st.Snapshot().Bot != nil {
		t.Fatal("a refused request switched the bot on")
	}
	if r := do(h, c, http.MethodPut, "/api/telegram-bot", body); r.Code != http.StatusOK {
		t.Fatalf("set: %d %s", r.Code, r.Body)
	}
	bot := s.st.Snapshot().Bot
	if bot == nil || bot.Chat != "42" || strings.Contains(bot.PINHash, "246810") {
		t.Fatalf("saved %+v", bot)
	}
	if r := do(h, c, http.MethodGet, "/api/telegram-bot", ""); !strings.Contains(r.Body.String(), `"on":true`) || strings.Contains(r.Body.String(), bot.PINHash) {
		t.Fatalf("get: %s", r.Body)
	}

	// The button goes under a disk alert only, and names its server.
	for key, want := range map[string]string{"host.disk": "s:local", "ab12/host.disk": "s:ab12", "host.mem": "", "ctr.host.disk": "", "server.down": ""} {
		m := s.diskButton("42", alerts.Event{Key: key, State: "firing"})
		if got := marshal(t, m); want == "" && m != nil || want != "" && !strings.Contains(got, `"`+want+`"`) {
			t.Errorf("button of %s: %s", key, got)
		}
	}
	if s.diskButton("42", alerts.Event{Key: "host.disk", State: "resolved"}) != nil || s.diskButton("43", alerts.Event{Key: "host.disk", State: "firing"}) != nil {
		t.Error("a button where none belongs")
	}

	// Sending the alerts elsewhere ends the bot, and coming back does not bring it
	// back without the password.
	for _, away := range []string{"43", ""} {
		set(away)
		set("42")
		if _, on := s.botSettings(); on || s.st.Snapshot().Bot != nil {
			t.Fatalf("still on after the alerts went to %q", away)
		}
		if r := do(h, c, http.MethodPut, "/api/telegram-bot", body); r.Code != http.StatusOK {
			t.Fatalf("set again: %d %s", r.Code, r.Body)
		}
	}
	if r := do(h, c, http.MethodDelete, "/api/telegram-bot", ""); r.Code != http.StatusOK {
		t.Fatalf("off: %d %s", r.Code, r.Body)
	}
	if _, on := s.botSettings(); on || s.st.Snapshot().Bot != nil {
		t.Fatal("still on")
	}
}

func marshal(t *testing.T, v any) string {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}
