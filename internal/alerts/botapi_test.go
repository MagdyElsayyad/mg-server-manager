package alerts

import (
	"context"
	"errors"
	"strings"
	"testing"

	"servergate/internal/store"
)

func TestBotCall(t *testing.T) {
	srv, g := fakeService(t, 200, `{"ok":true,"result":[{"update_id":7}]}`)
	useTelegram(t, srv.URL)
	var out []struct {
		ID int `json:"update_id"`
	}
	if err := BotCall(context.Background(), testToken, "getUpdates", map[string]any{"offset": 1}, &out); err != nil {
		t.Fatal(err)
	}
	if g.path != "/bot"+testToken+"/getUpdates" || len(out) != 1 || out[0].ID != 7 {
		t.Errorf("request %+v, result %+v", g, out)
	}

	srv, _ = fakeService(t, 409, `{"ok":false,"description":"Conflict: echo `+testToken+`"}`)
	useTelegram(t, srv.URL)
	var be *BotError
	err := BotCall(context.Background(), testToken, "getUpdates", nil, nil)
	if !errors.As(err, &be) || be.Status != 409 || strings.Contains(err.Error(), testToken) {
		t.Errorf("refusal: %v", err)
	}

	srv, _ = fakeService(t, 200, `{"ok":true,"result":"`+strings.Repeat("x", maxBotAnswer)+`"}`)
	useTelegram(t, srv.URL)
	if err := BotCall(context.Background(), testToken, "getUpdates", nil, nil); err == nil || !strings.Contains(err.Error(), "too large") {
		t.Errorf("a huge answer: %v", err)
	}

	useTelegram(t, "http://127.0.0.1:1") // nothing listens
	if err := BotCall(context.Background(), testToken, "getMe", nil, nil); err == nil || strings.Contains(err.Error(), testToken) {
		t.Errorf("no answer: %v", err)
	}
}

func TestTelegramAlertButtons(t *testing.T) {
	SetTelegramButtons(func(chat string, e Event) any {
		if e.Key != "host.disk" {
			return nil
		}
		return map[string]any{"chat": chat}
	})
	t.Cleanup(func() { SetTelegramButtons(nil) })
	a := store.AlertSettings{TelegramToken: testToken, TelegramChat: "42"}
	for key, want := range map[string]bool{"host.disk": true, "host.cpu": false} {
		srv, g := fakeService(t, 200, `{"ok":true,"result":{}}`)
		useTelegram(t, srv.URL)
		if err := NotifyAs(context.Background(), a, "web-1", Event{Key: key, State: "firing", Message: "m"}); err != nil {
			t.Fatal(err)
		}
		if _, got := g.body["reply_markup"]; got != want {
			t.Errorf("%s: %+v", key, g.body)
		}
	}
}

func TestChatID(t *testing.T) {
	for chat, want := range map[string]bool{"42": true, "-1001234567890": false, "@channel": false, "": false, "0": false} {
		if _, ok := ChatID(chat); ok != want {
			t.Errorf("ChatID(%q) = %v", chat, ok)
		}
	}
}
