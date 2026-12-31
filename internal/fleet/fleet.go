// Package fleet is the core's side of its agents: the core's client certificate,
// pairing with agents, pinned mutual-TLS connections, status polling and the proxy
// that forwards node API calls to them.
package fleet

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net"
	"net/http"
	"net/http/httputil"
	"net/netip"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"servergate/internal/agent"
	"servergate/internal/auth"
	"servergate/internal/httpx"
	"servergate/internal/link"
	"servergate/internal/node"
	"servergate/internal/store"
)

// LocalID is the id the core's own server goes by in /api/s/{id}/.
const LocalID = "local"

var hostRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

// Status is the last thing the core heard from an agent.
type Status struct {
	Online   bool            `json:"online"`
	Paired   bool            `json:"paired"`
	LastSeen time.Time       `json:"lastSeen,omitzero"`
	Checked  time.Time       `json:"checked,omitzero"`
	Version  string          `json:"version,omitempty"`
	Hostname string          `json:"hostname,omitempty"`
	Error    string          `json:"error,omitempty"`
	Overview json.RawMessage `json:"overview,omitempty"`
}

type conn struct {
	key string
	tr  *http.Transport
}

type Manager struct {
	st      *store.Store
	cert    tls.Certificate
	coreFP  string
	version string

	mu     sync.Mutex
	conns  map[string]*conn
	status map[string]Status
	kick   chan struct{}
	relay  *relay
	links  *links // agents that connect to the core
}

// New loads the core's client certificate from the store, making one on first start.
func New(st *store.Store, version string) (*Manager, error) {
	if st.Snapshot().CoreTLS == nil {
		kp, err := link.NewKeyPair("mg-server-gate-core")
		if err != nil {
			return nil, err
		}
		if err := st.Update(func(s *store.State) error { s.CoreTLS = &kp; return nil }); err != nil {
			return nil, err
		}
	}
	c, fp, err := link.Load(*st.Snapshot().CoreTLS)
	if err != nil {
		return nil, fmt.Errorf("core certificate in state.json: %w", err)
	}
	m := &Manager{st: st, cert: c, coreFP: fp, version: version, conns: map[string]*conn{},
		status: map[string]Status{}, kick: make(chan struct{}, 1), relay: newRelay(), links: newLinks()}
	m.links.arrive = m.Kick
	return m, nil
}

func (m *Manager) CoreFP() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.coreFP
}

// SetCert switches to another client certificate (a restored backup brings the old
// core's, which its agents trust) and drops every connection made with the old one.
func (m *Manager) SetCert(kp store.KeyPair) error {
	c, fp, err := link.Load(kp)
	if err != nil {
		return err
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cert, m.coreFP = c, fp
	for id, cn := range m.conns {
		cn.tr.CloseIdleConnections()
		delete(m.conns, id)
	}
	return nil
}

// Token is the install token for an agent.
func (m *Manager) Token(a store.Agent) string {
	sec, _ := base64.RawURLEncoding.DecodeString(a.Secret)
	return link.Token{Secret: sec, CoreFP: m.CoreFP()}.String()
}

// NewSecret returns a fresh pairing secret, encoded for the store.
func NewSecret() string { return base64.RawURLEncoding.EncodeToString(link.NewSecret()) }

// CheckAddress validates the address and port the core dials.
func CheckAddress(addr string, port int) (string, error) {
	a := strings.TrimSuffix(strings.ToLower(strings.TrimSpace(addr)), ".")
	a = strings.TrimSuffix(strings.TrimPrefix(a, "["), "]")
	if ip, err := netip.ParseAddr(a); (err != nil || ip.Zone() != "") && (!hostRe.MatchString(a) || len(a) > 253) {
		return "", fmt.Errorf("%q is not a valid IP address or host name", addr)
	}
	if port < 1 || port > 65535 {
		return "", errors.New("port must be between 1 and 65535")
	}
	return a, nil
}

func baseURL(a store.Agent) string {
	return "https://" + net.JoinHostPort(a.Address, strconv.Itoa(a.Port))
}

// transport returns the pinned connection pool for an agent, rebuilding it when the
// address or the pinned fingerprint changed.
func (m *Manager) transport(a store.Agent) *http.Transport {
	key := a.Address + "|" + strconv.Itoa(a.Port) + "|" + a.AgentFP
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.conns[a.ID]; c != nil {
		if c.key == key {
			return c.tr
		}
		c.tr.CloseIdleConnections()
	}
	fp := a.AgentFP
	tr := m.viaLink(m.newTransport(m.cert, func() string { return fp }), a)
	m.conns[a.ID] = &conn{key: key, tr: tr}
	return tr
}

func (m *Manager) newTransport(cert tls.Certificate, fp func() string) *http.Transport {
	return &http.Transport{
		TLSClientConfig: &tls.Config{
			MinVersion:   tls.VersionTLS13,
			Certificates: []tls.Certificate{cert},
			// The agent's certificate is self-signed: trust comes from the pinned
			// fingerprint, checked below, never from a CA.
			InsecureSkipVerify:    true,
			VerifyPeerCertificate: link.PinPeer(fp, nil),
		},
		DialContext:           (&net.Dialer{Timeout: 8 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   8 * time.Second,
		ResponseHeaderTimeout: 6 * time.Minute, // a Docker prune may take 5 minutes
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConnsPerHost:   4,
		ForceAttemptHTTP2:     true,
	}
}

func (m *Manager) drop(id string) {
	m.refreshLinks()
	m.mu.Lock()
	defer m.mu.Unlock()
	if c := m.conns[id]; c != nil {
		c.tr.CloseIdleConnections()
		delete(m.conns, id)
	}
	delete(m.status, id)
	m.relay.repush(id) // a changed address may be another agent: push the thresholds again
}

// Pair proves the agent knows the token's secret for the certificate it presents,
// then pins that certificate.
func (m *Manager) Pair(ctx context.Context, a store.Agent) error {
	sec, err := base64.RawURLEncoding.DecodeString(a.Secret)
	if err != nil || len(sec) != 32 {
		return errors.New("this server has no valid token: generate a new one")
	}
	m.mu.Lock()
	cert := m.cert
	m.mu.Unlock()
	tr := m.viaLink(m.newTransport(cert, func() string { return "" }), a)
	defer tr.CloseIdleConnections()
	nonce := auth.RandomToken(24)
	body, _ := json.Marshal(agent.PairRequest{Nonce: nonce})
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, baseURL(a)+"/agent/pair", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	resp, err := (&http.Client{Transport: tr}).Do(req)
	if err != nil {
		return explain(a, err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("the agent refused to pair (HTTP %d)", resp.StatusCode)
	}
	if resp.TLS == nil || len(resp.TLS.PeerCertificates) == 0 {
		return errors.New("the agent sent no certificate")
	}
	seen := link.Fingerprint(resp.TLS.PeerCertificates[0].Raw)
	var pr agent.PairResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64<<10)).Decode(&pr); err != nil {
		return errors.New("the agent's pairing answer is not valid JSON")
	}
	if !link.CheckMAC(sec, seen, nonce, pr.MAC) {
		return errors.New("the agent's proof does not match this server's token: install the agent again with the token shown here")
	}
	err = m.st.Update(func(s *store.State) error {
		x := s.Server(a.ID)
		if x == nil {
			return errors.New("server removed")
		}
		x.AgentFP, x.Paired = seen, time.Now()
		return nil
	})
	if err == nil {
		log.Printf("fleet: paired with %s (%s), agent %s", a.Name, Where(a), pr.Version)
	}
	return err
}

// explain turns a dial or TLS error into advice.
func explain(a store.Agent, err error) error {
	if a.DialIn {
		return explainLink(err)
	}
	where := net.JoinHostPort(a.Address, strconv.Itoa(a.Port))
	s := err.Error()
	switch {
	case strings.Contains(s, "pinned fingerprint"):
		return fmt.Errorf("%s answered with a different certificate than the paired agent", where)
	case strings.Contains(s, "connection refused"):
		return fmt.Errorf("nothing listens on %s: is the agent running, and is the port right?", where)
	case strings.Contains(s, "timeout") || strings.Contains(s, "deadline exceeded"):
		return fmt.Errorf("no answer from %s: check the firewall or security group allows this core to reach the port", where)
	case strings.Contains(s, "EOF") || strings.Contains(s, "reset by peer") || strings.Contains(s, "certificate"):
		return fmt.Errorf("%s closed the connection: check that the agent's GATE_AGENT_ALLOW includes this core's outgoing IP, and that it was installed with this server's current token", where)
	case strings.Contains(s, "no such host"):
		return fmt.Errorf("cannot resolve %s", a.Address)
	}
	return fmt.Errorf("%s: %v", where, err)
}

// check pairs a new agent or refreshes the status of a paired one.
func (m *Manager) check(ctx context.Context, a store.Agent) {
	st := Status{Checked: time.Now()}
	m.mu.Lock()
	prev := m.status[a.ID]
	m.mu.Unlock()
	st.LastSeen, st.Version, st.Hostname = prev.LastSeen, prev.Version, prev.Hostname

	err := error(nil)
	if a.AgentFP == "" {
		if err = m.Pair(ctx, a); err == nil {
			if snap := m.st.Snapshot(); snap.Server(a.ID) != nil {
				x := snap.Server(a.ID)
				a = *x
			}
		}
	}
	if err == nil {
		var ov json.RawMessage
		ov, err = m.get(ctx, a, "/node/overview")
		if m.retryLink(a, err) {
			ov, err = m.get(ctx, a, "/node/overview")
		}
		if err != nil && strings.Contains(err.Error(), "different certificate") {
			// The agent made a new certificate (its state was reset). Pairing again
			// is safe: it only succeeds if the agent still has this server's secret.
			if perr := m.Pair(ctx, a); perr == nil {
				m.relay.repush(a.ID)
				if snap := m.st.Snapshot(); snap.Server(a.ID) != nil {
					x := snap.Server(a.ID)
					a = *x
				}
				ov, err = m.get(ctx, a, "/node/overview")
			}
		}
		if err == nil {
			st.Online, st.LastSeen, st.Overview = true, time.Now(), ov
			var o struct {
				Host struct {
					Hostname string `json:"hostname"`
				} `json:"host"`
				Gate struct {
					Version string `json:"version"`
				} `json:"gate"`
			}
			if json.Unmarshal(ov, &o) == nil {
				st.Hostname, st.Version = o.Host.Hostname, o.Gate.Version
			}
			m.pushAlerts(ctx, a, st.Version)
		}
	}
	st.Paired = a.AgentFP != ""
	if err != nil {
		st.Error = err.Error()
	}
	m.mu.Lock()
	if snap := m.st.Snapshot(); snap.Server(a.ID) != nil {
		m.status[a.ID] = st
	}
	m.mu.Unlock()
}

func (m *Manager) get(ctx context.Context, a store.Agent, path string) (json.RawMessage, error) {
	return m.do(ctx, a, http.MethodGet, path, nil)
}

// do calls an agent as the core itself (not on behalf of a signed-in user).
func (m *Manager) do(ctx context.Context, a store.Agent, method, path string, body []byte) (json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(ctx, 8*time.Second)
	defer cancel()
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, baseURL(a)+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(node.UserHeader, "the core")
	resp, err := (&http.Client{Transport: m.transport(a)}).Do(req)
	if err != nil {
		return nil, explain(a, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("the agent answered HTTP %d", resp.StatusCode)
	}
	return b, nil
}

// Request calls an agent's node API as the core and returns the agent's status and
// body as they are, errors included. ctx sets the time limit.
func (m *Manager) Request(ctx context.Context, id, method, path string, body []byte) (int, []byte, error) {
	snap := m.st.Snapshot()
	a := snap.Server(id)
	if a == nil {
		return 0, nil, errors.New("server not found")
	}
	if a.AgentFP == "" {
		return 0, nil, errors.New("the agent on " + a.Name + " is not linked yet")
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	req, _ := http.NewRequestWithContext(ctx, method, baseURL(*a)+"/node"+path, rd)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set(node.UserHeader, "the core")
	resp, err := (&http.Client{Transport: m.transport(*a)}).Do(req)
	if err != nil {
		return 0, nil, explain(*a, err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	return resp.StatusCode, b, err
}

// Run polls every agent every interval, and right away after Kick.
func (m *Manager) Run(ctx context.Context, every time.Duration) {
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		m.pollAll(ctx)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		case <-m.kick:
		}
	}
}

func (m *Manager) pollAll(ctx context.Context) {
	var wg sync.WaitGroup
	m.refreshLinks()
	servers := m.st.Snapshot().Servers
	for _, a := range servers {
		wg.Add(1)
		go func() { defer wg.Done(); m.check(ctx, a) }()
	}
	wg.Wait()
	m.watch(servers)
}

// Kick asks Run to poll now (after a server was added or changed).
func (m *Manager) Kick() {
	select {
	case m.kick <- struct{}{}:
	default:
	}
}

// Changed forgets the connection and status of a server whose settings changed or
// which was removed.
func (m *Manager) Changed(id string) { m.drop(id); m.Kick() }

func (m *Manager) Status(id string) Status {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.status[id]
}

// agentHeaders are the only response headers an agent's answer keeps.
var agentHeaders = []string{"Content-Type", "Content-Length", "Content-Encoding", "Cache-Control", "Date",
	"Last-Modified", "Etag", "X-Accel-Buffering"}

// agentTypes are the content types the node API answers with. Anything else is
// served as a download.
var agentTypes = []string{"application/json", "text/plain", "text/event-stream", "application/x-ndjson"}

// cleanAgentResponse keeps a compromised agent from acting in the panel. Its answers
// are served from the core's own origin, so HTML or a script from it would run with
// the signed-in admin's rights over every server; a cookie or CORS header of its own
// would reach the core's sessions. Only the headers the panel needs pass, with a
// known content type.
func cleanAgentResponse(resp *http.Response) error {
	kept := http.Header{}
	for _, k := range agentHeaders {
		if v := resp.Header.Values(k); len(v) > 0 {
			kept[http.CanonicalHeaderKey(k)] = v
		}
	}
	mt, _, _ := mime.ParseMediaType(kept.Get("Content-Type"))
	if !slices.Contains(agentTypes, mt) {
		kept.Set("Content-Type", "application/octet-stream")
		kept.Set("Content-Disposition", "attachment")
	}
	kept.Set("X-Content-Type-Options", "nosniff")
	resp.Header = kept
	return nil
}

// Proxy forwards a node API call (path without prefix, e.g. /containers) to an agent.
func (m *Manager) Proxy(w http.ResponseWriter, r *http.Request, id, user string) {
	snap := m.st.Snapshot()
	a := snap.Server(id)
	if a == nil {
		httpx.WriteErr(w, http.StatusNotFound, "server not found")
		return
	}
	if a.AgentFP == "" {
		msg := "the agent on " + a.Name + " is not linked yet"
		if e := m.Status(id).Error; e != "" {
			msg += ": " + e
		}
		httpx.WriteJSON(w, http.StatusServiceUnavailable, map[string]any{"error": msg, "offline": true})
		return
	}
	target, _ := url.Parse(baseURL(*a))
	ag := *a
	rp := &httputil.ReverseProxy{
		Transport:     m.transport(ag),
		FlushInterval: -1, // log streams
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.Out.URL.Scheme, pr.Out.URL.Host = target.Scheme, target.Host
			pr.Out.URL.Path, pr.Out.URL.RawPath = "/node"+pr.In.URL.Path, ""
			pr.Out.Host = target.Host
			for _, h := range []string{"Cookie", "Origin", "Referer", "X-Gate", "Authorization"} {
				pr.Out.Header.Del(h)
			}
			pr.Out.Header.Set(node.UserHeader, user)
		},
		ModifyResponse: cleanAgentResponse,
		ErrorHandler: func(w http.ResponseWriter, r *http.Request, err error) {
			if errors.Is(err, context.Canceled) {
				return
			}
			httpx.WriteJSON(w, http.StatusBadGateway, map[string]any{"error": explain(ag, err).Error(), "offline": true})
		},
	}
	rp.ServeHTTP(w, r)
}
