package alerts

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func allKnown(string) bool { return false }

func eventList(es []Event) string {
	var s []string
	for _, e := range es {
		s = append(s, e.Key+" "+e.State)
	}
	return strings.Join(s, ", ")
}

func TestTrackerSteps(t *testing.T) {
	const cooldown = time.Hour
	start := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	down := map[string]string{"a": "a is down"}
	up := map[string]string{}
	type step struct {
		at         time.Duration
		cond       map[string]string
		unknown    bool
		news, send string
	}
	for name, steps := range map[string][]step{
		"second outage is sent once the cooldown passed": {
			{0, down, false, "a firing", "a firing"},
			{time.Minute, down, false, "", ""},
			{2 * time.Minute, up, false, "a resolved", "a resolved"},
			{3 * time.Minute, down, false, "a firing", ""},
			{59 * time.Minute, down, false, "", ""},
			{60 * time.Minute, down, false, "", "a firing"},
			{61 * time.Minute, down, false, "", ""},
			{62 * time.Minute, up, false, "a resolved", "a resolved"},
		},
		"an end is sent only when its start was": {
			{0, down, false, "a firing", "a firing"},
			{time.Minute, up, false, "a resolved", "a resolved"},
			{2 * time.Minute, down, false, "a firing", ""},
			{3 * time.Minute, up, false, "a resolved", ""},
		},
		"unknown is not over": {
			{0, down, false, "a firing", "a firing"},
			{time.Minute, up, true, "", ""},
			{2 * time.Minute, down, false, "", ""},
			{3 * time.Minute, up, false, "a resolved", "a resolved"},
		},
		"a clock set back does not silence": {
			{24 * time.Hour, down, false, "a firing", "a firing"},
			{24*time.Hour + time.Minute, up, false, "a resolved", "a resolved"},
			{0, down, false, "a firing", "a firing"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			var tr Tracker
			for i, s := range steps {
				news, send := tr.Step(start.Add(s.at), cooldown, s.cond, func(string) bool { return s.unknown })
				for _, e := range send {
					tr.Answer(e.Key, e, Taken)
				}
				if eventList(news) != s.news || eventList(send) != s.send {
					t.Fatalf("step %d: news %q, send %q; want %q, %q", i, eventList(news), eventList(send), s.news, s.send)
				}
			}
		})
	}
}

func TestTrackerLateMessage(t *testing.T) {
	var tr Tracker
	now := time.Now()
	step := func(after time.Duration, msg string) []Event {
		now = now.Add(after)
		cond := map[string]string{}
		if msg != "" {
			cond["a"] = msg
		}
		_, send := tr.Step(now, time.Hour, cond, allKnown)
		for _, e := range send {
			tr.Answer(e.Key, e, Taken)
		}
		return send
	}
	step(0, "down")
	step(time.Minute, "")
	step(time.Minute, "down for 1 second")
	since := now
	send := step(time.Hour, "down for 1 hour")
	if len(send) != 1 || send[0].Message != "down for 1 hour" || !send[0].T.Equal(since) {
		t.Fatalf("late message: %+v, want the present text and the time it began (%s)", send, since)
	}
}

func TestTrackerAnswers(t *testing.T) {
	now := time.Now()
	down := map[string]string{"a": "down"}
	for name, c := range map[string]struct {
		o           Outcome
		save        bool
		next, later string // what is sent in the next round, and after the cooldown
	}{
		"taken":     {Taken, true, "", ""},
		"failed":    {Failed, true, "", "a firing"},
		"not tried": {NotTried, false, "a firing", ""},
	} {
		t.Run(name, func(t *testing.T) {
			var tr Tracker
			_, send := tr.Step(now, time.Hour, down, allKnown)
			if _, again := tr.Step(now.Add(2*time.Hour), 0, down, allKnown); len(again) != 0 {
				t.Fatalf("sent again before the answer: %v", again)
			}
			if tr.Active["a"].Sent || len(tr.Told) != 0 {
				t.Fatal("counts as sent before the answer")
			}
			if got := tr.Answer("a", send[0], c.o); got != c.save || tr.Answer("a", send[0], c.o) {
				t.Fatalf("change %v, want %v, and only once", got, c.save)
			}
			_, send = tr.Step(now.Add(time.Minute), time.Hour, down, allKnown)
			if eventList(send) != c.next {
				t.Fatalf("next round: %q, want %q", eventList(send), c.next)
			}
			if _, send = tr.Step(now.Add(time.Hour), time.Hour, down, allKnown); eventList(send) != c.later {
				t.Fatalf("after the cooldown: %q, want %q", eventList(send), c.later)
			}
		})
	}
}

// Without a cooldown a channel that always fails is not called with every round.
func TestTrackerPausesAfterAFailure(t *testing.T) {
	var tr Tracker
	start := time.Now()
	down := map[string]string{"a": "down"}
	sent := 0
	for at := time.Duration(0); at <= 2*failedPause; at += 5 * time.Second {
		_, send := tr.Step(start.Add(at), 0, down, allKnown)
		for _, e := range send {
			sent++
			tr.Answer("a", e, Failed)
		}
	}
	if sent != 3 {
		t.Fatalf("sent %d times, want 3", sent)
	}
	// The next outage does not wait for the pause of this one.
	at := start.Add(2*failedPause + time.Second)
	tr.Step(at, 0, nil, allKnown)
	if _, send := tr.Step(at.Add(time.Second), 0, down, allKnown); eventList(send) != "a firing" {
		t.Fatalf("the next outage: %q", eventList(send))
	}
}

// The answer may come when that outage is over, and even when the next one has begun.
func TestTrackerLateAnswer(t *testing.T) {
	var tr Tracker
	now := time.Now()
	down := map[string]string{"a": "down"}
	step := func(after time.Duration, cond map[string]string) []Event {
		_, send := tr.Step(now.Add(after), time.Hour, cond, allKnown)
		return send
	}
	first := step(0, down)
	if s := eventList(step(time.Minute, nil)); s != "a resolved" { // the sender drops it if the start is lost
		t.Fatalf("end while the start is on its way: %q", s)
	}
	step(2*time.Minute, down)
	tr.Answer("a", first[0], Taken)
	if tr.Active["a"].Sent {
		t.Fatal("the first outage's answer was taken for the second's")
	}
	if s := step(3*time.Minute, nil); len(s) != 0 {
		t.Fatalf("end of an outage nobody heard of: %v", s)
	}
	if s := step(4*time.Minute, down); len(s) != 0 {
		t.Fatalf("sent inside the cooldown: %v", s)
	}
}

func TestTrackerIsBounded(t *testing.T) {
	var tr Tracker
	now := time.Now()
	for i := range 500 { // short-lived names, each with one outage
		_, send := tr.Step(now.Add(time.Duration(i)*time.Minute), time.Hour, map[string]string{fmt.Sprint("ctr.job-", i): "down"}, allKnown)
		for _, e := range send {
			tr.Answer(e.Key, e, Taken)
		}
	}
	if len(tr.Active) != 1 || len(tr.Told) > 62 || len(tr.asked) != 0 {
		t.Fatalf("%d active, %d told, %d asked", len(tr.Active), len(tr.Told), len(tr.asked))
	}
	_, send := tr.Step(now, 0, map[string]string{"long": "x" + strings.Repeat("é", maxMessage)}, allKnown)
	i := slices.IndexFunc(send, func(e Event) bool { return e.Key == "long" })
	if m := send[i].Message; len(m) > maxMessage+len("…") || !utf8.ValidString(m) {
		t.Fatalf("message of %d bytes, valid UTF-8: %v", len(m), utf8.ValidString(m))
	}
}

func TestFiringKeepsItsOrder(t *testing.T) {
	var tr Tracker
	cond := map[string]string{}
	for i := range 50 { // all found in the same round
		cond[fmt.Sprintf("ctr.%02d", i)] = "down"
	}
	tr.Step(time.Now(), time.Hour, cond, allKnown)
	for i, f := range tr.Firing() {
		if f.Key != fmt.Sprintf("ctr.%02d", i) {
			t.Fatalf("place %d has %s", i, f.Key)
		}
	}
}
