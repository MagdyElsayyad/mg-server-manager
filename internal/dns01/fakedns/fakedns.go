// Package fakedns is a stand-in for Cloudflare in tests: its DNS API over HTTP, and a
// name server that serves the TXT records made through it.
package fakedns

import (
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// Token is the one the fake accepts.
const Token = "test-token-0123456789-abcdefghij"

type Record struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Comment string `json:"comment"`
	Zone    string `json:"-"`
}

type Server struct {
	URL string // the API
	DNS string // ip:port of the name server

	mu     sync.Mutex
	zones  []string
	recs   []Record
	n      int
	log    []string
	fail   func(method, path string) int
	after  func(method, path string) int
	loose  bool
	hidden int // questions answered with "no such name" before records show
}

// New starts a fake that holds these zones; the ID of each is "z-" and its name.
func New(t testing.TB, zones ...string) *Server {
	s := &Server{zones: zones}
	hs := httptest.NewServer(http.HandlerFunc(s.api))
	t.Cleanup(hs.Close)
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { pc.Close() })
	go s.serveDNS(pc)
	s.URL, s.DNS = hs.URL, pc.LocalAddr().String()
	return s
}

// Fail makes calls fail with the status fn returns; 0 lets them through.
func (s *Server) Fail(fn func(method, path string) int) { s.mu.Lock(); s.fail = fn; s.mu.Unlock() }

// FailAfter is Fail for calls that do their work and then answer with an error.
func (s *Server) FailAfter(fn func(method, path string) int) {
	s.mu.Lock()
	s.after = fn
	s.mu.Unlock()
}

// IgnoreFilters makes lists of records leave out nothing.
func (s *Server) IgnoreFilters() { s.mu.Lock(); s.loose = true; s.mu.Unlock() }

// Hide makes the name server miss the records for the next n questions.
func (s *Server) Hide(n int) { s.mu.Lock(); s.hidden = n; s.mu.Unlock() }

// Put adds a record as if someone else had made it.
func (s *Server) Put(r Record) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.recs = append(s.recs, r)
}

func (s *Server) Records() []Record { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.recs) }
func (s *Server) Log() []string     { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.log) }

// TXT returns the values served at name.
func (s *Server) TXT(name string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []string
	for _, r := range s.recs {
		if r.Type == "TXT" && r.Name == name {
			out = append(out, strings.Trim(r.Content, `"`))
		}
	}
	return out
}

func (s *Server) api(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.log = append(s.log, r.Method+" "+r.URL.RequestURI())
	answer := func(code int, result any, msg string) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(code)
		out := map[string]any{"success": code < 300, "errors": []any{}, "result": result}
		if code >= 300 {
			out["errors"] = []any{map[string]any{"code": 1000, "message": msg}}
		}
		_ = json.NewEncoder(w).Encode(out)
	}
	if auth := r.Header.Get("Authorization"); auth != "Bearer "+Token {
		// Worse than the real one: it repeats the token.
		answer(403, nil, "Invalid access token "+strings.TrimPrefix(auth, "Bearer "))
		return
	}
	if s.fail != nil {
		if code := s.fail(r.Method, r.URL.Path); code != 0 {
			answer(code, nil, "made to fail")
			return
		}
	}
	q := r.URL.Query()
	if r.URL.Path == "/zones" {
		page, _ := strconv.Atoi(q.Get("page"))
		per, _ := strconv.Atoi(q.Get("per_page"))
		if page < 1 || per < 5 || per > 50 { // Cloudflare's own limits
			answer(400, nil, "bad paging")
			return
		}
		out := []any{}
		for i := (page - 1) * per; i < min(page*per, len(s.zones)); i++ {
			out = append(out, map[string]any{"id": "z-" + s.zones[i], "name": s.zones[i], "status": "active"})
		}
		answer(200, out, "")
		return
	}
	parts := strings.Split(strings.TrimPrefix(r.URL.Path, "/zones/"), "/") // zone, dns_records, id
	zone, ok := strings.CutPrefix(parts[0], "z-")
	if !ok || !slices.Contains(s.zones, zone) || len(parts) < 2 || parts[1] != "dns_records" {
		answer(404, nil, "no such zone")
		return
	}
	switch {
	case r.Method == http.MethodGet:
		out := []Record{}
		for _, x := range s.recs {
			if x.Zone == zone && (s.loose || x.Type == q.Get("type") && (!q.Has("comment.exact") || x.Comment == q.Get("comment.exact"))) {
				out = append(out, x)
			}
		}
		answer(200, out, "")
	case r.Method == http.MethodPost:
		var x Record
		_ = json.NewDecoder(r.Body).Decode(&x)
		if x.TTL != 1 && x.TTL < 60 || len(x.Comment) > 100 || !strings.HasPrefix(x.Content, `"`) || !strings.HasSuffix(x.Content, `"`) ||
			!strings.HasSuffix(x.Name, "."+zone) {
			answer(400, nil, "bad record")
			return
		}
		s.n++
		x.ID, x.Zone = fmt.Sprintf("r%d", s.n), zone
		s.recs = append(s.recs, x)
		if s.after != nil {
			if code := s.after(r.Method, r.URL.Path); code != 0 {
				answer(code, nil, "made to fail")
				return
			}
		}
		answer(200, x, "")
	case r.Method == http.MethodDelete && len(parts) == 3:
		i := slices.IndexFunc(s.recs, func(x Record) bool { return x.ID == parts[2] && x.Zone == zone })
		if i < 0 {
			answer(404, nil, "no such record")
			return
		}
		s.recs = slices.Delete(s.recs, i, i+1)
		// As documented: this answer has no "success".
		_ = json.NewEncoder(w).Encode(map[string]any{"result": map[string]string{"id": parts[2]}})
	default:
		answer(405, nil, "bad method")
	}
}

// serveDNS answers TXT questions with one answer per value.
func (s *Server) serveDNS(pc net.PacketConn) {
	buf := make([]byte, 1500)
	for {
		n, from, err := pc.ReadFrom(buf)
		if err != nil {
			return
		}
		q := buf[:n]
		var labels []string
		i := 12
		for i < n && q[i] != 0 && i+1+int(q[i]) < n {
			labels = append(labels, string(q[i+1:i+1+int(q[i])]))
			i += 1 + int(q[i])
		}
		i += 5 // the final zero, type and class
		if i > n {
			continue
		}
		vals := s.TXT(strings.ToLower(strings.Join(labels, ".")))
		s.mu.Lock()
		if s.hidden > 0 {
			s.hidden--
			vals = nil
		}
		s.mu.Unlock()
		code := byte(0)
		if len(vals) == 0 {
			code = 3 // no such name
		}
		out := append([]byte{q[0], q[1], 0x84, code, 0, 1, 0, byte(len(vals)), 0, 0, 0, 0}, q[12:i]...)
		for _, v := range vals {
			out = append(out, 0xc0, 12, 0, 16, 0, 1, 0, 0, 0, 60, 0, byte(len(v)+1), byte(len(v)))
			out = append(out, v...)
		}
		_, _ = pc.WriteTo(out, from)
	}
}
