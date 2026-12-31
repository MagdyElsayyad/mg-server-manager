// Command agent is mg-server-gate-agent: it lets an MG Server Gate core control this
// server (metrics, Docker, nginx domains, alerts). It has no UI and no sign-in: only
// the core, from the addresses in GATE_AGENT_ALLOW and holding the certificate named
// in GATE_AGENT_TOKEN, can talk to it. With GATE_AGENT_CONNECT it opens no port and
// connects to the core instead, for a server the core cannot reach.
package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"servergate/internal/agent"
	"servergate/internal/alerts"
	"servergate/internal/certs"
	"servergate/internal/compose"
	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/link"
	"servergate/internal/metrics"
	"servergate/internal/nginx"
	"servergate/internal/node"
	"servergate/internal/pm2"
	"servergate/internal/selfupdate"
	"servergate/internal/store"
)

var version = "dev"

func main() {
	log.SetFlags(log.LstdFlags)
	if len(os.Args) > 1 {
		os.Exit(subcommand(os.Args[1], os.Args[2:]))
	}
	if err := run(); err != nil {
		log.Fatal(err)
	}
}

func run() error {
	cfg, err := config.LoadAgent()
	if err != nil {
		return err
	}
	tok, err := link.ParseToken(cfg.AgentToken)
	if err != nil {
		return fmt.Errorf("GATE_AGENT_TOKEN: %w", err)
	}
	allow := &agent.Allowlist{} // stays empty when this agent connects to the core
	if cfg.AgentConnect == "" {
		if allow, err = agent.NewAllowlist(cfg.AgentAllow); err != nil {
			return fmt.Errorf("GATE_AGENT_ALLOW: %w", err)
		}
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.json"))
	if err != nil {
		return err
	}
	_ = node.FixInterrupted(st)

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	dc := docker.New(cfg.DockerSocket)
	ng := nginx.New(cfg, dc)
	col := metrics.NewCollector(metrics.NewHostReader(cfg.HostProc, cfg.HostRoot), dc, cfg.SampleInterval,
		filepath.Join(cfg.DataDir, "metrics.json.gz"))
	al := alerts.New(st, col)
	al.Start(ctx, filepath.Join(cfg.DataDir, "alerts.json"))
	alerts.SetHostname(func() string { return col.Latest().Hostname })
	col.OnSample = al.Evaluate
	al.WatchCrashes(dc)
	apply := func(ctx context.Context) error { return ng.Apply(ctx, st.Snapshot().Domains) }
	cm := certs.New(cfg, st, apply, ng.CertPaths)
	nd := node.New(ctx, node.Deps{Config: cfg, Store: st, Docker: dc, Nginx: ng, Metrics: col, Certs: cm,
		Alerts: al, Version: version})

	as := &agent.Server{Token: tok, Allow: allow, Node: nd.Handler(), Version: version,
		Hostname: func() string { return col.Latest().Hostname }}
	if err := as.LoadCert(st); err != nil {
		return err
	}
	log.Printf("agent: certificate %s, accepts the core certificate %s", short(as.FP()), short(tok.CoreFP))

	if v, err := dc.Version(ctx); err != nil {
		log.Printf("docker: cannot reach %s: %v", cfg.DockerSocket, err)
	} else {
		log.Printf("docker: engine %s (API %s)", v.Version, v.APIVersion)
	}

	allow.Refresh(ctx)
	go allow.Run(ctx, 5*time.Minute)
	go col.Run(ctx)
	go cm.RenewLoop(ctx)
	go node.InitNginx(ctx, ng, apply)

	// Internal port, on the Docker network only (never published): health checks and
	// Let's Encrypt challenges that this server's nginx passes on.
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) { io.WriteString(w, "ok") })
	mux.HandleFunc("GET /.well-known/acme-challenge/{token}", cm.HandleChallenge)
	hs := &http.Server{Addr: cfg.Listen, Handler: mux, ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, MaxHeaderBytes: 16 << 10}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	errc := make(chan error, 2)
	go func() {
		if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errc <- err
		}
	}()
	go func() {
		serve := func() error { return as.ListenAndServe(ctx, cfg.AgentListen) }
		if cfg.AgentConnect != "" {
			serve = func() error { return as.ConnectAndServe(ctx, cfg.AgentConnect) }
		}
		if err := serve(); err != nil {
			errc <- err
		}
	}()
	log.Printf("mg-server-gate-agent %s: internal port %s (nginx container %q)", version, cfg.Listen, cfg.NginxContainer)
	select {
	case err := <-errc:
		stop()
		return err
	case <-ctx.Done():
	}
	time.Sleep(200 * time.Millisecond) // let the collector save its history
	return nil
}

func short(fp string) string {
	if len(fp) > 16 {
		return fp[:16] + "…"
	}
	return fp
}

func subcommand(cmd string, args []string) int {
	switch cmd {
	case "healthcheck":
		port := healthPort(os.Getenv("GATE_LISTEN"))
		c := &http.Client{Timeout: 3 * time.Second}
		resp, err := c.Get("http://127.0.0.1:" + port + "/healthz")
		if err != nil {
			return 1
		}
		resp.Body.Close()
		if resp.StatusCode != 200 {
			return 1
		}
		return 0
	case "setup":
		return setup(args)
	case nginx.ConfHelperCommand:
		return nginx.RunConfHelper()
	case compose.HelperCommand:
		return compose.RunHelper(args)
	case selfupdate.HelperCommand:
		return selfupdate.Run(args)
	case pm2.HelperCommand:
		return pm2.Run(args)
	case "version":
		fmt.Println(version)
		return 0
	}
	fmt.Fprintf(os.Stderr, "unknown command %q (try: setup, healthcheck, version)\n", cmd)
	return 2
}

func healthPort(listen string) string {
	if _, port, err := net.SplitHostPort(listen); err == nil && port != "" {
		return port
	}
	return "7070"
}
