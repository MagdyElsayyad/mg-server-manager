// Package alerts turns metrics and container states into notifications sent by
// webhook (Slack, Discord or any JSON endpoint) and/or email.
package alerts

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/smtp"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/store"
)

type Event struct {
	T       time.Time `json:"t"`
	Key     string    `json:"key"`
	State   string    `json:"state"` // firing | resolved
	Message string    `json:"message"`
	Server  string    `json:"server,omitempty"` // the agent's server, in the core's history
}

type Firing struct {
	Key     string    `json:"key"`
	Since   time.Time `json:"since"`
	Message string    `json:"message"`
}

type Manager struct {
	crash crashWatch // apps that crash and come back

	st  *store.Store
	col *metrics.Collector
	mu  sync.Mutex
	// guarded by mu, and saved in path (see journal.go)
	tracker Tracker
	events  []Event
	stops   map[string]stopMark // containers stopped from the gate: not an incident
	relay   json.RawMessage     // package fleet's state
	crashes json.RawMessage     // what the open crash alerts are about (see crash_saved.go)
	dirty   bool                // something above is not saved yet

	path       string
	began      time.Time
	first      time.Time // the first round since then
	listErr    error     // why the last round could not list the containers; only Evaluate uses it
	out        *Sender
	saveMu     sync.Mutex
	saveFailed bool // guarded by saveMu
}

func New(st *store.Store, col *metrics.Collector) *Manager {
	return &Manager{st: st, col: col, stops: map[string]stopMark{},
		out: NewSender(context.Background(), func(ctx context.Context, a store.AlertSettings, _ string, e Event) error {
			return Notify(ctx, a, e)
		})}
}

func (m *Manager) Firing() []Firing {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.tracker.Firing()
}

func (m *Manager) Events() []Event {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]Event, len(m.events))
	for i, e := range m.events { // newest first
		out[len(m.events)-1-i] = e
	}
	return out
}

var exitRe = regexp.MustCompile(`Exited \((\d+)\)`)

// Evaluate runs after every host sample.
func (m *Manager) Evaluate() {
	snap := m.st.Snapshot()
	a := snap.Alerts
	now := time.Now()
	cond := map[string]string{} // key -> message, for everything currently wrong

	window := time.Duration(max(a.ForMinutes, 1)) * time.Minute
	if a.CPUPct > 0 {
		if v, ok := m.col.HostAvg(0, window); ok && v >= a.CPUPct {
			cond["host.cpu"] = fmt.Sprintf("CPU averaged %.0f%% over the last %s (threshold %.0f%%)", v, window, a.CPUPct)
		}
	}
	if a.MemPct > 0 {
		if v, ok := m.col.HostAvg(1, window); ok && v >= a.MemPct {
			cond["host.mem"] = fmt.Sprintf("Memory averaged %.0f%% over the last %s (threshold %.0f%%)", v, window, a.MemPct)
		}
	}
	if a.MemGrowth {
		growthProblems(m.col.MemGrowth(), now, cond)
	}
	h := m.col.Latest()
	if a.DiskPct > 0 && h.DiskTotal > 0 && h.DiskPct >= a.DiskPct {
		cond["host.disk"] = fmt.Sprintf("Disk is %.0f%% full (threshold %.0f%%)", h.DiskPct, a.DiskPct)
	}
	if a.ContainerDown {
		list, _, err := m.col.Containers()
		m.listErr = err
		if err == nil {
			m.mu.Lock()
			for _, c := range list {
				m.checkStop(c, now)
				if msg := containerProblem(c, m.stops); msg != "" {
					cond["ctr."+c.Name()] = msg
				}
			}
			m.forgetStops(list, now)
			m.mu.Unlock()
		}
	}
	m.checkCrashes(a.ContainerDown, now, cond)
	if a.CertDays > 0 {
		for _, d := range snap.Domains {
			if !d.Enabled || !d.HTTPS || d.Cert.NotAfter.IsZero() {
				continue
			}
			left := time.Until(d.Cert.NotAfter)
			if left < time.Duration(a.CertDays)*24*time.Hour {
				cond["cert."+d.Primary()] = fmt.Sprintf("Certificate for %s expires in %.0f days (%s)",
					d.Primary(), left.Hours()/24, d.Cert.NotAfter.Format("2006-01-02"))
			}
		}
	}

	m.finish(now, a, cond)
}

func containerProblem(c docker.Container, expected map[string]stopMark) string {
	name := c.Name()
	if c.ShortLived() {
		return "" // a deploy runner: a failed deploy is reported by the core, as a deploy
	}
	switch {
	case c.State == "restarting":
		return fmt.Sprintf("Container %s is restart-looping (%s)", name, c.Status)
	case strings.Contains(c.Status, "(unhealthy)"):
		return fmt.Sprintf("Container %s is unhealthy (%s)", name, c.Status)
	case c.State == "exited" || c.State == "dead":
		if _, ok := expected[name]; ok {
			return ""
		}
		mm := exitRe.FindStringSubmatch(c.Status)
		if mm == nil {
			return ""
		}
		if code, _ := strconv.Atoi(mm[1]); code != 0 {
			return fmt.Sprintf("Container %s stopped with exit code %d (%s)", name, code, c.Status)
		}
	}
	return ""
}

// Notify sends one event about this server to every configured channel.
func Notify(ctx context.Context, a store.AlertSettings, e Event) error {
	host := "server"
	if h, err := hostnameOf(); err == nil {
		host = h
	}
	return NotifyAs(ctx, a, host, e)
}

// Thresholds is a without its webhook and email: what the core gives its agents,
// which find problems with it but leave telling anyone to the core.
func Thresholds(a store.AlertSettings) store.AlertSettings {
	return store.AlertSettings{CPUPct: a.CPUPct, MemPct: a.MemPct, DiskPct: a.DiskPct, ForMinutes: a.ForMinutes,
		MemGrowth:     a.MemGrowth,
		ContainerDown: a.ContainerDown, CertDays: a.CertDays, CooldownMin: a.CooldownMin}
}

// NotifyAs sends one event about the named server to every configured channel.
func NotifyAs(ctx context.Context, a store.AlertSettings, host string, e Event) error {
	icon := "🔴"
	if e.State == "resolved" {
		icon = "✅"
	}
	text := fmt.Sprintf("%s [%s] %s", icon, host, e.Message)
	var errs []error
	sent := false
	if a.WebhookURL != "" {
		sent = true
		if err := webhook(ctx, a.WebhookURL, text, e); err != nil {
			errs = append(errs, fmt.Errorf("webhook: %w", err))
		}
	}
	if a.SMTPHost != "" && a.SMTPTo != "" {
		sent = true
		subj := fmt.Sprintf("[%s] %s", host, firstLine(e.Message))
		if err := mail(ctx, a, subj, text+"\n\nTime: "+e.T.Format(time.RFC1123)); err != nil {
			errs = append(errs, fmt.Errorf("email: %w", err))
		}
	}
	if tried, failed := notifyChats(ctx, a, host, text, e); tried {
		sent = true
		errs = append(errs, failed...)
	}
	if !sent {
		return nil
	}
	return errors.Join(errs...)
}

var hostnameOf = func() (string, error) { return "", errors.New("unset") }

// SetHostname lets main supply the host's name (the container's own is meaningless).
func SetHostname(fn func() string) {
	hostnameOf = func() (string, error) {
		if n := fn(); n != "" {
			return n, nil
		}
		return "", errors.New("unknown")
	}
}

func firstLine(s string) string {
	s, _, _ = strings.Cut(s, "\n")
	return s
}

func webhook(ctx context.Context, url, text string, e Event) error {
	// "text" suits Slack/Mattermost, "content" suits Discord; others can read the rest.
	body, _ := json.Marshal(map[string]any{"text": text, "content": text, "key": e.Key, "state": e.State,
		"message": e.Message, "time": e.T})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return err
	}
	resp.Body.Close()
	if resp.StatusCode >= 300 {
		return fmt.Errorf("HTTP %d", resp.StatusCode)
	}
	return nil
}

func clean(s string) string { return strings.NewReplacer("\r", "", "\n", "").Replace(s) }

func mail(ctx context.Context, a store.AlertSettings, subject, body string) error {
	from := clean(a.SMTPFrom)
	if from == "" {
		from = clean(a.SMTPUser)
	}
	var to []string
	for _, t := range strings.Split(a.SMTPTo, ",") {
		if t = clean(strings.TrimSpace(t)); t != "" {
			to = append(to, t)
		}
	}
	msg := "From: " + from + "\r\nTo: " + strings.Join(to, ", ") + "\r\nSubject: " + clean(subject) +
		"\r\nDate: " + time.Now().Format(time.RFC1123Z) +
		"\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n" +
		strings.ReplaceAll(body, "\n", "\r\n")
	port := a.SMTPPort
	if port == 0 {
		port = 587
	}
	addr := net.JoinHostPort(a.SMTPHost, strconv.Itoa(port))
	var auth smtp.Auth
	if a.SMTPUser != "" {
		auth = smtp.PlainAuth("", a.SMTPUser, a.SMTPPass, a.SMTPHost)
	}
	d := &net.Dialer{Timeout: 15 * time.Second}
	tlsCfg := &tls.Config{ServerName: a.SMTPHost}
	var conn net.Conn
	var err error
	if port == 465 {
		conn, err = (&tls.Dialer{NetDialer: d, Config: tlsCfg}).DialContext(ctx, "tcp", addr)
	} else {
		conn, err = d.DialContext(ctx, "tcp", addr)
	}
	if err != nil {
		return err
	}
	deadline := time.Now().Add(30 * time.Second)
	if dl, ok := ctx.Deadline(); ok && dl.Before(deadline) {
		deadline = dl
	}
	_ = conn.SetDeadline(deadline)
	c, err := smtp.NewClient(conn, a.SMTPHost)
	if err != nil {
		conn.Close()
		return err
	}
	defer c.Close()
	if port != 465 {
		if ok, _ := c.Extension("STARTTLS"); ok {
			if err := c.StartTLS(tlsCfg); err != nil {
				return err
			}
		}
	}
	if auth != nil {
		if err := c.Auth(auth); err != nil {
			return err
		}
	}
	if err := c.Mail(from); err != nil {
		return err
	}
	for _, t := range to {
		if err := c.Rcpt(t); err != nil {
			return err
		}
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write([]byte(msg)); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}
