package alerts

import (
	"cmp"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// maxMessage bounds an alert's text, which may come from Docker or from an agent.
const maxMessage = 500

// failedPause is the least time before a start that no channel took is sent again: the
// cooldown may be zero, and some webhooks answer with an error but show the message.
const failedPause = 5 * time.Minute

// Tracker follows alerts from one round of checks to the next. It decides what goes in
// the history (every start and end) and what is sent: a start once the cooldown since the
// last message about it has passed, and an end only when its start was sent. The caller
// guards it and gives it the time. Its zero value is ready to use.
type Tracker struct {
	Active map[string]Active    `json:"active,omitempty"`
	Told   map[string]time.Time `json:"told,omitempty"` // last start sent per alert, for the cooldown

	// asked has the starts that the sender has no answer about yet. It is not saved: after a
	// restart they count as not sent, because twice is better than never.
	asked map[string]asked
}

type asked struct {
	since time.Time // which outage
	at    time.Time
}

// Active is an alert that is firing.
type Active struct {
	Firing
	Sent bool `json:"sent,omitempty"` // a channel took its start, so its end will be sent too
}

// Step takes everything that is wrong now (key to message) and returns what is new for
// the history and what to send, in order. A firing alert that is missing from cond is
// over, unless unknown says that this round could not tell. Answer must be called for
// every start in send: until then nothing more is sent about that alert, except its end.
func (t *Tracker) Step(now time.Time, cooldown time.Duration, cond map[string]string, unknown func(key string) bool) (news, send []Event) {
	if t.Active == nil {
		t.Active = map[string]Active{}
	}
	if t.Told == nil {
		t.Told = map[string]time.Time{}
	}
	if t.asked == nil {
		t.asked = map[string]asked{}
	}
	waiting := func(key string, pause time.Duration) bool {
		told, ok := t.Told[key]
		ago := now.Sub(told)
		return ok && ago >= 0 && ago < pause // a time ahead of now is from a clock that was wrong
	}
	for _, k := range slices.Sorted(maps.Keys(cond)) {
		f, old := t.Active[k]
		if !old {
			f = Active{Firing: Firing{Key: k, Since: now, Message: clipText(cond[k])}}
			news = append(news, Event{T: now, Key: k, State: "firing", Message: f.Message})
		}
		pause := cooldown
		if !t.Told[k].Before(f.Since) { // this same start was tried
			pause = max(pause, failedPause)
		}
		if _, busy := t.asked[k]; !f.Sent && !busy && !waiting(k, pause) {
			f.Message = clipText(cond[k])
			t.asked[k] = asked{f.Since, now}
			send = append(send, Event{T: f.Since, Key: k, State: "firing", Message: f.Message})
		}
		t.Active[k] = f
	}
	for _, k := range slices.Sorted(maps.Keys(t.Active)) {
		if _, still := cond[k]; still || unknown(k) {
			continue
		}
		f := t.Active[k]
		delete(t.Active, k)
		e := Event{T: now, Key: k, State: "resolved", Message: "Resolved: " + f.Message}
		news = append(news, e)
		if f.Sent || t.asked[k].since.Equal(f.Since) {
			send = append(send, e)
		}
	}
	for k := range t.Told {
		if _, on := t.Active[k]; !on && !waiting(k, cooldown) {
			delete(t.Told, k)
		}
	}
	return news, send
}

// Outcome is what became of an event that was given to a Sender.
type Outcome int

const (
	NotTried Outcome = iota // there is no channel, or the sender was stopped before all its tries
	Failed                  // no channel took it
	Taken                   // at least one channel took it
)

// Answer notes what became of the start of an alert (e is what Step gave to send). One
// that failed is sent again after the cooldown (failedPause at least), one that was not
// tried with the next round, if the alert still fires. It reports a change that has to be saved.
func (t *Tracker) Answer(key string, e Event, o Outcome) bool {
	q, ok := t.asked[key]
	if !ok || e.State != "firing" || !q.since.Equal(e.T) {
		return false
	}
	delete(t.asked, key)
	if o == NotTried {
		return false
	}
	t.Told[key] = q.at
	if f, ok := t.Active[key]; ok && f.Since.Equal(e.T) {
		f.Sent = o == Taken
		t.Active[key] = f
	}
	return true
}

// Firing lists the active alerts, oldest first, in an order that stays the same.
func (t *Tracker) Firing() []Firing {
	out := make([]Firing, 0, len(t.Active))
	for _, f := range t.Active {
		out = append(out, f.Firing)
	}
	slices.SortFunc(out, func(a, b Firing) int {
		return cmp.Or(a.Since.Compare(b.Since), strings.Compare(a.Key, b.Key))
	})
	return out
}

func clipText(s string) string {
	if len(s) <= maxMessage {
		return s
	}
	n := maxMessage
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n] + "…"
}
