// Package nginx renders the gate's vhosts, checks them with `nginx -t` inside the
// nginx container and reloads it. Every change is rolled back if the test fails.
//
// The gate owns only the files named gate-*.conf in its vhost folder, which nginx
// includes. Hand-written configs elsewhere are never touched.
package nginx

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"

	"servergate/internal/cloudflare"
	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/store"
)

var errContainerNotFound = errors.New("container not found")

const marker = "# Managed by server-gate. Edits here are overwritten: change the domain in the gate instead."
const commonFile = "gate-00-common.conf"

type Manager struct {
	cfg      *config.Config
	dc       *docker.Client
	mu       sync.Mutex
	upMu     sync.RWMutex
	upstream string
	confErr  string // why the bundled nginx.conf could not be updated
}

func New(cfg *config.Config, dc *docker.Client) *Manager {
	return &Manager{cfg: cfg, dc: dc, upstream: cfg.GateUpstream}
}

// TestError carries nginx's own output when a config is rejected.
type TestError struct{ Output string }

func (e *TestError) Error() string { return "nginx rejected the configuration:\n" + e.Output }

func (m *Manager) GateUpstream() string {
	m.upMu.RLock()
	defer m.upMu.RUnlock()
	return m.upstream
}

// Init works out how nginx reaches the gate (for ACME challenges and the panel's own
// domain) and connects nginx to the gate's network when they share none. It returns
// the ID of the nginx container it linked: network links made here belong to that
// container and are lost when it is recreated.
func (m *Manager) Init(ctx context.Context) (string, error) {
	ng, err := m.nginx(ctx)
	if err != nil {
		return "", err
	}
	if m.cfg.GateUpstream != "" {
		return ng.ID, nil
	}
	host, _ := os.Hostname()
	self, err := m.dc.Inspect(ctx, host)
	if err != nil {
		return "", fmt.Errorf("find the gate's own container (hostname %q): %w; set GATE_UPSTREAM", host, err)
	}
	_, port, err := net.SplitHostPort(m.cfg.Listen)
	if err != nil {
		port = "7070"
	}
	addr, err := m.reach(ctx, ng, self)
	if err != nil {
		return "", err
	}
	m.upMu.Lock()
	m.upstream = net.JoinHostPort(addr, port)
	m.upMu.Unlock()
	return ng.ID, nil
}

// ContainerID returns the ID of the running nginx container, or an error when it is
// missing or stopped.
func (m *Manager) ContainerID(ctx context.Context) (string, error) {
	ng, err := m.nginx(ctx)
	if err != nil {
		return "", err
	}
	return ng.ID, nil
}

func (m *Manager) nginx(ctx context.Context) (*docker.ContainerJSON, error) {
	ng, err := m.dc.Inspect(ctx, m.cfg.NginxContainer)
	if err != nil {
		if docker.IsNotFound(err) {
			return nil, fmt.Errorf("nginx container %q not found (GATE_NGINX_CONTAINER)", m.cfg.NginxContainer)
		}
		return nil, err
	}
	if !ng.State.Running {
		return nil, fmt.Errorf("nginx container %q is %s", m.cfg.NginxContainer, ng.State.Status)
	}
	return ng, nil
}

// reach returns the name or IP nginx should use for target, connecting nginx to one
// of target's networks if they share none. User-defined networks are preferred over
// the default "bridge" network so nginx resolves containers by DNS name rather than a
// container IP that changes on recreate.
func (m *Manager) reach(ctx context.Context, ng, target *docker.ContainerJSON) (string, error) {
	if target.HostConfig.NetworkMode == "host" {
		if ng.HostConfig.NetworkMode == "host" {
			return "127.0.0.1", nil
		}
		gw := gateway(ng)
		if gw == "" {
			return "", fmt.Errorf("%s uses host networking and nginx has no gateway address", target.Name)
		}
		return gw, nil
	}
	var shared []string
	for name := range target.NetworkSettings.Networks {
		if _, ok := ng.NetworkSettings.Networks[name]; ok {
			shared = append(shared, name)
		}
	}
	if len(shared) > 0 {
		sort.Strings(shared)
		for _, name := range shared {
			if name != "bridge" {
				return target.Name, nil
			}
		}
		// Only the default bridge is shared, which has no DNS for container names.
		return target.NetworkSettings.Networks["bridge"].IPAddress, nil
	}
	names := make([]string, 0, len(target.NetworkSettings.Networks))
	for n := range target.NetworkSettings.Networks {
		if n != "none" && n != "host" {
			names = append(names, n)
		}
	}
	if len(names) == 0 {
		return "", fmt.Errorf("%s is not on any Docker network nginx can join", target.Name)
	}
	sort.Strings(names)
	netName := names[0]
	for _, n := range names {
		if n != "bridge" {
			netName = n
			break
		}
	}
	if err := m.dc.NetworkConnect(ctx, netName, ng.ID); err != nil {
		return "", fmt.Errorf("connect nginx to network %s: %w", netName, err)
	}
	if netName == "bridge" {
		return target.NetworkSettings.Networks[netName].IPAddress, nil
	}
	return target.Name, nil
}

// ProxyAddrs returns the addresses nginx's requests reach the gate from, which the
// gate trusts to set X-Forwarded-For.
func (m *Manager) ProxyAddrs(ctx context.Context) ([]netip.Addr, error) {
	ng, err := m.nginx(ctx)
	if err != nil {
		return nil, err
	}
	var self *docker.ContainerJSON
	if ng.HostConfig.NetworkMode == "host" {
		host, _ := os.Hostname()
		if self, err = m.dc.Inspect(ctx, host); err != nil {
			return nil, fmt.Errorf("find the gate's own container: %w", err)
		}
	}
	return proxyAddrs(ng, self), nil
}

// proxyAddrs is nginx's address on each of its Docker networks. An nginx with host
// networking reaches the gate from the gateway of the gate's network (self) instead;
// trusting that also trusts local users of the gate's published port, which only a
// host-networked nginx makes necessary.
func proxyAddrs(ng, self *docker.ContainerJSON) []netip.Addr {
	var out []netip.Addr
	add := func(s string) {
		if a, err := netip.ParseAddr(s); err == nil && a.Zone() == "" && !slices.Contains(out, a.Unmap()) {
			out = append(out, a.Unmap())
		}
	}
	if ng.HostConfig.NetworkMode == "host" {
		if self != nil {
			for _, ep := range self.NetworkSettings.Networks {
				add(ep.Gateway)
			}
		}
		return out
	}
	for _, ep := range ng.NetworkSettings.Networks {
		add(ep.IPAddress)
		add(ep.IPv6)
	}
	return out
}

func gateway(ng *docker.ContainerJSON) string {
	names := make([]string, 0, len(ng.NetworkSettings.Networks))
	for n := range ng.NetworkSettings.Networks {
		names = append(names, n)
	}
	sort.Strings(names)
	for _, n := range names {
		if gw := ng.NetworkSettings.Networks[n].Gateway; gw != "" {
			return gw
		}
	}
	return ""
}

func (m *Manager) upstreamFor(ctx context.Context, ng *docker.ContainerJSON, d store.Domain) (string, error) {
	scheme := "http"
	if d.TargetTLS {
		scheme = "https"
	}
	port := fmt.Sprint(d.TargetPort)
	switch d.TargetKind {
	case "container":
		t, err := m.dc.Inspect(ctx, d.TargetHost)
		if err != nil {
			if docker.IsNotFound(err) {
				return "", fmt.Errorf("container %q not found: %w", d.TargetHost, errContainerNotFound)
			}
			return "", err
		}
		host, err := m.reach(ctx, ng, t)
		if err != nil {
			return "", err
		}
		return scheme + "://" + net.JoinHostPort(host, port), nil
	case "host":
		if ng.HostConfig.NetworkMode == "host" {
			return scheme + "://" + net.JoinHostPort("127.0.0.1", port), nil
		}
		gw := gateway(ng)
		if gw == "" {
			return "", errors.New("nginx has no Docker gateway address to reach the host")
		}
		return scheme + "://" + net.JoinHostPort(gw, port), nil
	case "address":
		return scheme + "://" + net.JoinHostPort(d.TargetHost, port), nil
	}
	return "", fmt.Errorf("unknown target kind %q", d.TargetKind)
}

// CheckTarget verifies that nginx can reach d's target before saving a domain change.
func (m *Manager) CheckTarget(ctx context.Context, d store.Domain) error {
	if !d.Enabled {
		return nil
	}
	ng, err := m.nginx(ctx)
	if err != nil {
		return err
	}
	if _, err := m.upstreamFor(ctx, ng, d); err != nil {
		return fmt.Errorf("%s: %w", d.Primary(), err)
	}
	return nil
}

func (m *Manager) CertPaths(primary string) (fullchain, key string) {
	dir := filepath.Join(m.cfg.CertDir, safeName(primary))
	return filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
}

func (m *Manager) HasCert(primary string) bool {
	fc, k := m.CertPaths(primary)
	_, e1 := os.Stat(fc)
	_, e2 := os.Stat(k)
	return e1 == nil && e2 == nil
}

func fileName(primary string) string { return "gate-" + safeName(primary) + ".conf" }

// Apply writes vhosts for every enabled domain, tests, and reloads nginx. On a failed
// test the previous files are restored and nginx keeps running the old config.
func (m *Manager) Apply(ctx context.Context, domains []store.Domain) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	ng, err := m.nginx(ctx)
	if err != nil {
		return err
	}
	resolver := m.resolverDirective(ng)
	version := m.version(ctx)
	files := map[string]string{commonFile: common()}
	for _, d := range domains {
		if !d.Enabled {
			continue
		}
		up, err := m.upstreamFor(ctx, ng, d)
		if err != nil {
			if d.TargetKind == "container" && errors.Is(err, errContainerNotFound) {
				// Keep rendering the vhost with dynamic resolution so a single removed
				// container never blocks other domains or certificate renewals.
				log.Printf("nginx: %s: container %q not found; keeping vhost so other domains still apply", d.Primary(), d.TargetHost)
				scheme := "http"
				if d.TargetTLS {
					scheme = "https"
				}
				up = scheme + "://" + net.JoinHostPort(d.TargetHost, fmt.Sprint(d.TargetPort))
			} else {
				return fmt.Errorf("%s: %w", d.Primary(), err)
			}
		}
		files[fileName(d.Primary())] = m.render(d, up, m.HasCert(d.Primary()), resolver, version)
	}
	if err := os.MkdirAll(m.cfg.VhostDir, 0o755); err != nil {
		return err
	}
	old, err := m.readOwn()
	if err != nil {
		return err
	}
	if err := m.writeOwn(files); err != nil {
		_ = m.writeOwn(old)
		return err
	}
	if err := m.test(ctx); err != nil {
		if rerr := m.writeOwn(old); rerr != nil {
			return fmt.Errorf("%w (and restoring the previous files failed: %v)", err, rerr)
		}
		return err
	}
	return m.reload(ctx)
}

func (m *Manager) readOwn() (map[string]string, error) {
	out := map[string]string{}
	ents, err := os.ReadDir(m.cfg.VhostDir)
	if err != nil {
		return nil, err
	}
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, "gate-") || !strings.HasSuffix(n, ".conf") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(m.cfg.VhostDir, n))
		if err != nil {
			return nil, err
		}
		out[n] = string(b)
	}
	return out, nil
}

// writeOwn makes the folder's gate-*.conf files exactly match files.
func (m *Manager) writeOwn(files map[string]string) error {
	cur, err := m.readOwn()
	if err != nil {
		return err
	}
	for n, body := range files {
		if cur[n] == body {
			continue
		}
		if err := store.WriteFileAtomic(filepath.Join(m.cfg.VhostDir, n), []byte(body), 0o644); err != nil {
			return err
		}
	}
	for n := range cur {
		if _, keep := files[n]; !keep {
			if err := os.Remove(filepath.Join(m.cfg.VhostDir, n)); err != nil && !os.IsNotExist(err) {
				return err
			}
		}
	}
	return nil
}

func (m *Manager) exec(ctx context.Context, cmd ...string) (string, int, error) {
	return m.dc.Exec(ctx, m.cfg.NginxContainer, cmd)
}

func (m *Manager) test(ctx context.Context) error {
	out, code, err := m.exec(ctx, "nginx", "-t")
	if err != nil {
		return err
	}
	if code != 0 {
		return &TestError{Output: strings.TrimSpace(out)}
	}
	return nil
}

func (m *Manager) reload(ctx context.Context) error {
	out, code, err := m.exec(ctx, "nginx", "-s", "reload")
	if err != nil {
		return err
	}
	if code != 0 {
		return fmt.Errorf("nginx reload failed: %s", strings.TrimSpace(out))
	}
	return nil
}

// version returns what `nginx -v` reports, such as "nginx/1.27.5", or "" when unknown.
func (m *Manager) version(ctx context.Context) string {
	out, code, err := m.exec(ctx, "nginx", "-v")
	if err != nil || code != 0 {
		return ""
	}
	return strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(out), "nginx version:"))
}

var versionRe = regexp.MustCompile(`/(\d+)\.(\d+)\.(\d+)`)

// atLeast reports whether version is nginx major.minor.patch or newer. An older nginx
// rejects the whole configuration over one directive it does not know, so an unknown
// version counts as older.
func atLeast(version string, major, minor, patch int) bool {
	v := versionRe.FindStringSubmatch(version)
	if v == nil {
		return false
	}
	var n [3]int
	for i := range n {
		n[i], _ = strconv.Atoi(v[i+1])
	}
	return slices.Compare(n[:], []int{major, minor, patch}) >= 0
}

// hasHTTP2Directive: `http2 on;` was added in 1.25.1.
func hasHTTP2Directive(version string) bool { return atLeast(version, 1, 25, 1) }

// hasUpstreamKeepaliveTimeout: keepalive_timeout inside upstream was added in 1.15.3.
func hasUpstreamKeepaliveTimeout(version string) bool { return atLeast(version, 1, 15, 3) }

// hasUpstreamResolve: `server name resolve;` and resolver inside upstream came to the
// open source nginx in 1.27.3.
func hasUpstreamResolve(version string) bool { return atLeast(version, 1, 27, 3) }

// Test runs `nginx -t` and returns its output either way.
func (m *Manager) Test(ctx context.Context) (bool, string, error) {
	out, code, err := m.exec(ctx, "nginx", "-t")
	if err != nil {
		return false, "", err
	}
	return code == 0, strings.TrimSpace(out), nil
}

func (m *Manager) Reload(ctx context.Context) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.test(ctx); err != nil {
		return err
	}
	return m.reload(ctx)
}

// Dump returns the full effective configuration (`nginx -T`).
func (m *Manager) Dump(ctx context.Context) (string, error) {
	out, code, err := m.exec(ctx, "nginx", "-T")
	if err != nil {
		return "", err
	}
	if code != 0 {
		return out, &TestError{Output: strings.TrimSpace(out)}
	}
	return out, nil
}

type Status struct {
	Container string `json:"container"`
	Running   bool   `json:"running"`
	State     string `json:"state"`
	Image     string `json:"image"`
	StartedAt string `json:"startedAt"`
	Version   string `json:"version"`
	Included  bool   `json:"included"` // nginx actually loads the gate's folder
	VhostDir  string `json:"vhostDir"`
	Upstream  string `json:"gateUpstream"`
	Error     string `json:"error,omitempty"`

	// For the setup steps the panel shows while nginx doesn't load the gate's folder:
	// the gate's own container, its vhost and certificate folders as the host sees
	// them ("" when unknown), and where nginx must see each one.
	Gate          string `json:"gate"`
	HostVhostDir  string `json:"hostVhostDir"`
	HostCertDir   string `json:"hostCertDir"`
	NginxVhostDir string `json:"nginxVhostDir"`
	NginxCertDir  string `json:"nginxCertDir"`
	// Where nginx came from, when Docker Compose started it, and the host file its
	// nginx.conf is mounted from (all "" when unknown).
	ComposeDir     string `json:"composeDir"`
	ComposeService string `json:"composeService"`
	HostConfFile   string `json:"hostConfFile"`
	// The bundled nginx.conf: current, outdated or edited ("" for the user's own nginx),
	// and why the last try to update it failed.
	ConfState string `json:"confState"`
	ConfError string `json:"confError"`
}

// nginxVhostDir is where nginx must see the gate's vhost folder: the include line
// and deploy/nginx.conf use this path.
const nginxVhostDir = "/etc/nginx/gate.d"

func (m *Manager) Status(ctx context.Context) Status {
	s := Status{Container: m.cfg.NginxContainer, VhostDir: m.cfg.VhostDir, Upstream: m.GateUpstream(),
		NginxVhostDir: nginxVhostDir, NginxCertDir: m.cfg.NginxCertDir}
	var self *docker.ContainerJSON
	if host, err := os.Hostname(); err == nil {
		if self, err = m.dc.Inspect(ctx, host); err == nil {
			s.Gate = strings.TrimPrefix(self.Name, "/")
			for _, mt := range self.Mounts {
				switch filepath.Clean(mt.Destination) {
				case filepath.Clean(m.cfg.VhostDir):
					s.HostVhostDir = mt.Source
				case filepath.Clean(m.cfg.CertDir):
					s.HostCertDir = mt.Source
				}
			}
		}
	}
	ng, err := m.dc.Inspect(ctx, m.cfg.NginxContainer)
	if err != nil {
		s.Error = err.Error()
		return s
	}
	s.Running, s.State, s.Image, s.StartedAt = ng.State.Running, ng.State.Status, ng.Config.Image, ng.State.StartedAt
	s.ComposeDir = ng.Config.Labels["com.docker.compose.project.working_dir"]
	s.ComposeService = ng.Config.Labels["com.docker.compose.service"]
	for _, mt := range ng.Mounts {
		switch filepath.Clean(mt.Destination) {
		case "/etc/nginx/nginx.conf":
			s.HostConfFile = mt.Source
		case "/etc/nginx":
			if s.HostConfFile == "" {
				s.HostConfFile = filepath.Join(mt.Source, "nginx.conf")
			}
		}
	}
	if !s.Running {
		return s
	}
	s.Version = m.version(ctx)
	if self != nil && m.bundledConf(ng, self) != "" {
		if b, err := m.readConf(ctx); err == nil {
			s.ConfState = confState(b)
		}
		m.upMu.RLock()
		s.ConfError = m.confErr
		m.upMu.RUnlock()
	}
	if dump, err := m.Dump(ctx); err == nil {
		s.Included = strings.Contains(dump, commonFile)
	} else {
		s.Error = err.Error()
	}
	return s
}

// Conflicts lists names already served by nginx configs the gate does not own.
func (m *Manager) Conflicts(ctx context.Context, names []string) ([]string, error) {
	dump, err := m.Dump(ctx)
	if err != nil {
		return nil, err
	}
	want := map[string]bool{}
	for _, n := range names {
		want[strings.ToLower(n)] = true
	}
	var out []string
	seen := map[string]bool{}
	file := ""
	for _, line := range strings.Split(dump, "\n") {
		t := strings.TrimSpace(line)
		if f, ok := strings.CutPrefix(t, "# configuration file "); ok {
			file = strings.TrimSuffix(f, ":")
			continue
		}
		if strings.HasPrefix(filepath.Base(file), "gate-") {
			continue
		}
		rest, ok := strings.CutPrefix(t, "server_name")
		if !ok || (rest != "" && rest[0] != ' ' && rest[0] != '\t') {
			continue
		}
		rest, _, _ = strings.Cut(rest, ";")
		for _, n := range strings.Fields(rest) {
			n = strings.ToLower(n)
			if serves(n, want) && !seen[n+file] {
				seen[n+file] = true
				out = append(out, fmt.Sprintf("%s (in %s)", n, file))
			}
		}
	}
	return out, nil
}

// ---- templates --------------------------------------------------------------

func common() string {
	var b strings.Builder
	b.WriteString(marker + `
# Shared helpers for gate vhosts.
# Empty for ordinary requests, so their connection to the app is kept and reused.
map $http_upgrade $gate_connection_upgrade {
    default upgrade;
    ''      '';
}

# The visitor a rate limit counts: the connecting address, or the one Cloudflare
# reports when the connection comes from Cloudflare. Only its own ranges are believed.
geo $gate_from_cloudflare {
    default 0;
`)
	for _, p := range cloudflare.Builtin() {
		fmt.Fprintf(&b, "    %s 1;\n", p)
	}
	b.WriteString(`}
map "$gate_from_cloudflare:$http_cf_connecting_ip" $gate_client {
    default $binary_remote_addr;
    "~^1:." $http_cf_connecting_ip;
}
`)
	return b.String()
}

// containerResolver is used by upstream blocks that point at a container. Docker's DNS
// is local, so asking often costs nothing and a recreated container is found quickly.
const containerResolver = "    resolver 127.0.0.11 valid=2s ipv6=off;\n"

// upstreamBlock returns an upstream that keeps idle connections to the target, and its
// name. Both are empty when this nginx cannot follow the target's name in one: a name
// is then resolved per request by the variable in proxy_pass, without reuse.
func upstreamBlock(d store.Domain, target, resolver, version string) (block, name string) {
	_, addr, _ := strings.Cut(target, "://")
	host, _, err := net.SplitHostPort(addr)
	if err != nil || !hasUpstreamKeepaliveTimeout(version) {
		return "", ""
	}
	name = "gate_" + safeName(d.Primary())
	var b strings.Builder
	fmt.Fprintf(&b, "upstream %s {\n", name)
	if _, err := netip.ParseAddr(host); err == nil {
		fmt.Fprintf(&b, "    server %s;\n", addr)
	} else {
		if resolver == "" || !hasUpstreamResolve(version) {
			return "", ""
		}
		if d.TargetKind == "container" && resolver == dockerResolver {
			resolver = containerResolver
		}
		// "resolve" also lets nginx start while the name does not exist.
		fmt.Fprintf(&b, "    zone %s 128k;\n%s    server %s resolve;\n", name, resolver, addr)
	}
	// Shorter than the 5s many app servers (Node, Apache) keep an idle connection, so
	// nginx rarely sends a request on one the app is just closing.
	b.WriteString("    keepalive 32;\n    keepalive_timeout 4s;\n}\n\n")
	return b.String(), name
}

// rateBurst is how many requests above the rate one visitor may send at once: opening
// a page asks for many files together.
func rateBurst(rate int) int { return max(20, 2*rate) }

const dockerResolver = "    resolver 127.0.0.11 valid=10s ipv6=off;\n"

// resolverDirective returns the nginx resolver line for ng. Docker's embedded DNS
// 127.0.0.11 does not exist when nginx runs with host networking, so read the host's
// resolv.conf there instead (or omit the directive if none is found).
func (m *Manager) resolverDirective(ng *docker.ContainerJSON) string {
	if ng == nil || ng.HostConfig.NetworkMode != "host" {
		return dockerResolver
	}
	var paths []string
	if m.cfg != nil && m.cfg.HostRoot != "" {
		paths = append(paths, filepath.Join(m.cfg.HostRoot, "etc/resolv.conf"))
	}
	paths = append(paths, "/etc/resolv.conf")
	for _, p := range paths {
		if b, err := os.ReadFile(p); err == nil {
			if line := parseResolvConf(b); line != "" {
				return line
			}
		}
	}
	return ""
}

func parseResolvConf(b []byte) string {
	var servers []string
	hasV6 := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "#") || strings.HasPrefix(line, ";") {
			continue
		}
		f := strings.Fields(line)
		if len(f) < 2 || f[0] != "nameserver" {
			continue
		}
		a, err := netip.ParseAddr(f[1])
		if err != nil || a.Zone() != "" || a.String() == "127.0.0.11" {
			continue
		}
		a = a.Unmap()
		s := a.String()
		if a.Is6() {
			s = "[" + s + "]"
			hasV6 = true
		}
		if !slices.Contains(servers, s) {
			servers = append(servers, s)
		}
	}
	if len(servers) == 0 {
		return ""
	}
	if hasV6 {
		return "    resolver " + strings.Join(servers, " ") + " valid=30s;\n"
	}
	return "    resolver " + strings.Join(servers, " ") + " valid=30s ipv6=off;\n"
}

// Render produces one domain's vhost. Without a certificate it serves plain HTTP
// (the ACME challenge must work before the first certificate exists).
func (m *Manager) Render(d store.Domain, upstream string, hasCert bool) string {
	return m.render(d, upstream, hasCert, dockerResolver, "nginx/1.27.5")
}

func (m *Manager) render(d store.Domain, upstream string, hasCert bool, resolver, version string) string {
	var b strings.Builder
	names := strings.Join(d.Names, " ")
	tls := d.HTTPS && hasCert
	fmt.Fprintf(&b, "%s\n# Domain %s -> %s\n\n", marker, d.Primary(), upstream)
	block, upName := upstreamBlock(d, upstream, resolver, version)
	b.WriteString(block)
	if d.RateLimit > 0 {
		fmt.Fprintf(&b, "limit_req_zone $gate_client zone=gate_rate_%s:10m rate=%dr/s;\n\n", safeName(d.Primary()), d.RateLimit)
	}

	b.WriteString("server {\n    listen 80;\n    listen [::]:80;\n")
	fmt.Fprintf(&b, "    server_name %s;\n", names)
	if resolver != "" {
		b.WriteString(resolver)
	}
	b.WriteString("\n")
	fmt.Fprintf(&b, `    location ^~ /.well-known/acme-challenge/ {
        set $gate_acme http://%s;
        proxy_pass $gate_acme;
        proxy_set_header Host $host;
    }
`, m.GateUpstream())
	if tls && d.ForceHTTPS {
		b.WriteString("\n    location / {\n        return 301 https://$host$request_uri;\n    }\n}\n")
	} else {
		writeProxy(&b, d, upstream, upName)
		b.WriteString("}\n")
	}
	if !tls {
		return b.String()
	}

	dir := filepath.Join(m.cfg.NginxCertDir, safeName(d.Primary()))
	fc, key := filepath.Join(dir, "fullchain.pem"), filepath.Join(dir, "privkey.pem")
	fc, key = filepath.ToSlash(fc), filepath.ToSlash(key)
	b.WriteString("\nserver {\n    listen 443 ssl;\n    listen [::]:443 ssl;\n")
	// Without the directive HTTP/2 is left off: the older "listen 443 ssl http2" would
	// turn it on for every site on that port, the user's own included.
	if hasHTTP2Directive(version) {
		b.WriteString("    http2 on;\n")
	}
	fmt.Fprintf(&b, "    server_name %s;\n", names)
	fmt.Fprintf(&b, "    ssl_certificate %s;\n    ssl_certificate_key %s;\n", fc, key)
	b.WriteString("    ssl_protocols TLSv1.2 TLSv1.3;\n    ssl_session_cache shared:gate_tls:10m;\n    ssl_session_timeout 1d;\n    ssl_session_tickets off;\n")
	if d.ForceHTTPS {
		b.WriteString("    add_header Strict-Transport-Security \"max-age=31536000\" always;\n")
	}
	if resolver != "" {
		b.WriteString(resolver)
	}
	writeProxy(&b, d, upstream, upName)
	b.WriteString("}\n")
	return b.String()
}

// writeProxy writes location /. upName is the upstream block to use, or "" to go to
// upstream directly. Settings the user may repeat in the extra directives go in the
// server around the location: nginx refuses the same directive twice in one place.
func writeProxy(b *strings.Builder, d store.Domain, upstream, upName string) {
	if d.MaxBodyMB > 0 {
		fmt.Fprintf(b, "    client_max_body_size %dm;\n", d.MaxBodyMB)
	}
	if d.RateLimit > 0 {
		b.WriteString("    limit_req_status 429;\n")
	}
	if upName != "" {
		scheme, addr, _ := strings.Cut(upstream, "://")
		if d.TargetTLS {
			// Otherwise the app would be sent the upstream block's name.
			host, _, _ := net.SplitHostPort(addr)
			if strings.Contains(host, ":") {
				host = "[" + host + "]"
			}
			fmt.Fprintf(b, "    proxy_ssl_name %s;\n", host)
		}
		upstream = scheme + "://" + upName
	}
	b.WriteString("\n    location / {\n")
	if len(d.AllowIPs) > 0 {
		for _, ip := range d.AllowIPs {
			fmt.Fprintf(b, "        allow %s;\n", ip)
		}
		b.WriteString("        deny all;\n")
	}
	if d.RateLimit > 0 {
		fmt.Fprintf(b, "        limit_req zone=gate_rate_%s burst=%d nodelay;\n", safeName(d.Primary()), rateBurst(d.RateLimit))
	}
	// A variable in proxy_pass makes nginx resolve the name per request, so nginx
	// still starts (and other sites stay up) while this target container is down.
	fmt.Fprintf(b, "        set $gate_upstream %s;\n        proxy_pass $gate_upstream;\n", upstream)
	b.WriteString(`        proxy_http_version 1.1;
        proxy_set_header Host $host;
        proxy_set_header X-Real-IP $remote_addr;
        proxy_set_header X-Forwarded-For $proxy_add_x_forwarded_for;
        proxy_set_header X-Forwarded-Proto $scheme;
        proxy_set_header X-Forwarded-Host $host;
`)
	if d.WebSockets {
		b.WriteString(`        proxy_set_header Upgrade $http_upgrade;
        proxy_set_header Connection $gate_connection_upgrade;
        proxy_read_timeout 3600s;
        proxy_send_timeout 3600s;
`)
	} else {
		b.WriteString("        proxy_set_header Connection \"\";\n")
	}
	if d.TargetTLS {
		b.WriteString("        proxy_ssl_server_name on;\n")
	}
	if x := strings.TrimSpace(d.Extra); x != "" {
		b.WriteString("        # extra directives\n")
		for _, l := range strings.Split(x, "\n") {
			b.WriteString("        " + strings.TrimRight(l, "\r ") + "\n")
		}
	}
	b.WriteString("    }\n")
}
