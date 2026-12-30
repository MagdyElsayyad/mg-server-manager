package dns01

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"servergate/internal/dns01/fakedns"
)

func fake(t *testing.T, zones ...string) *fakedns.Server {
	f := fakedns.New(t, zones...)
	old := CloudflareAPI
	CloudflareAPI = f.URL
	t.Cleanup(func() { CloudflareAPI = old })
	return f
}

func TestZonePagingAndLongestMatch(t *testing.T) {
	var zones []string
	for i := range 119 {
		zones = append(zones, fmt.Sprintf("site%d.example", i))
	}
	zones = append(zones, "example.com", "dev.example.com", "notexample.com") // on the third page
	f := fake(t, zones...)
	cf := NewCloudflare(fakedns.Token, "me")
	for name, want := range map[string]string{
		"example.com":         "example.com",
		"*.example.com":       "example.com",
		"a.b.example.com":     "example.com",
		"*.dev.example.com":   "dev.example.com",
		"xdev.example.com":    "example.com",
		"www.site7.example":   "site7.example",
		"other.org":           "",
		"myexample.com":       "",
		"example.com.site.io": "",
	} {
		z, err := cf.Zone(context.Background(), name)
		if z.Name != want || (err == nil) != (want != "") {
			t.Errorf("%s: zone %q, %v", name, z.Name, err)
		}
	}
	if n := len(f.Log()); n != 3 {
		t.Errorf("%d calls for three pages: %v", n, f.Log())
	}
}

func TestRecords(t *testing.T) {
	f := fake(t, "example.com")
	other := fakedns.Record{ID: "x1", Type: "TXT", Name: "_acme-challenge.example.com", Content: `"theirs"`, Zone: "example.com", Comment: "mg-server-gate acme-challenge someone-else"}
	f.Put(other)
	f.Put(fakedns.Record{ID: "x2", Type: "TXT", Name: "example.com", Content: `"v=spf1 -all"`, Zone: "example.com"})
	// Same mark, but not a challenge: the user copied the comment.
	f.Put(fakedns.Record{ID: "x3", Type: "TXT", Name: "note.example.com", Content: `"n"`, Zone: "example.com", Comment: "mg-server-gate acme-challenge me"})

	ctx, cf := context.Background(), NewCloudflare(fakedns.Token, "me")
	z, err := cf.Zone(ctx, "*.example.com")
	if err != nil {
		t.Fatal(err)
	}
	one, err := cf.Add(ctx, z, "_acme-challenge.example.com", "one")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := cf.Add(ctx, z, "_acme-challenge.example.com", "two"); err != nil {
		t.Fatal(err)
	}
	if got := f.TXT("_acme-challenge.example.com"); !slices.Equal(got, []string{"theirs", "one", "two"}) {
		t.Fatalf("values %v", got)
	}
	if err := cf.Remove(ctx, one); err != nil {
		t.Fatal(err)
	}
	if got := f.TXT("_acme-challenge.example.com"); !slices.Equal(got, []string{"theirs", "two"}) {
		t.Fatalf("after one was removed: %v", got)
	}
	if err := cf.Sweep(ctx, z); err != nil { // "two" was left by a run that was cut off
		t.Fatal(err)
	}
	var ids []string
	for _, r := range f.Records() {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"x1", "x2", "x3"}) {
		t.Fatalf("left after the sweep: %v", ids)
	}
}

// TestSweepChecksTheOwner: with a filter the API ignores, the records of another server,
// and any that are no challenge, must stay.
func TestSweepChecksTheOwner(t *testing.T) {
	f := fake(t, "example.com")
	f.IgnoreFilters()
	const name, mine = "_acme-challenge.example.com", "mg-server-gate acme-challenge me"
	for _, r := range []fakedns.Record{
		{ID: "mine", Type: "TXT", Name: name, Comment: mine},
		{ID: "peer", Type: "TXT", Name: name, Comment: "mg-server-gate acme-challenge someone-else"},
		{ID: "none", Type: "TXT", Name: name},
		{ID: "host", Type: "A", Name: "www.example.com", Comment: mine},
	} {
		r.Zone = "example.com"
		f.Put(r)
	}
	if err := NewCloudflare(fakedns.Token, "me").Sweep(context.Background(), Zone{ID: "z-example.com", Name: "example.com"}); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, r := range f.Records() {
		ids = append(ids, r.ID)
	}
	if !slices.Equal(ids, []string{"peer", "none", "host"}) {
		t.Fatalf("left after the sweep: %v", ids)
	}
}

// TestErrorsHideTheToken: the fake repeats the token in its answer, and Go puts the
// address in the errors of a failed call.
func TestErrorsHideTheToken(t *testing.T) {
	f := fake(t, "example.com")
	bad := strings.Repeat("s3cret", 6)
	_, err := NewCloudflare(bad, "me").Check(context.Background(), nil)
	if err == nil || strings.Contains(err.Error(), "s3cret") || !strings.Contains(err.Error(), "DNS > Edit") {
		t.Errorf("refused token: %v", err)
	}
	f.Fail(func(_, path string) int {
		if strings.HasSuffix(path, "dns_records") {
			return 403
		}
		return 0
	})
	if _, err := NewCloudflare(fakedns.Token, "me").Check(context.Background(), []string{"example.com"}); err == nil || !strings.Contains(err.Error(), "refused") {
		t.Errorf("a token without DNS access: %v", err)
	}
	// What Cloudflare really answers to a token that was not copied whole.
	short := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":6003,"message":"Invalid request headers"}],"result":null}`))
	}))
	defer short.Close()
	CloudflareAPI = short.URL
	if _, err := NewCloudflare(fakedns.Token, "me").Check(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "copied whole") {
		t.Errorf("a token that was cut off: %v", err)
	}
	CloudflareAPI = f.URL
	f.Fail(func(string, string) int { return 429 })
	if _, err := NewCloudflare(fakedns.Token, "me").Check(context.Background(), nil); err == nil || !strings.Contains(err.Error(), "few minutes") {
		t.Errorf("too many requests: %v", err)
	}
	CloudflareAPI = "http://127.0.0.1:1/" + bad
	if _, err := NewCloudflare(bad, "me").Check(context.Background(), nil); err == nil || strings.Contains(err.Error(), "s3cret") {
		t.Errorf("no connection: %v", err)
	}
}

func TestCheck(t *testing.T) {
	fake(t, "example.com", "example.net")
	cf := NewCloudflare(fakedns.Token, "")
	got, err := cf.Check(context.Background(), []string{"*.example.com"})
	if err != nil || !slices.Equal(got, []string{"example.com", "example.net"}) {
		t.Errorf("%v, %v", got, err)
	}
	if _, err := cf.Check(context.Background(), []string{"app.example.org"}); err == nil || !strings.Contains(err.Error(), "app.example.org") {
		t.Errorf("a zone it cannot see: %v", err)
	}
	fake(t)
	if _, err := NewCloudflare(fakedns.Token, "").Check(context.Background(), nil); err == nil {
		t.Error("a token without zones was accepted")
	}
}

func TestValidToken(t *testing.T) {
	for s, want := range map[string]bool{fakedns.Token: true, "short": false, "": false,
		strings.Repeat("a", 30) + "\r\nX-Evil: 1": false, strings.Repeat("a", 30) + " b": false} {
		if ValidToken(s) != want {
			t.Errorf("%q: %v", s, !want)
		}
	}
}

func TestWait(t *testing.T) {
	f := fakedns.New(t, "example.com")
	const name = "_acme-challenge.example.com"
	add := func(v string) Record {
		f.Put(fakedns.Record{ID: v, Type: "TXT", Name: name, Content: `"` + v + `"`, Zone: "example.com"})
		return Record{Zone: Zone{ID: "z", Name: "example.com"}, Name: name, Value: v}
	}
	w := Waiter{Max: 10 * time.Second, Every: time.Millisecond, Servers: func(context.Context, Zone) []string { return []string{f.DNS} }}
	recs := []Record{add("one"), add("two")}
	f.Hide(3)
	if err := w.Wait(context.Background(), recs); err != nil {
		t.Fatal(err)
	}

	// One of two values is not enough, and the wait ends.
	w.Max = 100 * time.Millisecond
	missing := Record{Zone: recs[0].Zone, Name: name, Value: "three"}
	if err := w.Wait(context.Background(), append(recs, missing)); !errors.Is(err, errNotVisible) {
		t.Fatalf("a missing value: %v", err)
	}
	w.Servers = func(context.Context, Zone) []string { return nil }
	if err := w.Wait(context.Background(), recs); !errors.Is(err, errNoServers) {
		t.Fatalf("no name servers: %v", err)
	}
}
