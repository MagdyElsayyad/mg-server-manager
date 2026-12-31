package node

import (
	"context"
	"errors"
	"log"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/httpx"
	"servergate/internal/metrics"
	"servergate/internal/nginx"
	"servergate/internal/store"
)

func (s *Node) getOverview(w http.ResponseWriter, r *http.Request) {
	list, _, listErr := s.col.Containers()
	var total, running, stopped, unhealthy int
	for _, c := range list {
		if c.ShortLived() {
			continue // deploy runners, shown under Apps, and other jobs of the gate
		}
		total++
		switch {
		case c.State == "running" && strings.Contains(c.Status, "(unhealthy)"):
			unhealthy++
			running++
		case c.State == "running":
			running++
		default:
			stopped++
		}
	}
	snap := s.st.Snapshot()
	var enabled, https, certIssues int
	for _, d := range snap.Domains {
		if d.Enabled {
			enabled++
		}
		if d.HTTPS {
			https++
			if d.Enabled && (d.Cert.State == "error" ||
				(!d.Cert.NotAfter.IsZero() && time.Until(d.Cert.NotAfter) < 14*24*time.Hour)) {
				certIssues++
			}
		}
	}
	ctrErr := ""
	if listErr != nil {
		ctrErr = listErr.Error()
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"host": s.col.Latest(),
		"gate": map[string]any{"version": s.version, "rss": metrics.SelfRSS(), "uptime": time.Since(s.started).Seconds(),
			"goroutines": runtime.NumGoroutine(), "nginx": s.cfg.NginxContainer},
		"containers": map[string]any{"total": total, "running": running, "stopped": stopped, "unhealthy": unhealthy, "error": ctrErr},
		"domains":    map[string]any{"total": len(snap.Domains), "enabled": enabled, "https": https, "certIssues": certIssues},
		"alerts":     s.al.Firing(),
	})
}

func (s *Node) getHostMetrics(w http.ResponseWriter, r *http.Request) {
	d := parseRange(r, time.Hour, 7*24*time.Hour)
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"fields": metrics.HostFields, "points": nonNil(s.col.HostHistory(d))})
}

// getPeaks lists the highest CPU, memory and network moments in the range, each
// with the processes (or, for network, containers) using the most at that time.
func (s *Node) getPeaks(w http.ResponseWriter, r *http.Request) {
	d := parseRange(r, 24*time.Hour, 7*24*time.Hour)
	n := 5
	if v, err := strconv.Atoi(r.URL.Query().Get("n")); err == nil {
		n = clamp(v, 1, 20)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"range": d.Seconds(), "peaks": s.col.PeakList(d, n)})
}

// deletePeaks clears the recorded peaks; recording starts again with the next sample.
func (s *Node) deletePeaks(w http.ResponseWriter, r *http.Request) {
	s.col.ClearPeaks()
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// ---- nginx ------------------------------------------------------------------

func (s *Node) getNginxStatus(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	httpx.WriteJSON(w, http.StatusOK, s.ng.Status(ctx))
}

func (s *Node) postNginxTest(w http.ResponseWriter, r *http.Request) {
	ok, out, err := s.ng.Test(r.Context())
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": ok, "output": out})
}

func (s *Node) postNginxReload(w http.ResponseWriter, r *http.Request) {
	// Re-rendering first also repairs gate files someone edited or deleted by hand.
	if err := s.applyNginx(r.Context()); err != nil {
		httpx.WriteFail(w, err)
		return
	}
	// Another try at a bundled nginx.conf that could not be updated; the page shows why.
	if err := s.ng.UpdateConf(r.Context()); err != nil {
		log.Printf("nginx: %v", err)
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Node) getNginxConfig(w http.ResponseWriter, r *http.Request) {
	out, err := s.ng.Dump(r.Context())
	if err != nil && out == "" {
		httpx.WriteFail(w, err)
		return
	}
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	_, _ = w.Write([]byte(out))
}

// getNginxSites lists the websites in nginx's own configs, which the gate only shows.
func (s *Node) getNginxSites(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 20*time.Second)
	defer cancel()
	sites, err := s.ng.Sites(ctx)
	if err != nil {
		httpx.WriteFail(w, err)
		return
	}
	if sites == nil {
		sites = []nginx.Site{}
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"sites": sites})
}

func (s *Node) getNginxLogs(w http.ResponseWriter, r *http.Request) {
	s.streamLogs(w, r, s.cfg.NginxContainer)
}

// ---- alerts -----------------------------------------------------------------

type alertView struct {
	store.AlertSettings
	SMTPPass    string `json:"smtpPass"`
	SMTPHasPass bool   `json:"smtpHasPass"`

	// Likewise the tokens of Telegram and ntfy: never sent, only whether there is one.
	TelegramToken    string `json:"telegramToken"`
	TelegramHasToken bool   `json:"telegramHasToken"`
	NtfyToken        string `json:"ntfyToken"`
	NtfyHasToken     bool   `json:"ntfyHasToken"`
}

func (s *Node) getAlerts(w http.ResponseWriter, r *http.Request) {
	a := s.st.Snapshot().Alerts
	httpx.WriteJSON(w, http.StatusOK, map[string]any{
		"settings": viewAlerts(a), // no password or token leaves the server
		"firing":   s.al.Firing(),
		"events":   s.al.Events(), "eventsKept": alerts.MaxEvents, // also after a restart
	})
}

func (s *Node) putAlertSettings(w http.ResponseWriter, r *http.Request) {
	var in struct {
		store.AlertSettings
		NtfyForget bool `json:"ntfyForget"` // drop the saved ntfy token
	}
	if err := httpx.ReadJSON(r, &in); err != nil {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	for _, v := range []float64{in.CPUPct, in.MemPct, in.DiskPct} {
		if v < 0 || v > 100 {
			httpx.WriteErr(w, http.StatusBadRequest, "thresholds are percentages (0 turns one off)")
			return
		}
	}
	in.ForMinutes = clamp(in.ForMinutes, 1, 60)
	in.CooldownMin = clamp(in.CooldownMin, 0, 24*60)
	in.CertDays = clamp(in.CertDays, 0, 60)
	if in.WebhookURL != "" && !strings.HasPrefix(in.WebhookURL, "https://") && !strings.HasPrefix(in.WebhookURL, "http://") {
		httpx.WriteErr(w, http.StatusBadRequest, "webhook URL must start with https://")
		return
	}
	err := s.st.Update(func(st *store.State) error {
		if in.SMTPPass == "" { // empty means keep the stored password
			// but only for the server it was entered for
			switch {
			case strings.EqualFold(in.SMTPHost, st.Alerts.SMTPHost):
				in.SMTPPass = st.Alerts.SMTPPass
			case in.SMTPHost != "" && in.SMTPUser != "" && st.Alerts.SMTPPass != "":
				return errSMTPPassword
			}
		}
		if in.SMTPHost == "" {
			in.SMTPPass = ""
		}
		if err := keepTokens(&in.AlertSettings, st.Alerts, in.NtfyForget); err != nil {
			return err
		}
		st.Alerts = in.AlertSettings
		return nil
	})
	var ce channelError
	if errors.Is(err, errSMTPPassword) || errors.As(err, &ce) {
		httpx.WriteErr(w, http.StatusBadRequest, err.Error())
		return
	}
	if err != nil {
		httpx.WriteErr(w, http.StatusInternalServerError, err.Error())
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true,
		"telegramHasToken": in.TelegramToken != "", "ntfyHasToken": in.NtfyToken != ""})
}

var errSMTPPassword = errors.New("the SMTP server changed: enter its password")

func clamp(v, lo, hi int) int { return max(lo, min(hi, v)) }

func (s *Node) postAlertTest(w http.ResponseWriter, r *http.Request) {
	a := s.st.Snapshot().Alerts
	channels := alerts.Channels(a)
	if len(channels) == 0 {
		httpx.WriteErr(w, http.StatusBadRequest, "save a webhook URL, Telegram, ntfy or email settings first")
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), time.Minute)
	defer cancel()
	err := alerts.Notify(ctx, a, alerts.Event{T: time.Now(), Key: "test", State: "firing",
		Message: "Test alert sent by " + user(r) + " from MG Server Gate."})
	if err != nil {
		// The error has a line for each channel that failed, with its name.
		httpx.WriteErr(w, http.StatusBadGateway, strings.ReplaceAll(err.Error(), "\n", "; "))
		return
	}
	httpx.WriteJSON(w, http.StatusOK, map[string]any{"ok": true, "channels": channels})
}
