package agent

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"time"

	"servergate/internal/httpx"
	"servergate/internal/link"
	"servergate/internal/store"
)

// Info is what GET /agent/info and POST /agent/pair report about the agent.
type Info struct {
	Version  string `json:"version"`
	Hostname string `json:"hostname"`
}

// PairRequest and PairResponse are the body of POST /agent/pair.
type PairRequest struct {
	Nonce string `json:"nonce"`
}

type PairResponse struct {
	Info
	FP  string `json:"fp"`  // the agent's certificate fingerprint, as the agent knows it
	MAC string `json:"mac"` // link.PairMAC(secret, FP, nonce)
}

type Server struct {
	Token    link.Token
	Allow    *Allowlist
	Node     http.Handler // the node API, served under /node/
	Version  string
	Hostname func() string

	cert tls.Certificate
	fp   string
}

// LoadCert loads the agent's certificate from the store, making one on first start.
func (s *Server) LoadCert(st *store.Store) error {
	if st.Snapshot().AgentTLS == nil {
		kp, err := link.NewKeyPair("mg-server-gate-agent")
		if err != nil {
			return err
		}
		if err := st.Update(func(x *store.State) error { x.AgentTLS = &kp; return nil }); err != nil {
			return err
		}
	}
	c, fp, err := link.Load(*st.Snapshot().AgentTLS)
	if err != nil {
		return fmt.Errorf("agent certificate in state.json: %w", err)
	}
	s.cert, s.fp = c, fp
	return nil
}

func (s *Server) FP() string { return s.fp }

func (s *Server) info() Info { return Info{Version: s.Version, Hostname: s.Hostname()} }

// TLSConfig requires a client certificate and accepts only the core's, pinned from the token.
func (s *Server) TLSConfig() *tls.Config {
	return &tls.Config{
		MinVersion:            tls.VersionTLS13,
		Certificates:          []tls.Certificate{s.cert},
		ClientAuth:            tls.RequireAnyClientCert,
		VerifyPeerCertificate: link.PinPeer(func() string { return s.Token.CoreFP }, nil),
	}
}

func (s *Server) Handler() http.Handler {
	m := http.NewServeMux()
	m.HandleFunc("GET /agent/info", func(w http.ResponseWriter, r *http.Request) {
		httpx.WriteJSON(w, http.StatusOK, s.info())
	})
	m.HandleFunc("POST /agent/pair", func(w http.ResponseWriter, r *http.Request) {
		var in PairRequest
		if err := httpx.ReadJSON(r, &in); err != nil || len(in.Nonce) < 16 || len(in.Nonce) > 128 {
			httpx.WriteErr(w, http.StatusBadRequest, "nonce must be 16-128 characters")
			return
		}
		httpx.WriteJSON(w, http.StatusOK, PairResponse{Info: s.info(), FP: s.fp, MAC: link.PairMAC(s.Token.Secret, s.fp, in.Nonce)})
	})
	m.Handle("/node/", http.StripPrefix("/node", s.Node))
	return m
}

// ListenAndServe serves the control API on addr until ctx ends.
func (s *Server) ListenAndServe(ctx context.Context, addr string) error {
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return err
	}
	log.Printf("agent: control port %s (mutual TLS), only for: %s", addr, s.Allow)
	return s.Serve(ctx, ln)
}

// Serve serves the control API on ln until ctx ends: behind the allowlist, or on the
// connections a Dialer made.
func (s *Server) Serve(ctx context.Context, ln net.Listener) error {
	al := ln
	d, dialer := ln.(*Dialer)
	if !dialer {
		al = &Listener{Listener: ln, Allow: s.Allow}
	}
	hs := &http.Server{Handler: s.Handler(), TLSConfig: s.TLSConfig(), ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 64 << 10,
		ErrorLog: log.New(quietTLS{}, "", 0)}
	if dialer { // notice a dead connection, so that its place is free again
		hs.HTTP2 = &http.HTTP2Config{SendPingTimeout: d.h2Ping, PingTimeout: d.h2Ping}
	}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		_ = hs.Shutdown(sctx)
	}()
	if err := hs.ServeTLS(al, "", ""); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

// quietTLS keeps failed handshakes (anyone without the core's certificate) to a log line.
type quietTLS struct{}

func (quietTLS) Write(p []byte) (int, error) {
	log.Printf("agent: %s", trimNL(p))
	return len(p), nil
}

func trimNL(p []byte) string {
	for len(p) > 0 && (p[len(p)-1] == '\n' || p[len(p)-1] == '\r') {
		p = p[:len(p)-1]
	}
	return string(p)
}
