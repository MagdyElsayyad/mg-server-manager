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
	queue  map[string][]queued // by channel; an entry, even an empty one, has a worker
	missed []string            // channel and key of the starts that a channel did not take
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
	rest := a
	rest.WebhookURL = ""
	rest.SMTPHost, rest.SMTPPort, rest.SMTPUser, rest.SMTPPass, rest.SMTPFrom, rest.SMTPTo = "", 0, "", "", "", ""
	if rest != Thresholds(rest) {
		out = append(out, channelPart{"other", rest, false})
	}
	return out
}

// receipt collects the answers of all the channels one event went to.
type receipt struct {
	left   atomic.Int32
	took   atomic.Bool
	answer func(took bool)
}

func (r *receipt) done(ok bool) {
	if ok && !r.took.Swap(true) {
		r.answer(true)
	}
	if r.left.Add(-1) == 0 && !r.took.Load() {
		r.answer(false)
	}
}

// Send queues one event for every channel in a and returns at once. answer is called once,
// with no lock held: as soon as one channel took the event, or when none did.
func (s *Sender) Send(a store.AlertSettings, host string, e Event, answer func(Outcome)) {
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
		if missed := s.forget(m); missed && m.e.State == "resolved" {
			m.rcpt.done(true) // the end of what this channel was never told about
			continue
		}
		ok := s.deliver(m)
		if !ok && m.retry && m.e.State == "firing" { // without retry: one of several may have it
			s.miss(m)
		}
		m.rcpt.done(ok)
	}
}

// miss remembers that a channel did not take the start of an alert, so that it is not told
// about the end. The end may already wait in the queue.
func (s *Sender) miss(m queued) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.missed) >= maxQueue {
		s.missed = slices.Delete(s.missed, 0, 1) // the oldest: its end may never be sent
	}
	s.missed = append(s.missed, m.channel+" "+m.e.Key)
}

// forget drops what miss remembered about m's alert, and reports if there was something.
func (s *Sender) forget(m queued) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	i := slices.Index(s.missed, m.channel+" "+m.e.Key)
	if i >= 0 {
		s.missed = slices.Delete(s.missed, i, i+1)
	}
	return i >= 0
}

func (s *Sender) deliver(m queued) bool {
	for try := 0; ; try++ {
		if s.ctx.Err() != nil {
			return false
		}
		ctx, cancel := context.WithTimeout(s.ctx, time.Minute)
		err := s.send(ctx, m.a, m.host, m.e)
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
