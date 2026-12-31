package uptime

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/url"
	"strings"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/store"
)

// notice is something wrong that the admin should hear about once, and what was said
// of it. It is told when it starts, or once the cooldown since the last one is over if
// it is still there: a new outage is never lost, only late.
type notice struct {
	Open  bool      `json:"open,omitempty"`
	Since time.Time `json:"since,omitzero"`
	Told  bool      `json:"told,omitempty"`
	Sent  time.Time `json:"sent,omitzero"` // last time one was told, for the cooldown

	// Sending failed on every channel, so nobody knows. Tried again a few times; after
	// that, the message that it is over tells the whole story.
	Lost  bool      `json:"lost,omitempty"`
	Tries int       `json:"tries,omitempty"`
	Retry time.Time `json:"retry,omitzero"`

	sending bool // told, but still on its way
}

const maxTries = 3

func (n *notice) open(at time.Time) { *n = notice{Open: true, Since: at, Sent: n.Sent} }
func (n *notice) close()            { *n = notice{Sent: n.Sent} }

func (n *notice) due(now time.Time, cooldown time.Duration) bool {
	return n.Open && !n.Told && n.Tries < maxTries && !now.Before(n.Retry) && now.Sub(n.Sent) >= cooldown
}

func (n *notice) told(now time.Time) { n.Told, n.Sent, n.sending = true, now, true }

// saved is the notice as the file keeps it. One that is still on its way counts as not
// told: if the process ends first, it is sent after the start. Twice is better than never.
func (n notice) saved() notice {
	if n.sending {
		n.Told, n.Sent = false, time.Time{}
	}
	return n
}

// failed takes back told after nobody could be reached.
func (n *notice) failed(now time.Time) {
	n.Told, n.Lost, n.Sent, n.sending = false, true, time.Time{}, false
	n.Retry = now.Add([]time.Duration{time.Minute, 5 * time.Minute, 0}[min(n.Tries, maxTries-1)])
	n.Tries++
}

// message is one alert on its way. id and what lead back to its notice.
type message struct {
	server string
	event  alerts.Event
	id     string // of the check; empty for the core itself
	what   string // down | cert | offline
	since  time.Time
}

const stamp = "2006-01-02 15:04 UTC"

func (m *Manager) say(c *check, what, state, text string, now, since time.Time) {
	x := message{server: Local, what: what, since: since,
		event: alerts.Event{T: now, Key: "uptime.core", State: state, Message: text}}
	if c != nil {
		x.id, x.event.Key = c.ID, "uptime."+label(c.URL)
		if what == "cert" {
			x.event.Key += ".cert"
		}
		if c.Kind != KindURL {
			x.server = c.Server
		}
	}
	m.out = append(m.out, x)
}

// sayUp closes a check's outage. m.mu is held.
func (m *Manager) sayUp(c *check, now time.Time, reason string) {
	n, took := c.down, span(now.Sub(c.down.Since))
	c.down.close()
	m.dirty = true
	switch {
	case c.Mute:
	case n.Told:
		m.say(c, "down", "resolved", fmt.Sprintf("%s is up again after %s", label(c.URL), took), now, n.Since)
	case n.Lost:
		m.say(c, "down", "resolved", fmt.Sprintf("%s was down for %s and is up again: %s. The alert could not be sent earlier.",
			label(c.URL), took, reason), now, n.Since)
	}
}

// sayOnline closes the core's own outage. m.mu is held.
func (m *Manager) sayOnline(now time.Time) {
	n := m.offline
	m.offline.close()
	m.dirty = true
	took := span(now.Sub(n.Since))
	switch {
	case n.Told:
		m.say(nil, "offline", "resolved", "The core is online again after "+took, now, n.Since)
	case n.Lost:
		m.say(nil, "offline", "resolved", fmt.Sprintf("The core was offline for %s, from %s. This does not count as downtime of the watched sites.",
			took, n.Since.UTC().Format(stamp)), now, n.Since)
	}
}

// tell sends what there is to say now.
func (m *Manager) tell() {
	m.mu.Lock()
	now := m.now()
	cooldown := time.Duration(m.alerts.CooldownMin) * time.Minute
	if m.offline.Open {
		if m.offline.due(now, cooldown) {
			m.say(nil, "offline", "firing", "The core seems to be offline: none of the watched sites answers, and the core can't look up their names or has no route. "+
				"No alert is sent for each site, and this does not count as their downtime.", now, m.offline.Since)
			m.offline.told(now)
			m.dirty = true
		}
	} else {
		for _, c := range m.checks {
			if !c.active() {
				continue
			}
			if !c.Mute && c.down.due(now, cooldown) {
				m.say(c, "down", "firing", fmt.Sprintf("%s is down: %s (since %s)", label(c.URL), c.reason, c.down.Since.UTC().Format(stamp)), now, c.down.Since)
				c.down.told(now)
				m.dirty = true
			}
			m.tellCert(c, now, cooldown)
		}
	}
	list, settings := m.out, m.alerts
	m.out = nil
	m.mu.Unlock()
	if len(list) > 0 {
		m.send(settings, list)
	}
}

// certEnds reports a certificate that ends within the core's CertDays. m.mu is held.
func (m *Manager) certEnds(c *check, now time.Time) bool {
	return m.alerts.CertDays > 0 && !c.certEnd.IsZero() && c.certEnd.Sub(now) < time.Duration(m.alerts.CertDays)*24*time.Hour
}

// certSoon is certEnds without the gate's own domains: their renewal has an alert of its
// own. sure is false until every server was asked for its domains. m.mu is held.
func (m *Manager) certSoon(c *check, now time.Time) (soon, sure bool) {
	if c.Kind == KindDomain || !m.certEnds(c, now) {
		return false, true
	}
	// An address typed by hand may be on one of the gate's domains.
	sure = true
	for _, s := range m.servers {
		if n, ok := m.lookup(s.id, siteOf(c.URL)); ok && n.Kind == KindDomain {
			return false, true
		}
		if l := m.lists[s.id]; c.Kind == KindURL && (l == nil || l.domains.tried.IsZero()) {
			sure = false
		}
	}
	return sure, sure
}

// tellCert warns once per certificate. m.mu is held.
func (m *Manager) tellCert(c *check, now time.Time, cooldown time.Duration) {
	soon, sure := m.certSoon(c, now)
	if !sure {
		return // syncLater asks
	}
	day := c.certEnd.UTC().Format("2006-01-02")
	switch {
	case soon && !c.cert.Open && !c.certFor.Equal(c.certEnd):
		c.certFor = c.certEnd
		c.cert.open(now)
		m.dirty = true
	case !soon && c.cert.Open:
		if c.cert.Told && !c.Mute && c.certEnd.After(c.certFor) {
			m.say(c, "cert", "resolved", fmt.Sprintf("The certificate of %s was renewed and now ends on %s", hostOf(c.URL), day), now, c.cert.Since)
		}
		c.cert.close()
		m.dirty = true
	}
	if c.Mute || !c.cert.due(now, cooldown) {
		return
	}
	text := fmt.Sprintf("The certificate of %s ends in %d days (%s)", hostOf(c.URL), int(c.certEnd.Sub(now).Hours()/24), day)
	if !c.certEnd.After(now) {
		text = fmt.Sprintf("The certificate of %s ended on %s", hostOf(c.URL), day)
	}
	m.say(c, "cert", "firing", text, now, c.cert.Since)
	c.cert.told(now)
	m.dirty = true
}

// deliver sends alerts one by one. One that reached nobody is tried again later.
func (m *Manager) deliver(a store.AlertSettings, list []message) {
	m.sendMu.Lock()
	defer m.sendMu.Unlock()
	for _, x := range list {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		err := m.notify(ctx, x.server, a, x.event)
		cancel()
		if err != nil {
			log.Printf("uptime: alert %s: %s", x.event.Key, quiet(err))
		}
		if x.event.State != "firing" {
			continue
		}
		m.mu.Lock()
		if n := m.noticeOf(x); n != nil && n.Open && n.sending && n.Since.Equal(x.since) {
			n.sending, m.dirty = false, true
			if err != nil && reachedNobody(a, err) {
				n.failed(m.now())
			}
		}
		m.mu.Unlock()
	}
}

func (m *Manager) noticeOf(x message) *notice {
	if x.id == "" {
		return &m.offline
	}
	c := m.checks[x.id]
	switch {
	case c == nil:
		return nil
	case x.what == "cert":
		return &c.cert
	}
	return &c.down
}

// parts splits what errors.Join put together.
func parts(err error) []error {
	var j interface{ Unwrap() []error }
	if errors.As(err, &j) {
		return j.Unwrap()
	}
	return []error{err}
}

// reachedNobody reports whether every configured channel failed. When one worked,
// sending again would repeat the alert there.
func reachedNobody(a store.AlertSettings, err error) bool {
	n := 0
	if a.WebhookURL != "" {
		n++
	}
	if a.SMTPHost != "" && a.SMTPTo != "" {
		n++
	}
	if a.TelegramToken != "" && a.TelegramChat != "" {
		n++
	}
	if a.NtfyURL != "" {
		n++
	}
	return len(parts(err)) >= n
}

// quiet is the error without the address it was sent to: a webhook's URL is a secret,
// and Go puts it in the error.
func quiet(err error) string {
	var out []string
	for _, e := range parts(err) {
		var ue *url.Error
		if errors.As(e, &ue) {
			out = append(out, "the request failed: "+ue.Err.Error())
		} else {
			out = append(out, e.Error())
		}
	}
	return strings.Join(out, "; ")
}

// span writes a length of time the way people say it.
func span(d time.Duration) string {
	mins := int(d.Round(time.Minute) / time.Minute)
	h, days := mins/60, mins/60/24
	switch {
	case mins < 1:
		return "less than a minute"
	case h < 1:
		return fmt.Sprintf("%d min", mins)
	case days < 1:
		return strings.TrimSuffix(fmt.Sprintf("%d h %d min", h, mins%60), " 0 min")
	case days == 1:
		return strings.TrimSuffix(fmt.Sprintf("1 day %d h", h%24), " 0 h")
	}
	return strings.TrimSuffix(fmt.Sprintf("%d days %d h", days, h%24), " 0 h")
}
