// Package tgbot is the Telegram bot of the alerts: it says what takes a server's disk
// and, after a PIN, removes what Docker can rebuild. It only asks Telegram for news
// (long polling), so the gate needs no address that Telegram can reach.
//
// It answers one private chat: the one the PIN was set for.
package tgbot

import (
	"context"
	"errors"
	"log"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/auth"
)

const (
	pollFor  = 50 * time.Second // how long Telegram holds a getUpdates open
	pinFor   = 2 * time.Minute  // how long a cleanup waits for its PIN
	perPoll  = 10               // updates of one getUpdates: anyone can fill the queue with long ones
	staleMsg = 5 * time.Minute  // an older command is not acted on
	idle     = 5 * time.Second  // between looks at the settings while the bot is off

	// MinPIN and MaxPIN are the digits of a PIN.
	MinPIN, MaxPIN = 6, 12
)

// Settings are what the bot runs with.
type Settings struct {
	Token   string
	Chat    int64 // the private chat it answers
	PINHash string
}

// Server is one server of the gate.
type Server struct{ ID, Name string }

// Host is what the bot needs of the gate.
type Host interface {
	// Bot returns the settings; on is false when the bot is off.
	Bot() (s Settings, on bool)
	Servers() []Server
	// Call calls a server's node API, the core's own or an agent's.
	Call(ctx context.Context, server, method, path string, body any) (status int, answer []byte, err error)
	// Record adds a line to the activity log.
	Record(server, action string, ok bool)
}

// API is alerts.BotCall.
type API func(ctx context.Context, token, method string, params, out any) error

type pending struct {
	server  Server
	pinHash string // a new PIN ends what waits for the old one
	// asked is Telegram's time of the question. A PIN typed before it, or long after,
	// is not an answer to it, however late the two messages arrive here.
	asked   int64
	expires time.Time
}

// Bot answers the chat. Run reads the messages in one goroutine, which alone touches
// pending; what takes long runs beside it.
type Bot struct {
	host    Host
	api     API
	now     func() time.Time
	spawn   func(func())
	pins    *auth.Limiter
	pending *pending
	greet   atomic.Bool
	wake    chan struct{}

	mu      sync.Mutex
	problem string
	busy    map[string]bool // the slow jobs that run
}

// New returns a bot that does nothing until Run.
func New(host Host, api API) *Bot {
	return &Bot{host: host, api: api, now: time.Now, spawn: func(f func()) { go f() }, pins: auth.NewLimiter(5, 15*time.Minute),
		wake: make(chan struct{}, 1), busy: map[string]bool{}}
}

// Welcome has the bot say that it is on, once it hears the chat: what is sent to it
// before that is dropped.
func (b *Bot) Welcome() {
	b.greet.Store(true)
	select {
	case b.wake <- struct{}{}:
	default:
	}
}

// slow runs fn beside the poll, one at a time for each key: the chat must still be
// heard, above all to remove a PIN from it at once.
func (b *Bot) slow(ctx context.Context, set Settings, key string, fn func()) {
	b.mu.Lock()
	running := b.busy[key]
	b.busy[key] = true
	b.mu.Unlock()
	if running {
		b.say(ctx, set, "Still working on that.", nil)
		return
	}
	b.spawn(func() {
		defer func() {
			b.mu.Lock()
			delete(b.busy, key)
			b.mu.Unlock()
		}()
		fn()
	})
}

// Problem is why the bot does not hear from Telegram right now, "" when it does.
func (b *Bot) Problem() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.problem
}

func (b *Bot) setProblem(p string) {
	b.mu.Lock()
	changed := b.problem != p
	b.problem = p
	b.mu.Unlock()
	if changed && p != "" {
		log.Printf("telegram bot: %s", p)
	}
}

type chat struct {
	ID   int64  `json:"id"`
	Type string `json:"type"`
}

type user struct {
	ID int64 `json:"id"`
}

type message struct {
	ID   int64  `json:"message_id"`
	From *user  `json:"from"`
	Chat chat   `json:"chat"`
	Date int64  `json:"date"`
	Text string `json:"text"`
}

type update struct {
	ID       int64    `json:"update_id"`
	Message  *message `json:"message"`
	Callback *struct {
		ID      string   `json:"id"`
		From    user     `json:"from"`
		Message *message `json:"message"` // the bot's message whose button was pressed
		Data    string   `json:"data"`
	} `json:"callback_query"`
}

// Run hears the chat until ctx ends.
func (b *Bot) Run(ctx context.Context) {
	token, offset := "", int64(0)
	for ctx.Err() == nil {
		set, on := b.host.Bot()
		if !on {
			token, b.pending = "", nil
			b.setProblem("")
			select {
			case <-ctx.Done():
			case <-b.wake:
			case <-time.After(idle):
			}
			continue
		}
		if set.Token != token {
			// What was sent while the bot was off is not acted on.
			last, err := b.updates(ctx, set.Token, -1, 0)
			if err != nil {
				b.failed(ctx, err)
				continue
			}
			token, offset = set.Token, 0
			if len(last) > 0 {
				offset = last[len(last)-1].ID + 1
			}
		}
		if b.greet.Swap(false) {
			b.say(ctx, set, "The gate's bot is on. Send /storage to see what takes a server's disk.", nil)
		}
		list, err := b.updates(ctx, token, offset, pollFor)
		if err != nil {
			b.failed(ctx, err)
			continue
		}
		b.setProblem("")
		for _, u := range list {
			offset = u.ID + 1
			// The bot may have been switched off while the poll waited.
			if set, on = b.host.Bot(); !on || set.Token != token {
				break
			}
			b.handle(ctx, set, u)
		}
	}
}

func (b *Bot) updates(ctx context.Context, token string, offset int64, wait time.Duration) ([]update, error) {
	ctx, cancel := context.WithTimeout(ctx, wait+20*time.Second)
	defer cancel()
	var list []update
	err := b.api(ctx, token, "getUpdates", map[string]any{
		"offset": offset, "limit": perPoll, "timeout": int(wait.Seconds()),
		"allowed_updates": []string{"message", "callback_query"},
	}, &list)
	return list, err
}

func (b *Bot) failed(ctx context.Context, err error) {
	if ctx.Err() != nil {
		return
	}
	pause := 10 * time.Second
	var be *alerts.BotError
	msg := err.Error()
	if errors.As(err, &be) && be.Status == 409 {
		// Only one program may ask for a bot's messages.
		msg = "something else reads this bot's messages (another gate, or a webhook): give the gate its own bot. " + msg
		pause = time.Minute
	}
	b.setProblem(msg)
	sleep(ctx, pause)
}

func sleep(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// handle acts on one message or button press. Anyone can write to a bot: what is not
// from the chat's own person gets no answer at all.
func (b *Bot) handle(ctx context.Context, set Settings, u update) {
	mine := func(c chat, from *user) bool {
		return c.Type == "private" && c.ID == set.Chat && from != nil && from.ID == set.Chat
	}
	switch {
	case u.Message != nil && mine(u.Message.Chat, u.Message.From):
		b.text(ctx, set, u.Message)
	case u.Callback != nil && u.Callback.Message != nil && mine(u.Callback.Message.Chat, &u.Callback.From):
		// Until this answer the button shows a spinner.
		b.tell(ctx, set, "answerCallbackQuery", map[string]any{"callback_query_id": u.Callback.ID})
		b.press(ctx, set, u.Callback.Data)
	}
}

func (b *Bot) text(ctx context.Context, set Settings, m *message) {
	text := strings.TrimSpace(m.Text)
	old := b.now().Sub(time.Unix(m.Date, 0)) > staleMsg
	command, _, _ := strings.Cut(text, " ")
	command, _, _ = strings.Cut(command, "@")
	switch {
	case digits(text) || b.pending != nil && !strings.HasPrefix(command, "/"):
		b.pin(ctx, set, m, text)
	case old:
		// Not acted on, but not in silence either: a server clock that runs ahead makes
		// every command look old.
		b.say(ctx, set, "That message is more than 5 minutes old, so I did nothing. Send it again. If this repeats, check the clock of the gate's server.", nil)
	case command == "/storage" || command == "/disk":
		b.pending = nil
		b.choose(ctx, set)
	case command == "/cancel":
		b.pending = nil
		b.say(ctx, set, "Canceled.", nil)
	default:
		b.say(ctx, set, "/storage – what takes a server's disk\n/cancel – stop a cleanup that waits for its PIN", nil)
	}
}

// pin takes what was typed as the PIN of the waiting cleanup. The message is removed
// first, whatever it holds, so that the PIN does not stay in the chat.
func (b *Bot) pin(ctx context.Context, set Settings, m *message, text string) {
	if err := b.call(ctx, set, "deleteMessage", map[string]any{"chat_id": set.Chat, "message_id": m.ID}); err != nil {
		b.say(ctx, set, "I could not delete your message: delete it yourself.", nil)
	}
	p := b.pending
	switch {
	case p == nil || b.now().After(p.expires) || p.pinHash != set.PINHash:
		b.pending = nil
		b.say(ctx, set, "Nothing waits for a PIN. Send /storage to start again.", nil)
	case m.Date < p.asked || m.Date > p.asked+int64(pinFor/time.Second):
		b.pending = nil
		b.say(ctx, set, "That was not sent within the 2 minutes after my question, so I did nothing. Send /storage to start again.", nil)
	case !digits(text):
		b.say(ctx, set, "The PIN is digits only. Send it, or /cancel.", nil)
	case !b.pins.Take("pin"):
		b.pending = nil
		b.say(ctx, set, "Too many tries. Five are allowed in 15 minutes: try again later.", nil)
	case !auth.CheckPassword(set.PINHash, text):
		log.Printf("telegram bot: wrong PIN")
		b.host.Record(p.server.ID, "Wrong PIN for a cleanup from the Telegram bot", false)
		b.say(ctx, set, "Wrong PIN. Send it again, or /cancel.", nil)
	default:
		b.pins.Reset("pin")
		b.pending = nil // one PIN, one cleanup
		b.slow(ctx, set, "clean "+p.server.ID, func() { b.clean(ctx, set, p.server) })
	}
}

func digits(s string) bool {
	if len(s) < MinPIN || len(s) > MaxPIN {
		return false
	}
	return strings.Trim(s, "0123456789") == ""
}

// press acts on a button: its data is a letter and a server's ID.
func (b *Bot) press(ctx context.Context, set Settings, data string) {
	kind, id, _ := strings.Cut(data, ":")
	if kind == "x" {
		b.pending = nil
		b.say(ctx, set, "Canceled.", nil)
		return
	}
	var server Server
	for _, s := range b.host.Servers() {
		if s.ID == id {
			server = s
		}
	}
	if server.ID == "" {
		b.say(ctx, set, "That server is no longer in the gate. Send /storage.", nil)
		return
	}
	switch kind {
	case "s":
		b.slow(ctx, set, "storage "+server.ID, func() { b.storage(ctx, set, server) })
	case "f":
		b.slow(ctx, set, "folders "+server.ID, func() { b.folders(ctx, set, server) })
	case "c":
		b.ask(ctx, set, server)
	}
}

// ask asks for the PIN of a cleanup.
func (b *Bot) ask(ctx context.Context, set Settings, server Server) {
	b.pending = nil
	var sent message
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	err := b.api(ctx, set.Token, "sendMessage", map[string]any{"chat_id": set.Chat,
		"text": cut("To remove the unused build cache and the untagged images on " + server.Name +
			", send the bot's PIN within 2 minutes. I delete your message at once. /cancel stops."),
		"reply_markup": map[string]any{"force_reply": true, "input_field_placeholder": "PIN"}}, &sent)
	if err != nil {
		log.Printf("telegram bot: sendMessage: %v", err)
		return
	}
	b.pending = &pending{server: server, pinHash: set.PINHash, asked: sent.Date, expires: b.now().Add(pinFor)}
}

func (b *Bot) choose(ctx context.Context, set Settings) {
	list := b.host.Servers()
	if len(list) == 1 {
		b.slow(ctx, set, "storage "+list[0].ID, func() { b.storage(ctx, set, list[0]) })
		return
	}
	rows := [][]Button{}
	for _, s := range list {
		rows = append(rows, []Button{{s.Name, "s:" + s.ID}})
	}
	b.say(ctx, set, "Which server?", Keyboard(rows...))
}

// Button is a button under a message.
type Button struct {
	Text string `json:"text"`
	Data string `json:"callback_data"`
}

// Keyboard is the reply_markup of rows of buttons.
func Keyboard(rows ...[]Button) any { return map[string]any{"inline_keyboard": rows} }

func (b *Bot) say(ctx context.Context, set Settings, text string, markup any) {
	msg := map[string]any{"chat_id": set.Chat, "text": cut(text), "link_preview_options": map[string]any{"is_disabled": true}}
	if markup != nil {
		msg["reply_markup"] = markup
	}
	b.tell(ctx, set, "sendMessage", msg)
}

func (b *Bot) call(ctx context.Context, set Settings, method string, params any) error {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	return b.api(ctx, set.Token, method, params, nil)
}

// tell is call for what nothing can be done about when it fails.
func (b *Bot) tell(ctx context.Context, set Settings, method string, params any) {
	if err := b.call(ctx, set, method, params); err != nil {
		log.Printf("telegram bot: %s: %v", method, err)
	}
}
