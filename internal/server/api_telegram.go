package server

// The Telegram bot (package tgbot): its settings, and what it needs of the gate.

import (
	"context"
	"net/http"
	"strings"

	"servergate/internal/alerts"
	"servergate/internal/audit"
	"servergate/internal/auth"
	"servergate/internal/fleet"
	"servergate/internal/store"
	"servergate/internal/tgbot"
)

// StartTelegramBot runs the bot, which does nothing until a PIN is set. main calls it
// before the panel is served.
func (s *Server) StartTelegramBot(ctx context.Context) {
	s.bot = tgbot.New(botHost{s}, alerts.BotCall)
	alerts.SetTelegramButtons(s.diskButton)
	go s.bot.Run(ctx)
}

// botSettings returns what the bot runs with. It is off without a PIN, without a token,
// and when the alerts go to another chat than the one the PIN was set for.
func (s *Server) botSettings() (tgbot.Settings, bool) {
	snap := s.st.Snapshot()
	b, a := snap.Bot, snap.Alerts
	if b == nil || b.PINHash == "" || a.TelegramToken == "" || b.Chat != a.TelegramChat {
		return tgbot.Settings{}, false
	}
	chat, ok := alerts.ChatID(a.TelegramChat)
	return tgbot.Settings{Token: a.TelegramToken, Chat: chat, PINHash: b.PINHash}, ok
}

// diskButton puts a button under the alert that a server's disk is filling up.
func (s *Server) diskButton(chat string, e alerts.Event) any {
	set, on := s.botSettings()
	if id, ok := alerts.ChatID(chat); !on || !ok || id != set.Chat || e.State != "firing" {
		return nil
	}
	// The core's own alerts have the bare key, an agent's its ID before it.
	server, ofAgent := strings.CutSuffix(e.Key, "/host.disk")
	switch {
	case e.Key == "host.disk":
		server = fleet.LocalID
	case !ofAgent:
		return nil
	}
	return tgbot.Keyboard([]tgbot.Button{{Text: "💽 Storage details", Data: "s:" + server}})
}

type botHost struct{ s *Server }

func (h botHost) Bot() (tgbot.Settings, bool) { return h.s.botSettings() }

func (h botHost) Servers() []tgbot.Server {
	name := h.s.localStatus().Hostname
	if name == "" {
		name = "The core's server"
	}
	out := []tgbot.Server{{ID: fleet.LocalID, Name: name}}
	for _, a := range h.s.st.Snapshot().Servers {
		if a.AgentFP != "" {
			out = append(out, tgbot.Server{ID: a.ID, Name: a.Name})
		}
	}
	return out
}

func (h botHost) Call(ctx context.Context, server, method, path string, body any) (int, []byte, error) {
	return nodeCaller{h.s}.raw(ctx, server, method, path, body)
}

func (h botHost) Record(server, action string, ok bool) {
	name := nodeCaller{h.s}.Name(server)
	for _, x := range h.Servers() {
		if x.ID == server {
			name = x.Name
		}
	}
	h.s.acts.log.Add(audit.Entry{User: "Telegram bot", Server: server, Name: name, Action: action, OK: ok})
}

func (s *Server) getTelegramBot(w http.ResponseWriter, r *http.Request, _ store.User) {
	snap := s.st.Snapshot()
	_, private := alerts.ChatID(snap.Alerts.TelegramChat)
	_, on := s.botSettings()
	problem := ""
	if on && s.bot != nil {
		problem = s.bot.Problem()
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"on": on, "ready": private && snap.Alerts.TelegramToken != "", "problem": problem,
	})
}

// putTelegramBot sets the PIN, which switches the bot on for the alerts' chat. It asks
// for the password again: an open or stolen session alone must not get a way to delete
// that outlives it.
func (s *Server) putTelegramBot(w http.ResponseWriter, r *http.Request, u store.User) {
	var in struct{ PIN, Password, Code string }
	if err := readJSON(r, &in); err != nil {
		writeErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if len(in.PIN) < tgbot.MinPIN || len(in.PIN) > tgbot.MaxPIN || strings.Trim(in.PIN, "0123456789") != "" {
		writeErr(w, http.StatusBadRequest, "the PIN is 6 to 12 digits")
		return
	}
	a := s.st.Snapshot().Alerts
	if _, private := alerts.ChatID(a.TelegramChat); !private || a.TelegramToken == "" {
		writeErr(w, http.StatusConflict, "first save a Telegram bot token and the ID of your own chat with the bot, a number without a minus sign")
		return
	}
	if !s.reauth(w, r, u, in.Password, in.Code) {
		return
	}
	// A changed PIN needs no greeting, and one would only come after the poll in progress.
	_, wasOn := s.botSettings()
	hash, err := auth.HashPassword(in.PIN)
	if err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if err := s.st.Update(func(st *store.State) error {
		st.Bot = &store.BotSettings{PINHash: hash, Chat: a.TelegramChat}
		return nil
	}); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	if s.bot != nil && !wasOn {
		s.bot.Welcome()
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) deleteTelegramBot(w http.ResponseWriter, r *http.Request, _ store.User) {
	if err := s.st.Update(func(st *store.State) error { st.Bot = nil; return nil }); err != nil {
		writeErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}
