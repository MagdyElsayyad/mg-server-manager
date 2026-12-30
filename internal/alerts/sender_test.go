package alerts

import (
	"context"
	"errors"
	"io"
	"log"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"servergate/internal/store"
)

// fakeChannels records what each channel was asked to deliver and fails as told.
type fakeChannels struct {
	mu   sync.Mutex
	got  []string // "channel message"
	fail map[string]int
}

func channelOf(a store.AlertSettings) string {
	switch {
	case a.WebhookURL != "" && a.SMTPHost == "":
		return "webhook"
	case a.SMTPHost != "" && a.SMTPTo != "" && a.WebhookURL == "":
		return "email"
	case a.WebhookURL == "" && a.SMTPHost == "":
		return "other"
	}
	return "mixed"
}

func (p *fakeChannels) send(_ context.Context, a store.AlertSettings, _ string, e Event) error {
	p.mu.Lock()
	defer p.mu.Unlock()
	ch := channelOf(a)
	p.got = append(p.got, ch+" "+e.Message)
	if p.fail[ch] > 0 {
		p.fail[ch]--
		return errors.New("no answer")
	}
	return nil
}

func (p *fakeChannels) of(channel string) (out []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, g := range p.got {
		if m, ok := strings.CutPrefix(g, channel+" "); ok {
			out = append(out, m)
		}
	}
	return out
}

func quickSender(ctx context.Context, p *fakeChannels) *Sender {
	s := NewSender(ctx, p.send)
	s.pauses = []time.Duration{time.Millisecond, 2 * time.Millisecond}
	return s
}

// waitSent waits until every worker has ended.
func waitSent(t *testing.T, s *Sender) {
	t.Helper()
	for range 1000 {
		s.mu.Lock()
		n := len(s.queue)
		s.mu.Unlock()
		if n == 0 {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("messages still wait")
}

func ignore(Outcome) {}

var hookAndMail = store.AlertSettings{WebhookURL: "https://hooks.example.com/x", SMTPHost: "smtp.example.com", SMTPPort: 587, SMTPTo: "ops@example.com"}

func TestSenderRetriesOnlyTheChannelThatFailed(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 2}}
	s := quickSender(context.Background(), p)
	var taken atomic.Int32
	count := func(o Outcome) {
		if o == Taken {
			taken.Add(1)
		}
	}
	s.Send(hookAndMail, "h", Event{Message: "down"}, count)
	s.Send(hookAndMail, "h", Event{Message: "up"}, count)
	waitSent(t, s)
	if got := p.of("webhook"); !slices.Equal(got, []string{"down", "down", "down", "up"}) {
		t.Fatalf("webhook got %q", got)
	}
	if got := p.of("email"); !slices.Equal(got, []string{"down", "up"}) {
		t.Fatalf("email got %q", got)
	}
	if taken.Load() != 2 || len(p.of("mixed"))+len(p.of("other")) != 0 {
		t.Fatalf("%d taken, sent %q", taken.Load(), p.got)
	}
}

func TestSenderReportsAnEventNoChannelTook(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 100, "email": 2}}
	s := quickSender(context.Background(), p)
	var lost []string
	note := func(m string) func(Outcome) {
		return func(o Outcome) {
			if o == Failed {
				lost = append(lost, m)
			}
		}
	}
	s.Send(hookAndMail, "h", Event{Message: "one"}, note("one")) // the email arrives at the third try
	waitSent(t, s)
	p.fail["email"] = 3
	s.Send(hookAndMail, "h", Event{Message: "two"}, note("two"))
	waitSent(t, s)
	if !slices.Equal(lost, []string{"two"}) {
		t.Fatalf("lost %q", lost)
	}
	if n := len(p.of("webhook")); n != 6 {
		t.Fatalf("webhook tried %d times, want 3 for each event", n)
	}
}

func TestSenderDoesNotRepeatUnknownChannels(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"other": 1}}
	s := quickSender(context.Background(), p)
	r := &receipt{answer: func(bool) {}}
	r.left.Store(1)
	s.enqueue(queued{channelPart{"other", store.AlertSettings{}, false}, "h", Event{Message: "down"}, r})
	waitSent(t, s)
	if got := p.of("other"); len(got) != 1 {
		t.Fatalf("sent %q, want one try", got)
	}
	// Thresholds and half an email are no channel.
	if parts := perChannel(store.AlertSettings{CPUPct: 90, CooldownMin: 60, SMTPHost: "smtp.example.com", SMTPPort: 587}); len(parts) != 0 {
		t.Fatalf("parts: %+v", parts)
	}
	if parts := perChannel(store.AlertSettings{CPUPct: 90, CooldownMin: 60, SMTPPort: 587, WebhookURL: "https://hooks.example.com/x"}); len(parts) != 1 {
		t.Fatalf("parts: %+v", parts)
	}
}

func TestSenderStopsWithItsContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	p := &fakeChannels{fail: map[string]int{"webhook": 100}}
	s := quickSender(ctx, p)
	s.pauses = []time.Duration{time.Hour}
	var lost sync.WaitGroup
	lost.Add(2)
	gone := func(o Outcome) {
		if o != NotTried {
			t.Error("not told that the sender was stopped")
		}
		lost.Done()
	}
	a := store.AlertSettings{WebhookURL: "https://hooks.example.com/x"}
	s.Send(a, "h", Event{Message: "one"}, gone)
	s.Send(a, "h", Event{Message: "two"}, gone)
	for len(p.of("webhook")) == 0 {
		time.Sleep(time.Millisecond)
	}
	cancel()
	lost.Wait()
	waitSent(t, s)
	if got := p.of("webhook"); len(got) != 1 {
		t.Fatalf("sent %q", got)
	}
}

func TestSenderQueueIsBounded(t *testing.T) {
	defer log.SetOutput(log.Writer())
	log.SetOutput(io.Discard)
	hold := make(chan struct{})
	s := NewSender(context.Background(), func(context.Context, store.AlertSettings, string, Event) error { <-hold; return nil })
	lost := 0
	count := func(o Outcome) {
		if o == Failed {
			lost++
		}
	}
	for range maxQueue + 50 {
		s.Send(store.AlertSettings{WebhookURL: "https://hooks.example.com/x"}, "h", Event{}, count)
	}
	if lost < 49 || lost > 50 { // one may be on its way already
		t.Fatalf("%d refused", lost)
	}
	close(hold)
	waitSent(t, s)
}

func TestSenderAnswersAsSoonAsOneChannelTookIt(t *testing.T) {
	hold := make(chan struct{})
	s := NewSender(context.Background(), func(_ context.Context, a store.AlertSettings, _ string, _ Event) error {
		if channelOf(a) == "email" {
			<-hold
		}
		return nil
	})
	got := make(chan Outcome, 2)
	s.Send(hookAndMail, "h", Event{Message: "down"}, func(o Outcome) { got <- o })
	select {
	case o := <-got:
		if o != Taken {
			t.Fatalf("outcome %d", o)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("waits for the slow channel")
	}
	close(hold)
	waitSent(t, s)
	if len(got) != 0 {
		t.Fatal("answered twice")
	}
}

func TestFailuresAreLoggedWithoutTheirURL(t *testing.T) {
	err := errors.Join(
		errors.New("email: refused"),
		wrapped{&url.Error{Op: "Post", URL: "https://hooks.example.com/SECRET", Err: errors.New("connection refused")}})
	if got := stripURLs(err); strings.Contains(got, "SECRET") || !strings.Contains(got, "connection refused") || !strings.Contains(got, "email: refused") {
		t.Fatalf("logged %q", got)
	}
}

type wrapped struct{ err error }

func (w wrapped) Error() string { return "webhook: " + w.err.Error() }
func (w wrapped) Unwrap() error { return w.err }

func TestSenderKeepsTheEndFromAChannelThatMissedTheStart(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 3}}
	s := quickSender(context.Background(), p)
	say := func(state, msg string) {
		s.Send(hookAndMail, "h", Event{Key: "a", State: state, Message: msg}, ignore)
	}
	say("firing", "down") // the webhook fails three times, and works from then on
	say("resolved", "up")
	say("firing", "down again")
	say("resolved", "up again")
	waitSent(t, s)
	if got := p.of("webhook"); !slices.Equal(got, []string{"down", "down", "down", "down again", "up again"}) {
		t.Fatalf("webhook got %q", got)
	}
	if got := p.of("email"); !slices.Equal(got, []string{"down", "up", "down again", "up again"}) {
		t.Fatalf("email got %q", got)
	}
}

func TestSenderRemembersOnlySoManyMissedStarts(t *testing.T) {
	defer log.SetOutput(log.Writer())
	log.SetOutput(io.Discard)
	p := &fakeChannels{fail: map[string]int{"webhook": 1 << 20}}
	s := quickSender(context.Background(), p)
	s.pauses = nil
	for i := range maxQueue + 50 {
		s.Send(store.AlertSettings{WebhookURL: "https://hooks.example.com/x"}, "h", Event{Key: strconv.Itoa(i), State: "firing"}, ignore)
		waitSent(t, s)
	}
	if n := len(s.missed); n != maxQueue || s.missed[n-1] != "webhook "+strconv.Itoa(maxQueue+49) {
		t.Fatalf("%d remembered, the last is %q", n, s.missed[n-1])
	}
}
