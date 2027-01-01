// Package node is the API for one server: monitoring, Docker, nginx domains and
// alerts. The core serves it in process for its own server and proxies it to agents.
package node

import (
	"context"
	"log"
	"net/http"
	"os"
	"time"

	"servergate/internal/alerts"
	"servergate/internal/certs"
	"servergate/internal/config"
	"servergate/internal/dbbackup"
	"servergate/internal/deploy"
	"servergate/internal/docker"
	"servergate/internal/metrics"
	"servergate/internal/nginx"
	"servergate/internal/store"
)

// UserHeader carries the signed-in user's name from the core to a node.
const UserHeader = "X-Gate-User"

type Node struct {
	cfg     *config.Config
	st      *store.Store
	dc      *docker.Client
	imgs    imgCheck
	ng      *nginx.Manager
	comp    composeState
	col     *metrics.Collector
	certs   *certs.Manager
	al      *alerts.Manager
	bg      context.Context
	started time.Time
	selfID  string
	version string
	upd     updater
	runs    *deploy.Runner
	dbs     *dbbackup.Manager
	pm2     pm2State
}

type Deps struct {
	Config  *config.Config
	Store   *store.Store
	Docker  *docker.Client
	Nginx   *nginx.Manager
	Metrics *metrics.Collector
	Certs   *certs.Manager
	Alerts  *alerts.Manager
	Version string
}

func New(ctx context.Context, d Deps) *Node {
	n := &Node{cfg: d.Config, st: d.Store, dc: d.Docker, ng: d.Nginx, col: d.Metrics, certs: d.Certs,
		al: d.Alerts, bg: ctx, started: time.Now(), version: d.Version}
	n.selfID, _ = os.Hostname()
	n.runs = deploy.NewRunner(d.Docker, d.Config.RunnerImage, n.hostSocket)
	if n.col != nil {
		// Before the caller starts the collector, so it is never read while being set.
		n.col.PeaksPaused = n.runs.PeaksPaused
		n.col.ServicesShown = func() []string { return n.st.Snapshot().Services }
	}
	go n.collectUpdate()
	go n.runs.Run(ctx)
	n.startDBBackups(ctx)
	return n
}

// Handler serves the node API. Paths have no prefix: GET /overview, GET /containers, ...
// Callers authenticate the request before it gets here.
func (s *Node) Handler() http.Handler {
	m := http.NewServeMux()
	// monitoring
	m.HandleFunc("GET /overview", s.getOverview)
	m.HandleFunc("GET /metrics/host", s.getHostMetrics)
	m.HandleFunc("GET /metrics/memory", s.getMemory)
	m.HandleFunc("GET /metrics/container/{name}", s.getContainerMetrics)
	m.HandleFunc("GET /metrics/container/{name}/peaks", s.getContainerPeaks)
	m.HandleFunc("DELETE /metrics/container/{name}/peaks", s.deleteContainerPeaks)
	m.HandleFunc("DELETE /metrics/containers/peaks", s.deleteAllContainerPeaks)
	m.HandleFunc("GET /metrics/peaks", s.getPeaks)
	m.HandleFunc("DELETE /metrics/peaks", s.deletePeaks)

	// docker
	m.HandleFunc("GET /containers", s.getContainers)
	m.HandleFunc("GET /containers/{id}", s.getContainer)
	m.HandleFunc("POST /containers/{id}/{action}", s.postContainerAction)
	m.HandleFunc("POST /containers/{id}/memory-limit", s.postMemoryLimit)
	m.HandleFunc("DELETE /containers/{id}", s.deleteContainer)
	m.HandleFunc("GET /containers/{id}/logs", s.getLogs)
	m.HandleFunc("GET /compose/{project}", s.composeRoute(s.getCompose))
	m.HandleFunc("PUT /compose/{project}", s.composeRoute(s.putCompose))
	m.HandleFunc("POST /compose/{project}/up", s.composeRoute(s.postComposeUp))
	m.HandleFunc("GET /compose/jobs/{id}", s.composeRoute(s.getComposeJob))
	m.HandleFunc("GET /docker/df", s.getDiskUsage)
	m.HandleFunc("POST /docker/prune", s.postPrune)
	m.HandleFunc("GET /docker/storage", s.getStorage)
	m.HandleFunc("POST /docker/cleanup", s.postCleanup)
	m.HandleFunc("GET /disk/folders", s.getFolders)
	m.HandleFunc("GET /targets", s.getTargets)
	m.HandleFunc("GET /images/updates", s.getImageUpdates)
	m.HandleFunc("POST /images/check", s.postImageCheck)

	// systemd services on the host, to look at only
	m.HandleFunc("GET /services", s.getServices)
	m.HandleFunc("PUT /services", s.putServices)

	// PM2 apps on the host
	m.HandleFunc("GET /pm2", s.getPM2)
	m.HandleFunc("POST /pm2/{daemon}/{id}/{action}", s.postPM2)

	// domains
	m.HandleFunc("GET /domains", s.getDomains)
	m.HandleFunc("POST /domains", s.postDomain)
	m.HandleFunc("PUT /domains/{id}", s.putDomain)
	m.HandleFunc("DELETE /domains/{id}", s.deleteDomain)
	m.HandleFunc("POST /domains/{id}/cert", s.postCert)
	m.HandleFunc("POST /domains/{id}/probe", s.postProbe)
	m.HandleFunc("POST /domains/conflicts", s.postConflicts)
	m.HandleFunc("GET /dns", s.getDNS)
	m.HandleFunc("PUT /dns", s.putDNS)
	m.HandleFunc("DELETE /dns", s.deleteDNS)

	// backup and restore of this server's own settings (see server.postBackup)
	m.HandleFunc("GET /backup", s.getBackup)
	m.HandleFunc("PUT /backup", s.putBackup)

	// nginx
	m.HandleFunc("GET /nginx/status", s.getNginxStatus)
	m.HandleFunc("POST /nginx/test", s.postNginxTest)
	m.HandleFunc("POST /nginx/reload", s.postNginxReload)
	m.HandleFunc("GET /nginx/config", s.getNginxConfig)
	m.HandleFunc("GET /nginx/logs", s.getNginxLogs)
	m.HandleFunc("GET /nginx/sites", s.getNginxSites)

	// database backups, see package dbbackup
	m.HandleFunc("GET /db-backups", s.getDBBackups)
	m.HandleFunc("PUT /db-backups/settings", s.putDBBackupSettings)
	m.HandleFunc("POST /db-backups/password", s.postDBBackupPassword)
	m.HandleFunc("GET /db-backups/job/logs", s.getDBBackupLogs)
	m.HandleFunc("GET /db-backups/databases/{name}", s.getDBBackup)
	m.HandleFunc("PUT /db-backups/databases/{name}", s.putDBBackup)
	m.HandleFunc("POST /db-backups/databases/{name}/{action}", s.postDBBackupRun)

	// alerts
	m.HandleFunc("GET /alerts", s.getAlerts)
	m.HandleFunc("PUT /alerts/settings", s.putAlertSettings)
	m.HandleFunc("POST /alerts/test", s.postAlertTest)

	// updating this node's own container
	m.HandleFunc("GET /update", s.getUpdate)
	m.HandleFunc("POST /update", s.postUpdate)

	// app deploys (started by the core, see package deploy)
	m.HandleFunc("POST /deploys", s.postDeploy)
	m.HandleFunc("GET /deploys", s.getDeploys)
	m.HandleFunc("DELETE /deploys", s.deleteDeploys)
	m.HandleFunc("GET /deploys/{id}", s.getDeploy)
	m.HandleFunc("GET /deploys/{id}/logs", s.getDeployLogs)
	m.HandleFunc("POST /deploys/{id}/cancel", s.postDeployCancel)
	return m
}

func user(r *http.Request) string {
	if u := r.Header.Get(UserHeader); u != "" {
		return u
	}
	return "an admin"
}

// FixInterrupted marks certificate requests cut off by a restart, which would
// otherwise stay "pending" forever.
func FixInterrupted(st *store.Store) error {
	return st.Update(func(s *store.State) error {
		for i := range s.Domains {
			if s.Domains[i].Cert.State == "pending" {
				s.Domains[i].Cert.State, s.Domains[i].Cert.Error = "error", "interrupted by a restart; will retry"
			}
		}
		return nil
	})
}

// nginxWatchInterval is how often InitNginx checks whether nginx was recreated.
const nginxWatchInterval = 15 * time.Second

// InitNginx waits for nginx, links it to the gate, and writes the current vhosts. It
// then keeps watching: when the nginx container is recreated (a new container ID),
// the networks the gate connected it to are gone, so it links and applies again.
func InitNginx(ctx context.Context, ng *nginx.Manager, apply func(context.Context) error) {
	linked := linkNginx(ctx, ng, apply)
	for linked != "" {
		select {
		case <-ctx.Done():
			return
		case <-time.After(nginxWatchInterval):
		}
		id, err := ng.ContainerID(ctx)
		if err != nil || id == linked {
			continue // missing or stopped: check again; a plain restart keeps its networks
		}
		log.Printf("nginx: container was recreated, linking it to the gate again")
		linked = linkNginx(ctx, ng, apply)
	}
}

// linkNginx retries until nginx is linked to the gate and the vhosts are applied, and
// returns the ID of the nginx container it linked ("" when ctx ends first).
func linkNginx(ctx context.Context, ng *nginx.Manager, apply func(context.Context) error) string {
	for delay := 2 * time.Second; ; delay = min(delay*2, time.Minute) {
		id, err := ng.Init(ctx)
		if err == nil {
			if err = apply(ctx); err == nil {
				log.Printf("nginx: ready, gate reachable at %s", ng.GateUpstream())
				if err := ng.UpdateConf(ctx); err != nil {
					log.Printf("nginx: %v", err) // the old file keeps working
				}
				return id
			}
		}
		log.Printf("nginx: %v (retrying in %s)", err, delay)
		select {
		case <-ctx.Done():
			return ""
		case <-time.After(delay):
		}
	}
}
