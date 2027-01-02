// Command gate is MG Server Gate, the core: a small server panel: host and container monitoring, Docker
// control, and nginx domains with automatic Let's Encrypt certificates.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/auth"
	"servergate/internal/certs"
	"servergate/internal/cloudflare"
	"servergate/internal/compose"
	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/fleet"
	"servergate/internal/metrics"
	"servergate/internal/nginx"
	"servergate/internal/node"
	"servergate/internal/pm2"
	"servergate/internal/selfupdate"
	"servergate/internal/server"
	"servergate/internal/store"
	"servergate/web"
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
	cfg, err := config.Load()
	if err != nil {
		return err
	}
	st, err := store.Open(filepath.Join(cfg.DataDir, "state.json"))
	if err != nil {
		return err
	}
	if err := syncAdmin(st, cfg.AdminUser, cfg.AdminPassword); err != nil {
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
	fl, err := fleet.New(st, version)
	if err != nil {
		return err
	}
	if cfg.LinkListen != "" {
		if err := fl.ListenLink(ctx, cfg.LinkListen); err != nil {
			return err
		}
	}
	server.AgentImage = agentImage
	srv := server.New(ctx, server.Deps{Config: cfg, Store: st, Node: nd.Handler(), Fleet: fl,
		ACME: cm.HandleChallenge, Static: web.FS(), Version: version})

	if v, err := dc.Version(ctx); err != nil {
		log.Printf("docker: cannot reach %s: %v", cfg.DockerSocket, err)
	} else {
		log.Printf("docker: engine %s (API %s)", v.Version, v.APIVersion)
	}

	go col.Run(ctx)
	go cm.RenewLoop(ctx)
	go node.InitNginx(ctx, ng, apply)
	go trackProxies(ctx, ng, srv)
	srv.SetCloudflare(cloudflare.Builtin())
	go trackCloudflare(ctx, srv)
	go fl.Run(ctx, 15*time.Second)
	srv.StartUptime(ctx)
	srv.StartTelegramBot(ctx)

	hs := &http.Server{Addr: cfg.Listen, Handler: srv.Handler(), ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout: 30 * time.Second, IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	log.Printf("mg-server-gate %s listening on %s (nginx container %q)", version, cfg.Listen, cfg.NginxContainer)
	if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	time.Sleep(200 * time.Millisecond) // let the collector save its history
	return nil
}

// trackProxies keeps the gate trusting X-Forwarded-For from its nginx, whose addresses
// change when it is recreated or joins another network. While nginx is down the last
// addresses stay, so a restart never makes every visitor look like nginx.
func trackProxies(ctx context.Context, ng *nginx.Manager, srv *server.Server) {
	var last string
	for {
		if addrs, err := ng.ProxyAddrs(ctx); err == nil {
			if s := fmt.Sprint(addrs); s != last {
				log.Printf("nginx: trusting X-Forwarded-For from %s", s)
				last = s
			}
			srv.SetProxies(addrs)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(15 * time.Second):
		}
	}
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
	case "reset-2fa":
		return reset2FA()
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

// syncAdmin makes the admin account match GATE_ADMIN_USER and GATE_ADMIN_PASSWORD
// from .env. To change the password, edit .env and restart the gate. Two-factor sign-in
// survives that: losing it silently would weaken the gate. Another user name is a new
// account, which starts without it.
func syncAdmin(st *store.Store, name, pass string) error {
	if done, err := st.HonourTOTPReset(); err != nil {
		log.Printf("auth: two-factor reset: %v", err)
	} else if done {
		log.Printf("auth: two-factor sign-in turned off by the reset-2fa command")
	}
	snap := st.Snapshot()
	if u := snap.User(name); u != nil && len(snap.Users) == 1 && auth.CheckPassword(u.PassHash, pass) {
		return nil
	}
	hash, err := auth.HashPassword(pass)
	if err != nil {
		return err
	}
	err = st.Update(func(s *store.State) error {
		next := store.User{Name: name, Created: time.Now()}
		if u := s.User(name); u != nil {
			next = *u
		}
		next.PassHash = hash
		s.Users = []store.User{next}
		return nil
	})
	if err == nil {
		log.Printf("auth: admin %q set from .env", name)
	}
	return err
}

// trackCloudflare refreshes Cloudflare's edge ranges once a day while they are trusted,
// and an hour after a failed try; until a fetch succeeds the gate uses the list built
// into it. While trust is off nothing is fetched.
func trackCloudflare(ctx context.Context, srv *server.Server) {
	last := fmt.Sprint(cloudflare.Builtin())
	var next time.Time
	for {
		if srv.CloudflareOn() && time.Now().After(next) {
			next = time.Now().Add(24 * time.Hour)
			if list, err := cloudflare.Fetch(ctx, nil); err != nil {
				log.Printf("cloudflare: keeping the current ranges: %v", err)
				next = time.Now().Add(time.Hour)
			} else {
				if s := fmt.Sprint(list); s != last {
					log.Printf("cloudflare: trusting X-Forwarded-For from %d ranges: %s", len(list), s)
					last = s
				}
				srv.SetCloudflare(list)
			}
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(time.Minute):
		}
	}
}
