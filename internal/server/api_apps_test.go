package server

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"servergate/internal/deploy"
	"servergate/internal/fleet"
	"servergate/internal/store"
)

func TestAppEnvSecrets(t *testing.T) {
	a := &store.App{Auth: "none", Env: []store.AppEnv{
		{Name: "PUBLIC", Value: "1"},
		{Name: "TOKEN", Value: "s3cret", Secret: true},
		{Name: "OLD", Value: "gone", Secret: true},
	}, Targets: []store.AppTarget{{ID: "t1", Server: fleet.LocalID, Dir: "/opt/apps/a", Env: []store.AppEnv{
		{Name: "TOKEN", Value: "local-s3cret", Secret: true},
		{Name: "ONLY_HERE", Value: "x"},
	}}}}
	s := &Server{apps: deploy.NewManager(context.Background(), nil, nil, nil)}
	v := s.appView(&store.State{}, *a)
	for _, e := range v.Env {
		if e.Name == "TOKEN" && (e.Value != "" || !e.Set) {
			t.Errorf("the view shows a secret, or not that it is set: %+v", e)
		}
		if e.Name == "PUBLIC" && e.Value != "1" {
			t.Errorf("the view hides a plain value: %+v", e)
		}
	}
	b, _ := json.Marshal(v)
	if strings.Contains(string(b), "s3cret") {
		t.Errorf("a secret reaches the panel: %s", b)
	}
	if len(v.Targets) != 1 || len(v.Targets[0].Env) != 2 || !v.Targets[0].Env[0].Set {
		t.Errorf("server variables missing from the view: %+v", v.Targets)
	}

	in := appInput{Auth: "none", Env: []envInput{
		{Name: "PUBLIC", Value: "2"},
		{Name: "TOKEN", Value: "", Secret: true}, // unchanged in the panel
		{Name: "OLD", Value: "", Secret: false},  // no longer secret: not revealed, cleared
		{Name: "NEW", Value: "fresh", Secret: true},
	}}
	if err := in.apply(a); err != nil {
		t.Fatal(err)
	}
	want := map[string]string{"PUBLIC": "2", "TOKEN": "s3cret", "OLD": "", "NEW": "fresh"}
	if len(a.Env) != len(want) {
		t.Fatalf("env: %+v", a.Env)
	}
	for _, e := range a.Env {
		if e.Value != want[e.Name] {
			t.Errorf("%s = %q, want %q", e.Name, e.Value, want[e.Name])
		}
	}
	if len(a.Targets) != 1 {
		t.Fatal("changing the app changed its targets")
	}

	ti := targetInput{Server: fleet.LocalID, Dir: "/opt/apps/a", EnvFile: "A=local\r\n",
		Env: []envInput{{Name: "TOKEN", Secret: true}, {Name: "EXTRA", Value: "y"}}}
	if err := ti.check(&store.State{Apps: []store.App{*a}}, "", "t1"); err != nil {
		t.Fatal(err)
	}
	if err := ti.apply(a, &a.Targets[0]); err != nil {
		t.Fatal(err)
	}
	tg := &a.Targets[0]
	if tg.EnvFile != "A=local\n" || tg.Command != deploy.DefaultCommand || tg.TimeoutMin != deploy.DefaultTimeout {
		t.Errorf("target defaults: %+v", tg)
	}
	// The target keeps its own secret, not the app's, and ONLY_HERE was removed.
	if s := fmtEnv(deploy.EnvFor(a, tg)); s != "PUBLIC=2 TOKEN=local-s3cret OLD= NEW=fresh EXTRA=y" {
		t.Errorf("deploy env of the target: %s", s)
	}
}

func fmtEnv(l []deploy.EnvVar) string {
	var p []string
	for _, e := range l {
		p = append(p, e.Name+"="+e.Value)
	}
	return strings.Join(p, " ")
}

// TestTargetFolders: a server may hold an app in several folders, but one folder of
// one server holds one checkout, of whichever app.
func TestTargetFolders(t *testing.T) {
	snap := &store.State{
		Servers: []store.Agent{{ID: "web2", Name: "web2"}},
		Apps: []store.App{
			{ID: "shop", Name: "shop", Targets: []store.AppTarget{{ID: "s1", Server: fleet.LocalID, Dir: "/opt/apps/shop"}}},
			{ID: "blog", Name: "blog", Targets: []store.AppTarget{{ID: "b1", Server: fleet.LocalID, Dir: "/opt/apps/blog"}}},
		},
	}
	cases := []struct {
		name, app, self, server, dir, err string
	}{
		{"same server, another folder", "shop", "", fleet.LocalID, "/opt/apps/shop-staging", ""},
		{"same folder, another server", "shop", "", "web2", "/opt/apps/shop", ""},
		{"same server and folder twice", "shop", "", fleet.LocalID, "/opt/apps/shop", "already deployed to /opt/apps/shop"},
		{"another app's folder", "shop", "", fleet.LocalID, "/opt/apps/blog", "the app blog already lives"},
		{"a target keeps its own folder", "shop", "s1", fleet.LocalID, "/opt/apps/shop", ""},
		{"unknown server", "shop", "", "nope", "/opt/apps/x", "choose a server"},
		{"system folder", "shop", "", fleet.LocalID, "/etc/x", "system folder"},
	}
	for _, c := range cases {
		in := targetInput{Server: c.server, Dir: c.dir}
		err := in.check(snap, c.app, c.self)
		if c.err == "" && err != nil || c.err != "" && (err == nil || !strings.Contains(err.Error(), c.err)) {
			t.Errorf("%s: %v, want %q", c.name, err, c.err)
		}
	}
}

func TestAppCopy(t *testing.T) {
	src := &store.App{ID: "src", Repo: "https://github.com/o/r.git", Auth: "token", Token: "tok", KeyPriv: "priv",
		Env:     []store.AppEnv{{Name: "KEY", Value: "s3cret", Secret: true}},
		Targets: []store.AppTarget{{ID: "t1", Server: fleet.LocalID, Dir: "/opt/apps/a", Deployed: "abc"}}}
	in := appInput{Name: "copy", Repo: src.Repo, Auth: "token", Env: []envInput{{Name: "KEY", Secret: true}}}
	a := &store.App{}
	seedCopy(a, src, in.Repo)
	if err := in.apply(a); err != nil {
		t.Fatal(err)
	}
	if a.Token != "tok" || a.Env[0].Value != "s3cret" || a.KeyPriv != "priv" {
		t.Errorf("secrets not copied: %+v", a)
	}
	// Copied into the same folders, the copy would overwrite the original.
	if len(a.Targets) != 0 {
		t.Errorf("targets copied: %+v", a.Targets)
	}
	// Another host: neither the token nor the key goes there.
	b := &store.App{}
	seedCopy(b, src, "https://gitlab.com/o/r.git")
	if b.Token != "" || b.KeyPriv != "" {
		t.Errorf("secrets sent to another host: %+v", b)
	}
}
