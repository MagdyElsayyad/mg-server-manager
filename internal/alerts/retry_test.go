package alerts

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"servergate/internal/docker"
	"servergate/internal/store"
)

// A start that reached nobody does not count for the cooldown of the next outage.
func TestFailedStartDoesNotSilenceTheNextOutage(t *testing.T) {
	var tr Tracker
	now := time.Now()
	down := map[string]string{"a": "down"}
	_, send := tr.Step(now, time.Hour, down, allKnown)
	tr.Answer("a", send[0], Failed)
	if _, send = tr.Step(now.Add(time.Minute), time.Hour, nil, allKnown); len(send) != 0 {
		t.Fatalf("end of an outage nobody heard of: %v", send)
	}
	if _, send = tr.Step(now.Add(2*time.Minute), time.Hour, down, allKnown); eventList(send) != "a firing" {
		t.Fatalf("the next outage: %q", eventList(send))
	}
}

func TestFailedEndIsSentAgain(t *testing.T) {
	now := time.Now()
	down := map[string]string{"a": "down"}
	// ended is a tracker whose alert was sent and is over, but the end reached nobody.
	ended := func() *Tracker {
		tr := &Tracker{}
		_, send := tr.Step(now, time.Hour, down, allKnown)
		tr.Answer("a", send[0], Taken)
		_, send = tr.Step(now.Add(time.Minute), time.Hour, nil, allKnown)
		if _, again := tr.Step(now.Add(2*time.Minute), time.Hour, nil, allKnown); len(again) != 0 {
			t.Fatalf("sent again before the answer: %v", again)
		}
		if eventList(send) != "a resolved" || !tr.Answer("a", send[0], Failed) {
			t.Fatalf("end: %q, or its failure is not saved", eventList(send))
		}
		return tr
	}
	step := func(tr *Tracker, after time.Duration, cond map[string]string) string {
		_, send := tr.Step(now.Add(after), time.Hour, cond, allKnown)
		for _, e := range send {
			tr.Answer(e.Key, e, Taken)
		}
		return eventList(send)
	}

	tr := ended()
	if s := step(tr, failedPause, nil); s != "" {
		t.Fatalf("sent again before the pause was over: %q", s)
	}
	if s := step(tr, time.Minute+failedPause, nil); s != "a resolved" {
		t.Fatalf("after the pause: %q", s)
	}
	if s := step(tr, time.Hour, nil); s != "" || len(tr.Over) != 0 {
		t.Fatalf("sent after it arrived: %q", s)
	}

	tr = ended() // it fires again first: people still think it does, and hear of the end once
	if s := step(tr, 3*time.Minute, down); s != "" {
		t.Fatalf("fires again: %q", s)
	}
	if s := step(tr, 20*time.Minute, nil); s != "a resolved" {
		t.Fatalf("end of both: %q", s)
	}

	tr = ended()
	if s := step(tr, overLimit+time.Hour, nil); s != "" || len(tr.Over) != 0 {
		t.Fatalf("a day late: %q", s)
	}
}

// The end of an alert waits in the file too, until a channel took it.
func TestFailedEndIsSentAfterARestart(t *testing.T) {
	dir, p := t.TempDir(), &fakeChannels{}
	now := time.Now()
	m := startGate(t, dir, p)
	m.finish(now, hookOnly, map[string]string{"ctr.web": "web is down"})
	waitSent(t, m.out)
	p.fail = map[string]int{"webhook": 3}
	m.finish(now.Add(time.Minute), hookOnly, nil)
	waitSent(t, m.out)
	m = startGate(t, dir, p)
	m.finish(now.Add(2*time.Minute), hookOnly, nil)
	waitSent(t, m.out)
	if n := len(p.of("webhook")); n != 4 {
		t.Fatalf("%d tries, want 4 before the pause is over", n)
	}
	m.finish(now.Add(time.Minute+failedPause), hookOnly, nil)
	waitSent(t, m.out)
	m.finish(now.Add(time.Hour), hookOnly, nil)
	waitSent(t, m.out)
	if got := p.of("webhook"); len(got) != 5 || got[4] != "Resolved: web is down" {
		t.Fatalf("sent %q", got)
	}
}

func TestWaitingMessagesUseTheCorrectedAddress(t *testing.T) {
	tried := make(chan struct{}, 10)
	var mu sync.Mutex
	var got []string
	s := NewSender(context.Background(), func(_ context.Context, a store.AlertSettings, _ string, e Event) error {
		if a.WebhookURL != "https://right.example.com" {
			tried <- struct{}{}
			return errors.New("HTTP 404")
		}
		mu.Lock()
		got = append(got, e.Key)
		mu.Unlock()
		return nil
	})
	s.pauses = []time.Duration{100 * time.Millisecond}
	wrong := store.AlertSettings{WebhookURL: "https://wrong.example.com"}
	s.Send(wrong, "h", Event{Key: "a", State: "firing"}, ignore)
	s.Send(wrong, "h", Event{Key: "b", State: "firing"}, ignore)
	<-tried
	s.Use(store.AlertSettings{WebhookURL: "https://right.example.com"})
	waitSent(t, s)
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(got, []string{"a", "b"}) || len(tried) != 0 {
		t.Fatalf("arrived %q, %d more tries at the old address", got, len(tried))
	}
}

func TestNothingMoreIsSentToARemovedChannel(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 100}}
	s := quickSender(context.Background(), p)
	s.pauses = []time.Duration{100 * time.Millisecond}
	s.Send(store.AlertSettings{WebhookURL: "https://hooks.example.com/x"}, "h", Event{Key: "a", State: "firing", Message: "down"}, ignore)
	for len(p.of("webhook")) == 0 {
		time.Sleep(time.Millisecond)
	}
	s.Use(store.AlertSettings{})
	waitSent(t, s)
	if n := len(p.of("webhook")); n != 1 {
		t.Fatalf("%d tries, want only the one before", n)
	}
}

// The webhook never heard of the start, so not telling it about the end is no success.
func TestEndThatOnlyTheOtherChannelNeedsCanFail(t *testing.T) {
	p := &fakeChannels{fail: map[string]int{"webhook": 3}}
	s := quickSender(context.Background(), p)
	s.Send(hookAndMail, "h", Event{Key: "a", State: "firing", Message: "down"}, ignore)
	waitSent(t, s)
	p.fail["email"] = 3
	var got []Outcome
	for range 2 {
		s.Send(hookAndMail, "h", Event{Key: "a", State: "resolved", Message: "up"}, func(o Outcome) { got = append(got, o) })
		waitSent(t, s)
	}
	if !slices.Equal(got, []Outcome{Failed, Taken}) || slices.Contains(p.of("webhook"), "up") {
		t.Fatalf("outcomes %v, webhook got %q", got, p.of("webhook"))
	}
}

// Stopped in the panel, and started elsewhere before a sample saw it down.
func TestCrashAfterAStartOutsideTheGate(t *testing.T) {
	dir := t.TempDir()
	m := startGate(t, dir, &fakeChannels{})
	m.ExpectStop("web")
	m.Stopped("web", "a")
	m.Stopped("other", "b") // not announced: nothing to note
	m = startGate(t, dir, &fakeChannels{})
	at := m.stops["web"].Down
	c := docker.Container{ID: "a", Names: []string{"/web"}, State: "running", Status: "Up 5 seconds"}
	m.checkStop(c, at.Add(time.Second)) // maybe a list from before the stop
	if len(m.stops) != 1 {
		t.Fatalf("marks: %v", m.stops)
	}
	m.checkStop(c, at.Add(startGrace+time.Second))
	c.State, c.Status = "exited", "Exited (1) 1 second ago"
	m.checkStop(c, at.Add(time.Minute))
	if containerProblem(c, m.stops) == "" {
		t.Fatal("the crash was taken for the stop")
	}
}
