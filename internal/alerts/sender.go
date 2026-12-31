package alerts

import (
	"context"
	"log"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"servergate/internal/store"
)

// maxQueue bounds the messages that wait for one channel.
const maxQueue = 200

// Sender delivers events in the background. Every channel has its own queue, so events
// arrive in order, a channel that is down holds up no other, and a new try after a
// failure does not repeat the message on a channel that already took it. A channel's
// goroutine lives only while something waits for it.
type Sender struct {
	ctx    context.Context
	send   func(ctx context.Context, a store.AlertSettings, host string, e Event) error
	pauses []time.Duration // before the second try, the third, ...

	mu     sync.Mutex
	latest map[string]channelPart // by channel, from the last Use; nil before that
	queue  map[string][]queued    // by channel; an entry, even an empty one, has a worker
	missed []string               // channel and key of the starts that a channel did not take
}

type queued struct {
	channelPart
	host string
	e    Event
	rcpt *receipt
}

// NewSender returns a sender that gives up on what still waits when ctx ends.
func NewSender(ctx context.Context, send func(ctx context.Context, a store.AlertSettings, host string, e Event) error) *Sender {
	return &Sender{ctx: ctx, send: send, pauses: []time.Duration{5 * time.Second, 30 * time.Second}, queue: map[string][]queued{}}
}

// channelPart is the settings of one channel alone.
type channelPart struct {
	channel string
	a       store.AlertSettings
	retry   bool
}

// perChannel separates the channels in a. Settings this function does not know may hold more
// than one channel: they go out together, and only once, because a second try would
// repeat the message on those that worked. Without any channel there are no parts.
func perChannel(a store.AlertSettings) []channelPart {
	var out []channelPart
	if a.WebhookURL != "" {
		out = append(out, channelPart{"webhook", store.AlertSettings{WebhookURL: a.WebhookURL}, true})
	}
	if a.SMTPHost != "" && a.SMTPTo != "" {
		out = append(out, channelPart{"email", store.AlertSettings{SMTPHost: a.SMTPHost, SMTPPort: a.SMTPPort,
			SMTPUser: a.SMTPUser, SMTPPass: a.SMTPPass, SMTPFrom: a.SMTPFrom, SMTPTo: a.SMTPTo}, true})
	}
	if hasTelegram(a) {
		out = append(out, channelPart{"Telegram", store.AlertSettings{TelegramToken: a.TelegramToken, TelegramChat: a.TelegramChat}, true})
	}
	if a.NtfyURL != "" {
		out = append(out, channelPart{"ntfy", store.AlertSettings{NtfyURL: a.NtfyURL, NtfyToken: a.NtfyToken}, true})
	}
	rest := a // half a channel, such as a token without its chat, is none
	rest.WebhookURL = ""
	rest.TelegramToken, rest.TelegramChat, rest.NtfyURL, rest.NtfyToken = "", "", "", ""
	rest.SMTPHost, rest.SMTPPort, rest.SMTPUser, rest.SMTPPass, rest.SMTPFrom, rest.SMTPTo = "", 0, "", "", "", ""
	if rest != Thresholds(rest) {
		out = append(out, channelPart{"other", rest, false})
	}
	return out
}

// Use makes a the settings that waiting messages go out with too: a corrected address
// counts from the next try on, and nothing more is sent to a channel that was removed.
func (s *Sender) Use(a store.AlertSettings) {
	latest := map[string]channelPart{}
	for _, p := range perChannel(a) {
		latest[p.channel] = p
	}
	s.mu.Lock()
	s.latest = latest
	s.mu.Unlock()
}

// receipt collects the answers of all the channels one event went to.
type receipt struct {
	left   atomic.Int32
	took   atomic.Bool
	failed atomic.Bool // a channel that should have it does not
	answer func(took bool)
}

func (r *receipt) done(ok bool) {
	if ok && !r.took.Swap(true) {
		r.answer(true)
	}
	if !ok {
		r.failed.Store(true)
	}
	r.skip()
}

// skip is done for a channel that does not need the event.
func (r *receipt) skip() {
	if r.left.Add(-1) == 0 && !r.took.Load() {
		r.answer(!r.failed.Load())
	}
}

// Send queues one event for every channel in a and returns at once. answer is called once,
// with no lock held: as soon as one channel took the event, or when none did.
func (s *Sender) Send(a store.AlertSettings, host string, e Event, answer func(Outcome)) {
	s.Use(a)
	parts := perChannel(a)
	if len(parts) == 0 {
		answer(NotTried)
		return
	}
	r := &receipt{answer: func(took bool) {
		switch {
		case took:
			answer(Taken)
		case s.ctx.Err() != nil:
			answer(NotTried)
		default:
			answer(Failed)
		}
	}}
	r.left.Store(int32(len(parts)))
	for _, p := range parts {
		if !s.enqueue(queued{p, host, e, r}) {
			log.Printf("alerts: %s: too many messages wait for the %s channel", e.Key, p.channel)
			r.done(false)
		}
	}
}

func (s *Sender) enqueue(m queued) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	q, working := s.queue[m.channel]
	if len(q) >= maxQueue {
		return false
	}
	s.queue[m.channel] = append(q, m)
	if !working {
		go s.work(m.channel)
	}
	return true
}

func (s *Sender) work(channel string) {
	for {
		s.mu.Lock()
		q := s.queue[channel]
		if len(q) == 0 {
			delete(s.queue, channel)
			s.mu.Unlock()
			return
		}
		m := q[0]
		s.queue[channel] = q[1:]
		s.mu.Unlock()
		if m.e.State == "resolved" && s.didMiss(m) {
			m.rcpt.skip() // the end of what this channel was never told about
			continue
		}
		if m.e.State == "firing" {
			s.forget(m)
		}
		ok := s.deliver(m)
		if !ok && m.retry && m.e.State == "firing" { // without retry: one of several may have it
			s.miss(m)
		}
		m.rcpt.done(ok)
	}
}

// miss remembers that a channel did not take the start of an alert, so that it is not told
// about the end, which may already wait in the queue and may be sent more than once. The
// next start clears it.
func (s *Sender) miss(m queued) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.missed) >= maxQueue {
		s.missed = slices.Delete(s.missed, 0, 1) // the oldest: its end may never be sent
	}
	s.missed = append(s.missed, m.channel+" "+m.e.Key)
}

func (s *Sender) didMiss(m queued) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Contains(s.missed, m.channel+" "+m.e.Key)
}

// forget drops what miss remembered about m's alert.
func (s *Sender) forget(m queued) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if i := slices.Index(s.missed, m.channel+" "+m.e.Key); i >= 0 {
		s.missed = slices.Delete(s.missed, i, i+1)
	}
}

// current is m's channel as it is set up now. ok is false when it was removed.
func (s *Sender) current(m queued) (p channelPart, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.latest == nil {
		return m.channelPart, true
	}
	p, ok = s.latest[m.channel]
	return p, ok
}

func (s *Sender) deliver(m queued) bool {
	for try := 0; ; try++ {
		if s.ctx.Err() != nil {
			return false
		}
		p, ok := s.current(m)
		if !ok {
			return false
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		err := s.send(ctx, p.a, m.host, m.e)
		cancel()
		if err == nil {
			return true
		}
		if !m.retry || try >= len(s.pauses) {
			log.Printf("alerts: notify %s: gave up after %d tries: %s", m.e.Key, try+1, stripURLs(err))
			return false
		}
		select {
		case <-s.ctx.Done():
		case <-time.After(s.pauses[try]):
		}
	}
}

// stripURLs is err without the URLs that were called: a webhook's address is a secret.
func stripURLs(err error) string {
	msg := err.Error()
	var strip func(error)
	strip = func(err error) {
		switch x := err.(type) {
		case *url.Error:
			msg = strings.ReplaceAll(msg, x.Error(), x.Err.Error())
		case interface{ Unwrap() []error }:
			for _, e := range x.Unwrap() {
				strip(e)
			}
		case interface{ Unwrap() error }:
			strip(x.Unwrap())
		}
	}
	strip(err)
	return msg
}
