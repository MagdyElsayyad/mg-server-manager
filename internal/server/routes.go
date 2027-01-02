package server

import "net/http"

func (s *Server) routes(m *http.ServeMux) {
	// sign-in
	m.HandleFunc("GET /api/session", s.getSession)
	m.HandleFunc("POST /api/login", s.postLogin)
	m.HandleFunc("POST /api/logout", s.postLogout)

	// servers: the core's own ("local") and its agents
	m.HandleFunc("GET /api/servers", s.authed(s.getServers))
	m.HandleFunc("POST /api/servers", s.authed(s.postServer))
	m.HandleFunc("PUT /api/servers/{id}", s.authed(s.putServer))
	m.HandleFunc("GET /api/servers/{id}/token", s.authed(s.getServerToken))
	m.HandleFunc("POST /api/servers/{id}/token", s.authed(s.postServerToken))
	m.HandleFunc("DELETE /api/servers/{id}", s.authed(s.deleteServer))

	// everything about one server: /api/s/{id}/overview, /api/s/{id}/containers, ...
	for _, method := range []string{"GET", "POST", "PUT", "DELETE"} {
		m.HandleFunc(method+" /api/s/{sid}/{rest...}", s.authed(s.nodeAPI))
	}

	// apps deployed from git, and the webhook their git host calls
	m.HandleFunc("GET /api/apps", s.authed(s.getApps))
	m.HandleFunc("POST /api/apps", s.authed(s.postApp))
	m.HandleFunc("GET /api/apps/{id}", s.authed(s.getApp))
	m.HandleFunc("GET /api/apps/{id}/commits", s.authed(s.getAppCommits))
	m.HandleFunc("PUT /api/apps/{id}", s.authed(s.putApp))
	m.HandleFunc("DELETE /api/apps/{id}", s.authed(s.deleteApp))
	m.HandleFunc("POST /api/apps/{id}/key", s.authed(s.postAppKey))
	m.HandleFunc("POST /api/apps/{id}/secret", s.authed(s.postAppSecret))
	m.HandleFunc("POST /api/apps/{id}/auto", s.authed(s.postAppAuto))
	m.HandleFunc("POST /api/apps/{id}/check", s.authed(s.postAppCheck))
	m.HandleFunc("POST /api/apps/{id}/deploy", s.authed(s.postAppDeploy))
	m.HandleFunc("POST /api/apps/{id}/cancel", s.authed(s.postAppCancel))
	m.HandleFunc("POST /api/apps/{id}/targets", s.authed(s.postAppTarget))
	m.HandleFunc("PUT /api/apps/{id}/targets/{target}", s.authed(s.putAppTarget))
	m.HandleFunc("DELETE /api/apps/{id}/targets/{target}", s.authed(s.deleteAppTarget))
	m.HandleFunc("POST /hooks/{id}", s.postHook)
	// uptime checks of domains and other addresses
	m.HandleFunc("GET /api/uptime", s.authed(s.getUptime))
	m.HandleFunc("GET /api/uptime/names", s.authed(s.getUptimeNames))
	m.HandleFunc("POST /api/uptime/watch", s.authed(s.postUptimeWatch))
	m.HandleFunc("POST /api/uptime/checks", s.authed(s.postUptimeCheck))
	m.HandleFunc("PUT /api/uptime/checks/{id}", s.authed(s.putUptimeCheck))
	m.HandleFunc("DELETE /api/uptime/checks/{id}", s.authed(s.deleteUptimeCheck))

	// the gate itself
	m.HandleFunc("GET /api/telegram-bot", s.authed(s.getTelegramBot))
	m.HandleFunc("PUT /api/telegram-bot", s.authed(s.putTelegramBot))
	m.HandleFunc("DELETE /api/telegram-bot", s.authed(s.deleteTelegramBot))
	m.HandleFunc("GET /api/security", s.authed(s.getSecurity))
	m.HandleFunc("PUT /api/security/allowlist", s.authed(s.putAllowlist))
	m.HandleFunc("PUT /api/security/cloudflare", s.authed(s.putCloudflare))
	m.HandleFunc("POST /api/2fa/setup", s.authed(s.postTwoFactorSetup))
	m.HandleFunc("POST /api/2fa/enable", s.authed(s.postTwoFactorEnable))
	m.HandleFunc("POST /api/2fa/recovery-codes", s.authed(s.postTwoFactorCodes))
	m.HandleFunc("POST /api/2fa/disable", s.authed(s.postTwoFactorDisable))
	m.HandleFunc("POST /api/backup", s.authed(s.postBackup))
	m.HandleFunc("POST /api/restore", s.authed(s.postRestore))
	m.HandleFunc("GET /api/activity", s.authed(s.getActivity))
}
