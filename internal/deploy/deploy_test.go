package deploy

import (
	"archive/tar"
	"bufio"
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"golang.org/x/crypto/ssh"

	"servergate/internal/store"
)

func TestParseRemote(t *testing.T) {
	good := map[string]Remote{
		"git@github.com:owner/repo.git":         {SSH: true, User: "git", Host: "github.com", Port: 22, Path: "owner/repo.git"},
		"ssh://git@gitea.lan:2222/team/app.git": {SSH: true, User: "git", Host: "gitea.lan", Port: 2222, Path: "/team/app.git"},
		"https://github.com/owner/repo.git":     {HTTPS: true, Host: "github.com", Port: 443, Path: "/owner/repo.git"},
		"http://10.0.0.5:3000/me/site":          {Host: "10.0.0.5", Port: 3000, Path: "/me/site"},
	}
	for in, want := range good {
		got, err := ParseRemote(in)
		if err != nil {
			t.Errorf("%s: %v", in, err)
			continue
		}
		want.URL = in
		if got != want {
			t.Errorf("%s: got %+v, want %+v", in, got, want)
		}
	}
	for _, in := range []string{"", "github.com/owner/repo", "-oProxyCommand=x", "git@github.com:../etc",
		"https://user:tok@github.com/o/r.git", "https://github.com/o/r.git?x=1", "ftp://host/r.git",
		"git@github.com:o/r.git; rm -rf /", "https://github.com/", "file:///etc/passwd"} {
		if _, err := ParseRemote(in); err == nil {
			t.Errorf("%q: accepted", in)
		}
	}
}

func TestValidBranch(t *testing.T) {
	for _, b := range []string{"master", "main", "release/1.2", "feature_x-1"} {
		if !ValidBranch(b) {
			t.Errorf("%q refused", b)
		}
	}
	for _, b := range []string{"", "-x", "a..b", "/a", "a/", "x.lock", "a b", "a;b", "$(x)"} {
		if ValidBranch(b) {
			t.Errorf("%q accepted", b)
		}
	}
}

func TestCheckDir(t *testing.T) {
	for _, d := range []string{"/opt/apps/site", "/srv/shop", "/home/deploy/app", "/data/x"} {
		if err := CheckDir(d); err != nil {
			t.Errorf("%s: %v", d, err)
		}
	}
	for _, d := range []string{"/", "/opt", "/etc/app", "/usr/local/x", "/var/lib/docker/volumes", "relative/x",
		"/opt/../etc", "/opt/apps/", "/opt/a b", "/proc/1"} {
		if err := CheckDir(d); err == nil {
			t.Errorf("%q accepted", d)
		}
	}
}

func TestBasicAuth(t *testing.T) {
	dec := func(s string) string {
		b, _ := io.ReadAll(base64Decoder(s))
		return string(b)
	}
	if got := dec(BasicAuth("github.com", "ghp_x")); got != "x-access-token:ghp_x" {
		t.Errorf("github: %q", got)
	}
	if got := dec(BasicAuth("gitlab.com", "glpat-x")); got != "oauth2:glpat-x" {
		t.Errorf("gitlab: %q", got)
	}
	if got := dec(BasicAuth("gitea.lan", "me:tok")); got != "me:tok" {
		t.Errorf("explicit user: %q", got)
	}
}

func TestDeployKey(t *testing.T) {
	priv, pub, err := NewDeployKey("mg-server-gate test")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.ParsePrivateKey([]byte(priv))
	if err != nil {
		t.Fatal(err)
	}
	pk, comment, _, _, err := ssh.ParseAuthorizedKey([]byte(pub))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pk.Marshal(), signer.PublicKey().Marshal()) || comment != "mg-server-gate test" {
		t.Fatalf("public key does not match the private key (comment %q)", comment)
	}
}

func pkt(s string) string { return hexLen(len(s)+4) + s }

func hexLen(n int) string {
	const h = "0123456789abcdef"
	return string([]byte{h[n>>12&15], h[n>>8&15], h[n>>4&15], h[n&15]})
}

const (
	shaA = "1111111111111111111111111111111111111111"
	shaB = "2222222222222222222222222222222222222222"
)

func advert() string {
	return pkt(shaA+" HEAD\x00multi_ack side-band-64k symref=HEAD:refs/heads/master\n") +
		pkt(shaA+" refs/heads/master\n") + pkt(shaB+" refs/heads/dev\n") + pkt(shaB+" refs/tags/v1\n") + "0000"
}

func TestParseRefs(t *testing.T) {
	refs, err := parseRefs(bufio.NewReader(strings.NewReader(advert())), nil)
	if err != nil {
		t.Fatal(err)
	}
	if refs["refs/heads/master"] != shaA || refs["refs/heads/dev"] != shaB || refs["HEAD"] != shaA {
		t.Fatalf("refs: %v", refs)
	}
	if _, err := parseRefs(bufio.NewReader(strings.NewReader(pkt("ERR access denied\n"))), nil); err == nil ||
		!strings.Contains(err.Error(), "access denied") {
		t.Fatalf("ERR line: %v", err)
	}
}

func TestHeadHTTP(t *testing.T) {
	var gotAuth string
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/o/r.git/info/refs" || r.URL.Query().Get("service") != "git-upload-pack" {
			http.NotFound(w, r)
			return
		}
		gotAuth = r.Header.Get("Authorization")
		if gotAuth == "" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		io.WriteString(w, pkt("# service=git-upload-pack\n")+"0000"+advert())
	}))
	defer srv.Close()
	gitTransport = srv.Client().Transport
	defer func() { gitTransport = nil }()
	head, _, err := Head(context.Background(), srv.URL+"/o/r.git", "dev", Access{Auth: "token", Token: "tok"})
	if err != nil {
		t.Fatal(err)
	}
	if head != shaB || !strings.HasPrefix(gotAuth, "Basic ") {
		t.Fatalf("head %s, auth %q", head, gotAuth)
	}
	if _, _, err := Head(context.Background(), srv.URL+"/o/r.git", "dev", Access{Auth: "none"}); err == nil ||
		!strings.Contains(err.Error(), "private") {
		t.Fatalf("without token: %v", err)
	}
	if _, _, err := Head(context.Background(), srv.URL+"/o/r.git", "nope", Access{Auth: "token", Token: "t"}); err == nil ||
		!strings.Contains(err.Error(), "no branch") {
		t.Fatalf("missing branch: %v", err)
	}

	// A token is never sent over plain http, not even to ask.
	gotAuth = ""
	plain := strings.Replace(srv.URL, "https://", "http://", 1)
	if _, _, err := Head(context.Background(), plain+"/o/r.git", "dev", Access{Auth: "token", Token: "tok"}); !errors.Is(err, ErrTokenHTTP) {
		t.Fatalf("token over http: %v", err)
	}
	if gotAuth != "" {
		t.Fatal("the token was sent over http")
	}
}

func TestTokenRedirect(t *testing.T) {
	orig, _ := url.Parse("https://git.example.com/o/r.git/info/refs")
	policy := keepTokenOn(orig)
	for _, c := range []struct {
		to   string
		keep bool
	}{
		{"https://git.example.com/o/r2.git/info/refs", true},
		{"http://git.example.com/o/r.git/info/refs", false}, // a downgrade on the same host
		{"https://evil.example.net/o/r.git/info/refs", false},
		{"https://git.example.com:8443/o/r.git/info/refs", false},
	} {
		next, _ := http.NewRequest(http.MethodGet, c.to, nil)
		next.Header.Set("Authorization", "Basic dG9r")
		if err := policy(next, []*http.Request{{}}); err != nil {
			t.Fatal(err)
		}
		if got := next.Header.Get("Authorization") != ""; got != c.keep {
			t.Errorf("%s: token kept %v, want %v", c.to, got, c.keep)
		}
	}
}

func TestCheckAccess(t *testing.T) {
	for _, c := range []struct {
		repo, auth string
		ok         bool
	}{
		{"git@github.com:o/r.git", "key", true},
		{"https://github.com/o/r.git", "key", false},
		{"https://github.com/o/r.git", "token", true},
		{"http://10.0.0.5:3000/me/site", "token", false},
		{"git@github.com:o/r.git", "token", false},
		{"http://10.0.0.5:3000/me/site", "none", false},
		{"https://github.com/o/r.git", "magic", false},
	} {
		r, err := ParseRemote(c.repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckAccess(r, c.auth); (err == nil) != c.ok {
			t.Errorf("%s with %s: %v", c.repo, c.auth, err)
		}
	}
	s := Spec{App: "app1abcd", Repo: "http://10.0.0.5:3000/me/site", Branch: "main", Auth: "token", Token: "t",
		Dir: "/opt/apps/site", Command: "true", TimeoutMin: 5}
	if err := s.Check(); !errors.Is(err, ErrTokenHTTP) {
		t.Fatalf("a server took a token for an http repository: %v", err)
	}
}

// TestHeadSSH runs a tiny SSH server that answers git-upload-pack, and checks the
// deploy key is used and the host key is pinned on first contact and enforced after.
func TestHeadSSH(t *testing.T) {
	priv, pub, _ := NewDeployKey("test")
	clientPub, _, _, _, _ := ssh.ParseAuthorizedKey([]byte(pub))
	hostPriv, _, _ := NewDeployKey("host")
	hostSigner, _ := ssh.ParsePrivateKey([]byte(hostPriv))

	cfg := &ssh.ServerConfig{PublicKeyCallback: func(c ssh.ConnMetadata, k ssh.PublicKey) (*ssh.Permissions, error) {
		if bytes.Equal(k.Marshal(), clientPub.Marshal()) {
			return nil, nil
		}
		return nil, errors.New("unknown key")
	}}
	cfg.AddHostKey(hostSigner)
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var gotCmd string
	var mu sync.Mutex
	go func() {
		for {
			nc, err := ln.Accept()
			if err != nil {
				return
			}
			go func() {
				_, chans, reqs, err := ssh.NewServerConn(nc, cfg)
				if err != nil {
					return
				}
				go ssh.DiscardRequests(reqs)
				for nch := range chans {
					ch, creqs, _ := nch.Accept()
					go func() {
						for req := range creqs {
							if req.Type == "exec" {
								mu.Lock()
								gotCmd = string(req.Payload[4:])
								mu.Unlock()
								req.Reply(true, nil)
								io.WriteString(ch, advert())
								buf := make([]byte, 4)
								io.ReadFull(ch, buf)
								ch.SendRequest("exit-status", false, []byte{0, 0, 0, 0})
								ch.Close()
							}
						}
					}()
				}
			}()
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	repo := "ssh://git@127.0.0.1:" + strconv.Itoa(port) + "/o/r.git"
	head, learned, err := Head(context.Background(), repo, "master", Access{Auth: "key", Key: priv})
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	cmd := gotCmd
	mu.Unlock()
	if head != shaA || cmd != "git-upload-pack '/o/r.git'" {
		t.Fatalf("head %s, command %q", head, cmd)
	}
	if !strings.HasPrefix(learned, "[127.0.0.1]:"+strconv.Itoa(port)+" ssh-ed25519 ") {
		t.Fatalf("learned %q", learned)
	}
	// Pinned: the same server is accepted, a different host key is refused.
	if _, again, err := Head(context.Background(), repo, "master", Access{Auth: "key", Key: priv, KnownHosts: learned}); err != nil || again != "" {
		t.Fatalf("pinned: %v (learned %q)", err, again)
	}
	otherPriv, _, _ := NewDeployKey("other")
	other, _ := ssh.ParsePrivateKey([]byte(otherPriv))
	wrong := "[127.0.0.1]:" + strconv.Itoa(port) + " " + strings.TrimSpace(string(ssh.MarshalAuthorizedKey(other.PublicKey())))
	if _, _, err := Head(context.Background(), repo, "master", Access{Auth: "key", Key: priv, KnownHosts: wrong}); err == nil ||
		!strings.Contains(err.Error(), "not the one pinned") {
		t.Fatalf("wrong host key: %v", err)
	}
	// A key the server does not know.
	strangerPriv, _, _ := NewDeployKey("stranger")
	if _, _, err := Head(context.Background(), repo, "master", Access{Auth: "key", Key: strangerPriv, KnownHosts: learned}); err == nil ||
		!strings.Contains(err.Error(), "refused the deploy key") {
		t.Fatalf("unknown key: %v", err)
	}
}

func TestSpecFiles(t *testing.T) {
	s := Spec{App: "abcd1234", Name: "it's my app", Repo: "https://github.com/o/r.git", Branch: "master", Auth: "token",
		Token: "ghp_secret", Dir: "/opt/apps/site", Command: "docker compose up -d\r\n./after.sh", EnvFile: "A=1\r\n",
		Env:        []EnvVar{{Name: "API_URL", Value: "https://x/?a=1&b='2'"}, {Name: "MULTI", Value: "line1\nline $2 `x`"}},
		TimeoutMin: 5, Trigger: "manual"}
	if err := s.Check(); err != nil {
		t.Fatal(err)
	}
	b, err := s.Files()
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{}
	modes := map[string]int64{}
	tr := tar.NewReader(bytes.NewReader(b))
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(tr)
		files[filepath.Base(h.Name)] = string(body)
		modes[filepath.Base(h.Name)] = h.Mode
	}
	if !strings.Contains(files["vars"], `MG_NAME='it'\''s my app'`) {
		t.Errorf("vars not quoted: %s", files["vars"])
	}
	if !strings.Contains(files["vars"], "MG_TOKEN_PREFIX='https://github.com/'") {
		t.Errorf("token prefix missing: %s", files["vars"])
	}
	if strings.Contains(files["vars"], "ghp_secret") || files["basic"] == "" || modes["basic"] != 0o600 {
		t.Errorf("token must be only in the basic file (0600)")
	}
	if files["command.sh"] != "docker compose up -d\n./after.sh\n" || files["env"] != "A=1\n" {
		t.Errorf("line endings: %q %q", files["command.sh"], files["env"])
	}
	if !strings.Contains(files["known_hosts"], "github.com ssh-ed25519") || files["run.sh"] == "" {
		t.Errorf("run.sh or known_hosts missing")
	}
	if _, ok := files["key"]; ok {
		t.Errorf("token deploy carries a key file")
	}
	if modes["envvars"] != 0o600 || strings.Contains(files["vars"], "API_URL") {
		t.Errorf("variables must be only in the envvars file (0600)")
	}
	if !strings.Contains(files["run.sh"], "/mg-deploy/envvars") {
		t.Errorf("run.sh does not load or delete envvars")
	}
	// The values reach a shell unchanged.
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh to source the variables with")
	}
	f := filepath.Join(t.TempDir(), "envvars")
	if err := os.WriteFile(f, []byte(files["envvars"]), 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(sh, "-c", `. "$0"; sh -c 'printf "%s|%s|" "$API_URL" "$MULTI"'; printf %s "$MG_ENV_NAMES"`, f).Output()
	if err != nil {
		t.Fatal(err)
	}
	if want := "https://x/?a=1&b='2'|line1\nline $2 `x`|API_URL, MULTI"; string(out) != want {
		t.Errorf("sourced %q, want %q", out, want)
	}
}

// tg is a target of a test app, named after its server.
func tg(server string, auto bool) store.AppTarget {
	return store.AppTarget{ID: server, Server: server, Dir: "/opt/apps/" + server, Command: DefaultCommand, TimeoutMin: 5, Auto: auto}
}

// TestSpecForTarget: each target deploys with its own folder, command, .env, time
// limit and variables, over the app's shared ones.
func TestSpecForTarget(t *testing.T) {
	a := &store.App{ID: "app1abcd", Name: "site", Env: []store.AppEnv{{Name: "A", Value: "app"}, {Name: "B", Value: "app"}},
		Targets: []store.AppTarget{
			{ID: "prod1234", Server: "s1", Dir: "/opt/apps/site", Command: "make prod", EnvFile: "X=prod\n", TimeoutMin: 9,
				Env: []store.AppEnv{{Name: "B", Value: "prod", Secret: true}, {Name: "C", Value: "prod"}}},
			{ID: "stag1234", Server: "s1", Dir: "/opt/apps/site-staging", Command: "make staging", TimeoutMin: 3},
		}}
	s := SpecFor(a, &a.Targets[0], "one", "", "manual", "")
	if s.Target != "prod1234" || s.Dir != "/opt/apps/site" || s.Command != "make prod" || s.EnvFile != "X=prod\n" || s.TimeoutMin != 9 {
		t.Errorf("spec of prod: %+v", s)
	}
	if got, want := fmt.Sprint(s.Env), "[{A app} {B prod} {C prod}]"; got != want {
		t.Errorf("env of prod: %s, want %s", got, want)
	}
	s = SpecFor(a, &a.Targets[1], "one", "", "manual", "")
	if s.Dir != "/opt/apps/site-staging" || s.EnvFile != "" || fmt.Sprint(s.Env) != "[{A app} {B app}]" {
		t.Errorf("spec of staging: %+v", s)
	}
	if !s.PausePeaks {
		t.Error("a deploy pauses peaks unless the target says otherwise")
	}
	a.Targets[1].PeaksWhileDeploying = true
	if SpecFor(a, &a.Targets[1], "one", "", "manual", "").PausePeaks {
		t.Error("the target keeps recording peaks")
	}
	if got := EnvFor(&store.App{}, &store.AppTarget{}); got != nil {
		t.Errorf("no variables: %v", got)
	}
	// Two targets on one server are told apart by their folder; a lone one is not.
	if d := SharedDir(a, &a.Targets[1]); d != "/opt/apps/site-staging" {
		t.Errorf("shared dir %q", d)
	}
	b := &store.App{Targets: []store.AppTarget{tg("s1", false), tg("s2", false)}}
	if d := SharedDir(b, &b.Targets[0]); d != "" {
		t.Errorf("a lone target named its folder %q", d)
	}
}

// TestOfTarget: a run belongs to its own target; one from before targets, to any.
func TestOfTarget(t *testing.T) {
	own, legacy := map[string]string{labelTarget: "prod1234"}, map[string]string{}
	if !ofTarget(own, "prod1234") || ofTarget(own, "stag1234") || !ofTarget(own, "") {
		t.Error("a labelled run")
	}
	if !ofTarget(legacy, "prod1234") || !ofTarget(legacy, "") {
		t.Error("a run from before targets")
	}
}

// TestTwoTargetsOnOneServer: with Parallel set, two folders of one app on one server
// deploy side by side, each with its own spec, queue and recorded state.
func TestTwoTargetsOnOneServer(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	repo, _ := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	prod, stag := tg("local", false), tg("local", false)
	prod.ID, stag.ID, stag.Dir = "prod1234", "stag1234", "/opt/apps/staging"
	app := store.App{ID: "two12345", Name: "site", Repo: repo, Branch: "master", Auth: "none", Parallel: true, Targets: []store.AppTarget{prod, stag}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)
	if n, err := m.Deploy("two12345", nil, shaA, "manual", "me"); err != nil || n != 2 {
		t.Fatalf("%d, %v", n, err)
	}
	waitFor(t, "both deploys", func() bool { return len(fs.specs()) == 2 })
	dirs := map[string]string{}
	for _, s := range fs.specs() {
		dirs[s.Target] = s.Dir
	}
	if dirs["prod1234"] != "/opt/apps/local" || dirs["stag1234"] != "/opt/apps/staging" {
		t.Fatalf("specs %v", dirs)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "both recorded", func() bool {
		snap := st.Snapshot()
		a := snap.App("two12345")
		return a.Target("prod1234").Deployed == shaA && a.Target("stag1234").Deployed == shaA
	})
}

func TestCheckEnv(t *testing.T) {
	ok := [][]EnvVar{nil, {{Name: "A", Value: ""}}, {{Name: "_x9", Value: "v"}, {Name: "NODE_ENV", Value: "production"}}}
	for _, v := range ok {
		if err := CheckEnv(v); err != nil {
			t.Errorf("%v: %v", v, err)
		}
	}
	bad := [][]EnvVar{{{Name: ""}}, {{Name: "9A"}}, {{Name: "A-B"}}, {{Name: "A B"}}, {{Name: "PATH"}}, {{Name: "home"}},
		{{Name: "MG_COMMIT"}}, {{Name: "GIT_SSH_COMMAND"}}, {{Name: "DOCKER_HOST"}}, {{Name: "A"}, {Name: "A"}},
		{{Name: "A", Value: "x\x00y"}}, {{Name: "A", Value: strings.Repeat("x", MaxEnvSize)}}}
	for _, v := range bad {
		if err := CheckEnv(v); err == nil {
			t.Errorf("%v: accepted", v)
		}
	}
}

func sign(secret, body string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(body))
	return "sha256=" + hex.EncodeToString(m.Sum(nil))
}

func TestWebhookVerify(t *testing.T) {
	body := `{"ref":"refs/heads/master","after":"` + shaA + `"}`
	h := http.Header{}
	h.Set("X-Hub-Signature-256", sign("s3cret", body))
	if err := VerifyWebhook("s3cret", h, []byte(body)); err != nil {
		t.Fatal(err)
	}
	if err := VerifyWebhook("other", h, []byte(body)); err == nil {
		t.Fatal("wrong secret accepted")
	}
	if err := VerifyWebhook("s3cret", http.Header{}, []byte(body)); err == nil {
		t.Fatal("unsigned accepted")
	}
	g := http.Header{}
	g.Set("X-Gitlab-Token", "s3cret")
	if err := VerifyWebhook("s3cret", g, []byte(body)); err != nil {
		t.Fatal(err)
	}
	gi := http.Header{}
	gi.Set("X-Gitea-Signature", strings.TrimPrefix(sign("s3cret", body), "sha256="))
	if err := VerifyWebhook("s3cret", gi, []byte(body)); err != nil {
		t.Fatal(err)
	}
}

func TestParsePush(t *testing.T) {
	h := http.Header{}
	h.Set("X-GitHub-Event", "push")
	p, ign, err := ParsePush(h, []byte(`{"ref":"refs/heads/master","after":"`+shaA+`","pusher":{"name":"magdy"},"head_commit":{"message":"Fix it\n\nmore"}}`))
	if err != nil || ign != "" || p.After != shaA || p.Pusher != "magdy" || p.Message != "Fix it" {
		t.Fatalf("%+v %q %v", p, ign, err)
	}
	h.Set("X-GitHub-Event", "ping")
	if _, ign, _ := ParsePush(h, []byte(`{}`)); !strings.Contains(ign, "ping") {
		t.Fatalf("ping: %q", ign)
	}
	h.Set("X-GitHub-Event", "push")
	p, _, _ = ParsePush(h, []byte(`{"ref":"refs/heads/master","after":"0000000000000000000000000000000000000000","deleted":true}`))
	if p == nil || !p.Deleted {
		t.Fatal("deletion not seen")
	}
	gl := http.Header{}
	gl.Set("X-Gitlab-Event", "Push Hook")
	p, _, err = ParsePush(gl, []byte(`{"ref":"refs/heads/main","after":"`+shaB+`","user_name":"Ann","commits":[{"id":"`+shaB+`","message":"GL\n"}]}`))
	if err != nil || p.Pusher != "Ann" || p.Message != "GL" {
		t.Fatalf("gitlab: %+v %v", p, err)
	}
}

// ---- the manager, against fake servers --------------------------------------------------

type fakeServers struct {
	mu      sync.Mutex
	started []Spec
	runs    map[string]*Run
	n       int
	checks  bool // knows the check that the app came up, as servers of this version
}

func (f *fakeServers) Name(s string) string { return s }

func (f *fakeServers) Call(ctx context.Context, server, method, path string, body, out any) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	switch {
	case method == http.MethodPost && path == "/deploys":
		s := body.(Spec)
		f.started = append(f.started, s)
		f.n++
		r := &Run{ID: "run" + strconv.Itoa(f.n) + "xx", App: s.App, Commit: s.Commit, State: StateRunning, Started: time.Now()}
		if f.checks {
			r.CheckUp = s.CheckUp
		}
		f.runs[r.ID] = r
		*out.(*Run) = *r
	case method == http.MethodGet && strings.HasPrefix(path, "/deploys/"):
		r := f.runs[strings.TrimPrefix(path, "/deploys/")]
		if r == nil {
			return &CallError{Status: 404, Msg: "gone"}
		}
		*out.(*Run) = *r
	}
	return nil
}

func (f *fakeServers) finish(state string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.runs {
		if r.State == StateRunning {
			r.State, r.Finished = state, time.Now()
			if state == StateFailed {
				r.Message = "exit 1"
			}
		}
	}
}

func (f *fakeServers) specs() []Spec {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]Spec(nil), f.started...)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for i := 0; i < 400; i++ {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", what)
}

// fakeGit is a git server whose master branch is at the commit set() last named.
func fakeGit(t *testing.T, tip string) (repo string, set func(string)) {
	var mu sync.Mutex
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cur := tip
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		io.WriteString(w, pkt("# service=git-upload-pack\n")+"0000"+pkt(cur+" refs/heads/master\x00caps\n")+"0000")
	}))
	t.Cleanup(srv.Close)
	return srv.URL + "/o/r.git", func(c string) { mu.Lock(); tip = c; mu.Unlock() }
}

func TestManagerWebhookDeploy(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	tipWait = 5 * time.Millisecond
	repo, setTip := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "app1abcd", Name: "site", Repo: repo, Branch: "master", Auth: "none",
		WebhookSecret: "s3cret",
		Targets:       []store.AppTarget{tg("local", true), tg("web2", false)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	var notes []string
	var nmu sync.Mutex
	m := NewManager(context.Background(), st, fs, func(server, msg string, ok bool) {
		nmu.Lock()
		notes = append(notes, msg)
		nmu.Unlock()
	})

	body := `{"ref":"refs/heads/master","after":"` + shaA + `","pusher":{"name":"magdy"}}`
	h := http.Header{}
	h.Set("X-GitHub-Event", "push")
	h.Set("X-Hub-Signature-256", sign("s3cret", body))
	code, msg := m.Webhook("app1abcd", h, []byte(body))
	if code != http.StatusAccepted || !strings.Contains(msg, "1 server") {
		t.Fatalf("%d %s", code, msg)
	}
	waitFor(t, "the deploy to start", func() bool { return len(fs.specs()) == 1 })
	if s := fs.specs()[0]; s.Commit != shaA || s.Trigger != "webhook" || s.User != "magdy" {
		t.Fatalf("spec %+v", s)
	}
	// A second push while the first runs is queued, not started in parallel. It
	// deploys the tip, read when its turn comes.
	setTip(shaB)
	body2 := `{"ref":"refs/heads/master","after":"` + shaB + `"}`
	h.Set("X-Hub-Signature-256", sign("s3cret", body2))
	m.Webhook("app1abcd", h, []byte(body2))
	if q := m.Queued("app1abcd", "local"); q != "latest" {
		t.Fatalf("queued %q", q)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "the queued deploy", func() bool { return len(fs.specs()) == 2 })
	if s := fs.specs()[1]; s.Commit != shaB {
		t.Fatalf("second deploy of %q", s.Commit)
	}
	fs.finish(StateFailed)
	waitFor(t, "the failure to be recorded", func() bool {
		snap := st.Snapshot()
		t := snap.App("app1abcd").Target("local")
		return t.Last != nil && t.Last.State == StateFailed
	})
	snap := st.Snapshot()
	tg := snap.App("app1abcd").Target("local")
	if tg.Deployed != shaA || snap.App("app1abcd").Head != shaB {
		t.Fatalf("deployed %s, head %s", tg.Deployed, snap.App("app1abcd").Head)
	}
	if snap.App("app1abcd").Target("web2").Last != nil {
		t.Fatal("the server without auto-deploy was deployed")
	}
	// The outcome is saved before anyone is told: the job ends after both.
	waitFor(t, "the deploys to finish", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.jobs) == 0
	})
	nmu.Lock()
	defer nmu.Unlock()
	if len(notes) != 2 || !strings.Contains(notes[0], "Deployed site (1111111)") || !strings.Contains(notes[1], "failed: exit 1") {
		t.Fatalf("notifications %q", notes)
	}

	// Pushes to other branches and bad signatures do nothing.
	other := `{"ref":"refs/heads/dev","after":"` + shaB + `"}`
	h.Set("X-Hub-Signature-256", sign("s3cret", other))
	if code, _ := m.Webhook("app1abcd", h, []byte(other)); code != http.StatusOK {
		t.Fatalf("other branch: %d", code)
	}
	h.Set("X-Hub-Signature-256", sign("wrong", body))
	if code, _ := m.Webhook("app1abcd", h, []byte(body)); code != http.StatusUnauthorized {
		t.Fatalf("bad signature: %d", code)
	}
	if len(fs.specs()) != 2 {
		t.Fatal("an ignored webhook started a deploy")
	}
}

// TestWebhookReplay sends a genuinely signed delivery again, later: it must never
// deploy the old commit it names, and a delivery ID already seen starts nothing.
func TestWebhookReplay(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	tipWait = 5 * time.Millisecond
	repo, _ := fakeGit(t, shaB) // the branch has moved on to B
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "app1abcd", Name: "site", Repo: repo, Branch: "master", Auth: "none",
		WebhookSecret: "s3cret",
		Targets:       []store.AppTarget{tg("local", true)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)

	old := `{"ref":"refs/heads/master","after":"` + shaA + `"}` // a captured push of A
	h := http.Header{}
	h.Set("X-GitHub-Event", "push")
	h.Set("X-GitHub-Delivery", "72d3162e-cc78-11e3-81ab-4c9367dc0958")
	h.Set("X-Hub-Signature-256", sign("s3cret", old))
	if code, msg := m.Webhook("app1abcd", h, []byte(old)); code != http.StatusAccepted {
		t.Fatalf("%d %s", code, msg)
	}
	waitFor(t, "the deploy to start", func() bool { return len(fs.specs()) == 1 })
	if c := fs.specs()[0].Commit; c != shaB {
		t.Fatalf("a replayed webhook deployed %q, not the tip %s", c, shaB)
	}
	fs.finish(StateSucceeded)

	code, msg := m.Webhook("app1abcd", h, []byte(old))
	if code != http.StatusOK || !strings.Contains(msg, "received before") {
		t.Fatalf("the same delivery again: %d %s", code, msg)
	}
	// Remembered per app: another app may get a delivery with the same ID.
	if !m.firstDelivery("other123", DeliveryID(h)) {
		t.Fatal("delivery IDs leak between apps")
	}
	time.Sleep(100 * time.Millisecond)
	if n := len(fs.specs()); n != 1 {
		t.Fatalf("%d deploys", n)
	}
}

// TestWebhookWaitsForTip: a git host may answer from a replica a moment behind the
// push. The deploy waits for the pushed commit instead of deploying the old tip.
func TestWebhookWaitsForTip(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	tipWait = 40 * time.Millisecond
	defer func() { tipWait = 5 * time.Millisecond }()
	repo, setTip := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "app1abcd", Name: "site", Repo: repo, Branch: "master", Auth: "none",
		WebhookSecret: "s3cret",
		Targets:       []store.AppTarget{tg("local", true)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)
	go func() { time.Sleep(15 * time.Millisecond); setTip(shaB) }()
	body := `{"ref":"refs/heads/master","after":"` + shaB + `"}`
	h := http.Header{}
	h.Set("X-Hub-Signature-256", sign("s3cret", body))
	m.Webhook("app1abcd", h, []byte(body))
	waitFor(t, "the deploy to start", func() bool { return len(fs.specs()) == 1 })
	if c := fs.specs()[0].Commit; c != shaB {
		t.Fatalf("deployed %q before the tip caught up", c)
	}
}

func TestDeliveryMemoryBounded(t *testing.T) {
	m := NewManager(context.Background(), nil, nil, nil)
	for i := 0; i < maxDeliveries+50; i++ {
		m.firstDelivery("app1abcd", "X-GitHub-Delivery:"+strconv.Itoa(i))
	}
	if n := len(m.deliveries); n > maxDeliveries {
		t.Fatalf("%d deliveries remembered", n)
	}
	if m.firstDelivery("app1abcd", "") != true {
		t.Fatal("a delivery without an ID was refused")
	}
}

func base64Decoder(s string) io.Reader {
	return base64.NewDecoder(base64.StdEncoding, strings.NewReader(s))
}

func TestManagerPoll(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	var mu sync.Mutex
	tip := shaA
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		cur := tip
		mu.Unlock()
		w.Header().Set("Content-Type", "application/x-git-upload-pack-advertisement")
		io.WriteString(w, pkt("# service=git-upload-pack\n")+"0000"+pkt(cur+" refs/heads/master\x00caps\n")+"0000")
	}))
	defer srv.Close()
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "poll1234", Name: "api", Repo: srv.URL + "/o/r.git", Branch: "master", Auth: "none",
		Poll: true, PollMinutes: 1,
		Targets: []store.AppTarget{tg("local", true), tg("web2", false)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := NewManager(context.Background(), st, fs, nil)

	m.poll(context.Background(), "poll1234")
	if snap := st.Snapshot(); snap.App("poll1234").Head != shaA || len(fs.specs()) != 0 {
		t.Fatalf("first poll: head %q, %d deploys", snap.App("poll1234").Head, len(fs.specs()))
	}
	m.poll(context.Background(), "poll1234") // no change: nothing to do
	mu.Lock()
	tip = shaB
	mu.Unlock()
	m.poll(context.Background(), "poll1234")
	waitFor(t, "the polled deploy", func() bool { return len(fs.specs()) == 1 })
	if s := fs.specs()[0]; s.Commit != shaB || s.Trigger != "poll" {
		t.Fatalf("spec %+v", s)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "the deploy to be recorded", func() bool {
		snap := st.Snapshot()
		return snap.App("poll1234").Target("local").Deployed == shaB
	})
	if snap := st.Snapshot(); snap.App("poll1234").Target("web2").Last != nil {
		t.Fatal("the server without auto-deploy was deployed")
	}
}

// newTestManager runs a manager until the test ends, then stops it and waits for its
// jobs to end, so none is left reading the package's timings while the next test
// changes them.
func newTestManager(t *testing.T, st *store.Store, c Caller) *Manager {
	ctx, cancel := context.WithCancel(context.Background())
	m := NewManager(ctx, st, c, nil)
	t.Cleanup(func() {
		cancel()
		waitFor(t, "the manager to stop", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.jobs) == 0
		})
	})
	return m
}

// Code is deployed only over encrypted protocols, and the deploy command gets none of
// git's credentials.
func TestEncryptedFetchAndNoCredentialsForCommand(t *testing.T) {
	for repo, ok := range map[string]bool{"http://git.example.com/o/r.git": false, "https://git.example.com/o/r.git": true} {
		r, err := ParseRemote(repo)
		if err != nil {
			t.Fatal(err)
		}
		if err := CheckAccess(r, "none"); (err == nil) != ok {
			t.Errorf("%s: %v", repo, err)
		}
	}
	unset := strings.Index(runScript, "unset GIT_CONFIG_COUNT GIT_CONFIG_KEY_0 GIT_CONFIG_VALUE_0 GIT_SSH_COMMAND")
	if unset < strings.Index(runScript, "git submodule update") || unset > strings.Index(runScript, "/mg-deploy/command.sh") {
		t.Error("git's credentials must be unset after the last fetch and before the command")
	}
	if !strings.Contains(runScript, "[ -L .git ]") {
		t.Error("runScript must handle broken .git symlinks")
	}
	if !strings.Contains(runScript, `git remote set-url origin "$MG_REPO" 2>/dev/null || git remote add origin "$MG_REPO"`) {
		t.Error("runScript must fall back to git remote add when origin is absent")
	}
}

// TestManagerRecoveryNotification verifies that a manual deploy succeeding after a
// failed deploy sends a recovery notification, while consecutive manual successes do not.
func TestManagerRecoveryNotification(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	tipWait = 5 * time.Millisecond
	repo, _ := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "rec12345", Name: "api", Repo: repo, Branch: "master", Auth: "none",

		Targets: []store.AppTarget{tg("local", false)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	var mu sync.Mutex
	var notes []string
	ctx, cancel := context.WithCancel(context.Background())
	m := NewManager(ctx, st, fs, func(server, msg string, ok bool) {
		mu.Lock()
		notes = append(notes, fmt.Sprintf("%v:%s", ok, msg))
		mu.Unlock()
	})
	t.Cleanup(func() {
		cancel()
		waitFor(t, "manager stop", func() bool {
			m.mu.Lock()
			defer m.mu.Unlock()
			return len(m.jobs) == 0
		})
	})

	// 1. Manual deploy fails -> failure alert.
	if _, err := m.Deploy("rec12345", []string{"local"}, shaA, "manual", "admin"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "first deploy", func() bool { return len(fs.specs()) == 1 })
	fs.finish(StateFailed)
	waitFor(t, "failure recorded", func() bool {
		snap := st.Snapshot()
		l := snap.App("rec12345").Target("local").Last
		return l != nil && l.State == StateFailed
	})

	// 2. Manual deploy succeeds -> recovery notification must fire.
	if _, err := m.Deploy("rec12345", []string{"local"}, shaA, "manual", "admin"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "second deploy", func() bool { return len(fs.specs()) == 2 })
	fs.finish(StateSucceeded)
	waitFor(t, "recovery recorded", func() bool {
		snap := st.Snapshot()
		l := snap.App("rec12345").Target("local").Last
		return l != nil && l.State == StateSucceeded
	})

	// 3. Another manual deploy succeeds -> no extra notification.
	if _, err := m.Deploy("rec12345", []string{"local"}, shaA, "manual", "admin"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "third deploy", func() bool { return len(fs.specs()) == 3 })
	fs.finish(StateSucceeded)
	waitFor(t, "third deploy finished", func() bool {
		m.mu.Lock()
		defer m.mu.Unlock()
		return len(m.jobs) == 0
	})

	mu.Lock()
	defer mu.Unlock()
	if len(notes) != 2 || !strings.HasPrefix(notes[0], "false:") || !strings.HasPrefix(notes[1], "true:Deployed api") {
		t.Fatalf("notifications = %q, want [failure, recovery]", notes)
	}
}

// TestWebhookReplayDoesNotRegressHead ensures a replayed webhook naming an old commit
// never overwrites app.Head with that old commit and therefore does not trigger a
// duplicate deploy on the next poll cycle.
func TestWebhookReplayDoesNotRegressHead(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	tipWait = 5 * time.Millisecond
	repo, _ := fakeGit(t, shaB)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "rep12345", Name: "site", Repo: repo, Branch: "master", Auth: "none",
		WebhookSecret: "s3cret",
		Poll:          true, PollMinutes: 1, Head: shaB,
		Targets: []store.AppTarget{tg("local", true)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)

	old := `{"ref":"refs/heads/master","after":"` + shaA + `"}`
	h := http.Header{}
	h.Set("X-GitHub-Event", "push")
	h.Set("X-Hub-Signature-256", sign("s3cret", old))
	if code, msg := m.Webhook("rep12345", h, []byte(old)); code != http.StatusAccepted {
		t.Fatalf("%d %s", code, msg)
	}
	waitFor(t, "replay deploy", func() bool { return len(fs.specs()) == 1 })
	fs.finish(StateSucceeded)
	waitFor(t, "replay deploy finished", func() bool {
		snap := st.Snapshot()
		l := snap.App("rep12345").Target("local").Last
		return l != nil && l.State == StateSucceeded
	})
	snap := st.Snapshot()
	if head := snap.App("rep12345").Head; head != shaB {
		t.Fatalf("Head regressed to %q, want %q", head, shaB)
	}
	m.poll(context.Background(), "rep12345")
	time.Sleep(50 * time.Millisecond)
	if len(fs.specs()) != 1 {
		t.Fatalf("poll triggered an extra deploy after webhook replay: %d specs", len(fs.specs()))
	}
}

func TestDropServerClearsQueue(t *testing.T) {
	m := NewManager(context.Background(), nil, nil, nil)
	m.jobs[key("app1", "t1")] = &job{server: "srv1", next: &request{Commit: shaA}}
	m.jobs[key("app2", "t2")] = &job{server: "srv1", next: &request{Commit: shaB}}
	m.jobs[key("app1", "t3")] = &job{server: "srv2", next: &request{Commit: shaA}}

	m.DropServer("srv1")
	if m.Queued("app1", "t1") != "" || m.Queued("app2", "t2") != "" {
		t.Fatal("queued deploys for removed server were not cleared")
	}
	if m.Queued("app1", "t3") != shaA {
		t.Fatal("queued deploy for another server was affected")
	}
}

// TestManualDeployKeepsPolledCommit ensures deploying by hand to one server does not
// mark the commit as seen, so the poller still deploys it to the auto servers.
func TestManualDeployKeepsPolledCommit(t *testing.T) {
	watchEvery = 20 * time.Millisecond
	repo, setTip := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "man12345", Name: "api", Repo: repo, Branch: "master", Auth: "none",
		Poll: true, PollMinutes: 1,
		Targets: []store.AppTarget{tg("prod", true), tg("staging", false)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)

	m.poll(context.Background(), "man12345")
	setTip(shaB)
	if _, err := m.Deploy("man12345", []string{"staging"}, "", "manual", "me"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the manual deploy", func() bool { return len(fs.specs()) == 1 })
	m.poll(context.Background(), "man12345")
	waitFor(t, "the polled deploy", func() bool { return len(fs.specs()) == 2 })
	if s := fs.specs()[1]; s.Server != "prod" || s.Commit != shaB || s.Trigger != "poll" {
		t.Fatalf("spec %+v", s)
	}
}

// TestAutoPaused: with the app's auto-deploy off, neither a push nor a new commit
// found by polling deploys anything, while polling still follows the branch, so
// turning it back on deploys only what is pushed after that.
func TestAutoPaused(t *testing.T) {
	const shaC = "3333333333333333333333333333333333333333"
	watchEvery = 20 * time.Millisecond
	tipWait = 5 * time.Millisecond
	repo, setTip := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	app := store.App{ID: "paus1234", Name: "site", Repo: repo, Branch: "master", Auth: "none",
		WebhookSecret: "s3cret", Poll: true, PollMinutes: 1, AutoPaused: true,
		Targets: []store.AppTarget{tg("local", true), tg("web2", false)}}
	_ = st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil })
	fs := &fakeServers{runs: map[string]*Run{}}
	m := newTestManager(t, st, fs)

	body := `{"ref":"refs/heads/master","after":"` + shaA + `"}`
	h := http.Header{}
	h.Set("X-GitHub-Event", "push")
	h.Set("X-Hub-Signature-256", sign("s3cret", body))
	if code, msg := m.Webhook("paus1234", h, []byte(body)); code != http.StatusOK || !strings.Contains(msg, "auto-deploy is turned off") {
		t.Fatalf("paused webhook: %d %s", code, msg)
	}
	m.poll(context.Background(), "paus1234")
	setTip(shaB)
	m.poll(context.Background(), "paus1234")
	time.Sleep(100 * time.Millisecond)
	if n := len(fs.specs()); n != 0 {
		t.Fatalf("paused app deployed %d times", n)
	}
	if snap := st.Snapshot(); snap.App("paus1234").Head != shaB {
		t.Fatalf("a paused app's tip is not followed: head %q", snap.App("paus1234").Head)
	}

	_ = st.Update(func(s *store.State) error { s.App("paus1234").AutoPaused = false; return nil })
	m.poll(context.Background(), "paus1234") // the tip did not move while it was off
	time.Sleep(100 * time.Millisecond)
	if n := len(fs.specs()); n != 0 {
		t.Fatalf("turning auto-deploy on deployed a commit pushed while it was off (%d deploys)", n)
	}
	setTip(shaC)
	m.poll(context.Background(), "paus1234")
	waitFor(t, "the polled deploy", func() bool { return len(fs.specs()) == 1 })
	if s := fs.specs()[0]; s.Commit != shaC || s.Target != "local" {
		t.Fatalf("spec %+v", s)
	}
	fs.finish(StateSucceeded)
}

// oneByOne is an app with the copies c1, c2 and c3 on one server and "web2" on another.
func oneByOne(t *testing.T) (*store.Store, *fakeServers, func(id string) store.AppRunRef) {
	t.Helper()
	watchEvery = 10 * time.Millisecond
	repo, _ := fakeGit(t, shaA)
	st, err := store.Open(filepath.Join(t.TempDir(), "state.json"))
	if err != nil {
		t.Fatal(err)
	}
	var list []store.AppTarget
	for _, id := range []string{"c1", "c2", "c3"} {
		c := tg("local", true)
		c.ID, c.Dir = id, "/opt/apps/"+id
		list = append(list, c)
	}
	app := store.App{ID: "seq12345", Name: "site", Repo: repo, Branch: "master", Auth: "none", Targets: append(list, tg("web2", true))}
	if err := st.Update(func(s *store.State) error { s.Apps = []store.App{app}; return nil }); err != nil {
		t.Fatal(err)
	}
	return st, &fakeServers{runs: map[string]*Run{}}, func(id string) store.AppRunRef {
		snap := st.Snapshot()
		if l := snap.App("seq12345").Target(id).Last; l != nil {
			return *l
		}
		return store.AppRunRef{}
	}
}

func started(fs *fakeServers) string {
	var ids []string
	for _, s := range fs.specs() {
		ids = append(ids, s.Target)
	}
	return strings.Join(ids, " ")
}

// TestOneByOne: by default the copies on one server deploy in order, each after the one
// before it ended, failed or not. Another server does not wait for them.
func TestOneByOne(t *testing.T) {
	st, fs, last := oneByOne(t)
	m := newTestManager(t, st, fs)
	if _, err := m.Deploy("seq12345", nil, shaA, "manual", "me"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the first copy and the other server", func() bool {
		return len(fs.specs()) == 2 && last("c2").State == StateWaiting && last("c3").State == StateWaiting
	})
	if s := started(fs); !strings.Contains(s, "c1") || !strings.Contains(s, "web2") {
		t.Fatalf("started %s", s)
	}
	time.Sleep(50 * time.Millisecond)
	if n := len(fs.specs()); n != 2 {
		t.Fatalf("%d deploys started before the first ended", n)
	}
	fs.finish(StateFailed)
	waitFor(t, "the second copy", func() bool { return len(fs.specs()) == 3 })
	if s := started(fs); !strings.HasSuffix(s, " c2") || last("c3").State != StateWaiting {
		t.Fatalf("started %s, c3 %+v", s, last("c3"))
	}
	fs.finish(StateSucceeded)
	waitFor(t, "the third copy", func() bool { return strings.HasSuffix(started(fs), " c3") })
	fs.finish(StateSucceeded)
	waitFor(t, "the end", func() bool { return last("c3").State == StateSucceeded })
	waitFor(t, "the lanes to clear", func() bool { m.mu.Lock(); defer m.mu.Unlock(); return len(m.lanes) == 0 })
}

// TestOneByOneCancelAndReplace: a waiting copy can be canceled, which lets the ones
// behind it go in order, and a newer request replaces the one that waits.
func TestOneByOneCancelAndReplace(t *testing.T) {
	st, fs, last := oneByOne(t)
	m := newTestManager(t, st, fs)
	copies := []string{"c1", "c2", "c3"}
	if _, err := m.Deploy("seq12345", copies, shaA, "manual", "me"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "two to wait", func() bool {
		return len(fs.specs()) == 1 && last("c2").State == StateWaiting && last("c3").State == StateWaiting
	})
	if err := m.Cancel(context.Background(), "seq12345", "c2"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the cancel", func() bool { return last("c2").State == StateCanceled })
	if _, err := m.Deploy("seq12345", []string{"c3"}, shaB, "manual", "me"); err != nil {
		t.Fatal(err)
	}
	if s := started(fs); s != "c1" {
		t.Fatalf("started %s: a cancel must not let c3 pass c1", s)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "c3", func() bool { return len(fs.specs()) == 2 })
	if s := fs.specs()[1]; s.Target != "c3" || s.Commit != shaB {
		t.Fatalf("spec %+v", s)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "the end", func() bool { return last("c3").State == StateSucceeded })
	time.Sleep(30 * time.Millisecond)
	if s := started(fs); s != "c1 c3" {
		t.Fatalf("started %s", s)
	}
}

// TestOneByOneResume: after a restart of the core, a waiting copy still deploys, after
// the one that was running.
func TestOneByOneResume(t *testing.T) {
	st, fs, last := oneByOne(t)
	fs.runs["old1"] = &Run{ID: "old1", Commit: shaA, State: StateRunning}
	_ = st.Update(func(s *store.State) error {
		a := s.App("seq12345")
		a.Target("c1").Last = &store.AppRunRef{State: StateWaiting, Commit: shaA, Trigger: "webhook"}
		a.Target("c2").Last = &store.AppRunRef{ID: "old1", State: StateRunning, Commit: shaA}
		return nil
	})
	m := newTestManager(t, st, fs)
	m.Resume()
	time.Sleep(50 * time.Millisecond)
	if n := len(fs.specs()); n != 0 {
		t.Fatalf("%d started while the old run goes on", n)
	}
	fs.finish(StateSucceeded)
	waitFor(t, "the waiting copy", func() bool { return started(fs) == "c1" })
	fs.finish(StateSucceeded)
	waitFor(t, "the end", func() bool { return last("c1").State == StateSucceeded && last("c2").State == StateSucceeded })
}
