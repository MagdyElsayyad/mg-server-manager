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

// failedPause is the time before a message that no channel took is sent again. The cooldown
// does not count then, since nobody was told, but some webhooks answer with an error and
// show the message all the same.
const failedPause = 5 * time.Minute

// overLimit is how long the end of an alert is worth sending late.
const overLimit = 24 * time.Hour

// Tracker follows alerts from one round of checks to the next. It decides what goes in
// the history (every start and end) and what is sent: a start once the cooldown since the
// last message about it has passed, and an end only when its start was sent. What no
// channel took is sent again after failedPause. The caller guards it and gives it the
// time. Its zero value is ready to use.
type Tracker struct {
	Active map[string]Active    `json:"active,omitempty"`
	Told   map[string]time.Time `json:"told,omitempty"` // last start that a channel took per alert, for the cooldown
	Over   map[string]Over      `json:"over,omitempty"` // ends that no channel took yet, though one took the start

	// asked has the starts that the sender has no answer about yet, and ending the ends in
	// Over. They are not saved: after a restart they count as not sent, because twice is
	// better than never.
	asked, ending map[string]asked
}

type asked struct {
	since time.Time // which outage
	at    time.Time
}

// Active is an alert that is firing.
type Active struct {
	Firing
	Sent   bool      `json:"sent,omitempty"`  // a channel took its start, so its end will be sent too
	Failed time.Time `json:"failed,omitzero"` // when its start was last sent and no channel took it
}

// Over is the end of an alert that still has to reach a channel.
type Over struct {
	Event
	Failed time.Time `json:"failed,omitzero"` // when it was last sent and no channel took it
}

// Step takes everything that is wrong now (key to message) and returns what is new for
// the history and what to send, in order. A firing alert that is missing from cond is
// over, unless unknown says that this round could not tell. Answer must be called for
// every event in send: until then nothing more is sent about that alert, except its end.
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
	if t.Over == nil {
		t.Over = map[string]Over{}
	}
	if t.ending == nil {
		t.ending = map[string]asked{}
	}
	within := func(at time.Time, pause time.Duration) bool {
		ago := now.Sub(at)
		return !at.IsZero() && ago >= 0 && ago < pause // a time ahead of now is from a clock that was wrong
	}
	for _, k := range slices.Sorted(maps.Keys(cond)) {
		f, old := t.Active[k]
		if !old {
			f = Active{Firing: Firing{Key: k, Since: now, Message: clipText(cond[k])}}
			news = append(news, Event{T: now, Key: k, State: "firing", Message: f.Message})
		}
		_, busy := t.asked[k]
		_, ending := t.ending[k]
		if _, unheard := t.Over[k]; unheard && !busy && !ending {
			// No channel took the end of the outage before this one, so the last thing people
			// read is that k fires. That is true again: only its end is left to send.
			delete(t.Over, k)
			f.Sent = true
		}
		if !f.Sent && !busy && !within(t.Told[k], cooldown) && !within(f.Failed, failedPause) {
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
		if f.Sent && len(t.Over) < maxQueue {
			t.Over[k] = Over{Event: e} // sent below
			delete(t.ending, k)
		} else if f.Sent || t.asked[k].since.Equal(f.Since) {
			send = append(send, e)
		}
	}
	for _, k := range slices.Sorted(maps.Keys(t.Over)) {
		o := t.Over[k]
		_, on := t.Active[k]
		_, busy := t.ending[k]
		if on || busy || within(o.Failed, failedPause) {
			continue
		}
		if !within(o.T, overLimit) {
			delete(t.Over, k)
			continue
		}
		t.ending[k] = asked{o.T, now}
		send = append(send, o.Event)
	}
	for k := range t.Told {
		if _, on := t.Active[k]; !on && !within(t.Told[k], cooldown) {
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

// Answer notes what became of an event (e is what Step gave to send). One that failed is
// sent again after failedPause, one that was not tried with the next round: a start only
// if the alert still fires. It reports a change that has to be saved.
func (t *Tracker) Answer(key string, e Event, o Outcome) bool {
	if e.State != "firing" {
		return t.answerEnd(key, e, o)
	}
	q, ok := t.asked[key]
	if !ok || !q.since.Equal(e.T) {
		return false
	}
	delete(t.asked, key)
	if o == NotTried {
		return false
	}
	if o == Taken {
		t.Told[key] = q.at
	}
	f, on := t.Active[key]
	if !on || !f.Since.Equal(e.T) {
		return o == Taken
	}
	f.Sent, f.Failed = o == Taken, time.Time{}
	if o == Failed {
		f.Failed = q.at
	}
	t.Active[key] = f
	return true
}

func (t *Tracker) answerEnd(key string, e Event, o Outcome) bool {
	q, ok := t.ending[key]
	if !ok || !q.since.Equal(e.T) {
		return false
	}
	delete(t.ending, key)
	end, ok := t.Over[key]
	if !ok || o == NotTried {
		return false
	}
	if o == Taken {
		delete(t.Over, key)
	} else {
		end.Failed = q.at
		t.Over[key] = end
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
