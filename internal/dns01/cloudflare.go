package dns01

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"time"
)

// CloudflareAPI is where Cloudflare's API answers; tests point it at a fake.
var CloudflareAPI = "https://api.cloudflare.com/client/v4"

const (
	recordTTL = 60   // seconds, the shortest every plan allows
	maxPages  = 100  // of 50 zones
	badHeader = 6003 // Cloudflare's code for a token of the wrong length, sent with HTTP 400
	needs     = "It needs the permissions Zone > Zone > Read and Zone > DNS > Edit"
)

var tokenRe = regexp.MustCompile(`^[A-Za-z0-9_-]{20,200}$`)

// ValidToken reports whether s looks like a Cloudflare API token.
func ValidToken(s string) bool { return tokenRe.MatchString(s) }

// Cloudflare is the Provider for zones hosted at Cloudflare. Use a new one per
// certificate: it remembers the zones it has read.
type Cloudflare struct {
	token   string
	comment string
	hc      *http.Client
	zones   []Zone
}

// NewCloudflare returns a client for an API token. owner tells this server's records
// from those of other servers that issue for the same zone.
func NewCloudflare(token, owner string) *Cloudflare {
	return &Cloudflare{token: token, comment: "mg-server-gate acme-challenge " + owner,
		hc: &http.Client{Timeout: 20 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}}
}

type cfZone struct {
	ID          string   `json:"id"`
	Name        string   `json:"name"`
	NameServers []string `json:"name_servers"`
}

type cfRecord struct {
	ID      string `json:"id,omitempty"`
	Type    string `json:"type"`
	Name    string `json:"name"`
	Content string `json:"content"`
	TTL     int    `json:"ttl"`
	Comment string `json:"comment"`
}

// do calls the API. Its errors never hold the token.
func (c *Cloudflare) do(ctx context.Context, method, path string, body, out any) error {
	var rd io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		rd = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, CloudflareAPI+path, rd)
	if err != nil {
		return errors.New("the request to Cloudflare could not be built")
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		var ue *url.Error
		if errors.As(err, &ue) {
			err = ue.Err // without the address
		}
		return fmt.Errorf("Cloudflare's API cannot be reached: %w", err)
	}
	defer resp.Body.Close()
	var env struct {
		Success *bool `json:"success"`
		Errors  []struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"errors"`
		Result json.RawMessage `json:"result"`
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	if err != nil {
		return fmt.Errorf("Cloudflare's answer was cut off: %w", err)
	}
	jerr := json.Unmarshal(b, &env)
	// The documented answer to a DELETE has no "success", so only a false one is a failure.
	if resp.StatusCode/100 == 2 && jerr == nil && (env.Success == nil || *env.Success) {
		if out == nil {
			return nil
		}
		return json.Unmarshal(env.Result, out)
	}
	why, refused := fmt.Sprintf("HTTP %d", resp.StatusCode), false
	if len(env.Errors) > 0 {
		refused = env.Errors[0].Code == badHeader
		msg := strings.ReplaceAll(env.Errors[0].Message, c.token, "(token)")
		if len(msg) > 300 {
			msg = msg[:300]
		}
		why += ": " + msg
	}
	switch {
	case refused, resp.StatusCode == http.StatusUnauthorized, resp.StatusCode == http.StatusForbidden:
		return fmt.Errorf("Cloudflare refused the API token (%s). Check that it was copied whole and has not expired. %s", why, needs)
	case resp.StatusCode == http.StatusTooManyRequests:
		return errors.New("Cloudflare gets too many requests from this account: try again in a few minutes")
	}
	return fmt.Errorf("Cloudflare answered %s", why)
}

func (c *Cloudflare) loadZones(ctx context.Context) error {
	if c.zones != nil {
		return nil
	}
	const per = 50
	zones := []Zone{}
	for page := 1; page <= maxPages; page++ {
		var got []cfZone
		// A zone that is not active yet is not what the internet asks for this domain.
		if err := c.do(ctx, http.MethodGet, fmt.Sprintf("/zones?status=active&per_page=%d&page=%d", per, page), nil, &got); err != nil {
			return err
		}
		for _, z := range got {
			zones = append(zones, Zone{ID: z.ID, Name: strings.ToLower(z.Name), NameServers: z.NameServers})
		}
		if len(got) < per {
			break
		}
	}
	c.zones = zones
	return nil
}

// Zone finds the zone of name by its longest matching ending.
func (c *Cloudflare) Zone(ctx context.Context, name string) (Zone, error) {
	if err := c.loadZones(ctx); err != nil {
		return Zone{}, err
	}
	var best Zone
	for _, z := range c.zones {
		if len(z.Name) > len(best.Name) && (name == z.Name || strings.HasSuffix(name, "."+z.Name)) {
			best = z
		}
	}
	if best.ID == "" {
		return best, fmt.Errorf("the Cloudflare token sees no active zone for %s. Include that zone in the token's zone resources. %s",
			strings.TrimPrefix(name, "*."), needs)
	}
	return best, nil
}

func recordsPath(z Zone) string { return "/zones/" + url.PathEscape(z.ID) + "/dns_records" }

func (c *Cloudflare) Add(ctx context.Context, z Zone, name, value string) (Record, error) {
	var got cfRecord
	err := c.do(ctx, http.MethodPost, recordsPath(z), cfRecord{Type: "TXT", Name: name, Content: `"` + value + `"`,
		TTL: recordTTL, Comment: c.comment}, &got)
	if err == nil && got.ID == "" {
		err = errors.New("Cloudflare did not say which record it made")
	}
	if err != nil {
		return Record{}, fmt.Errorf("add the TXT record %s: %w", name, err)
	}
	return Record{Zone: z, ID: got.ID, Name: name, Value: value}, nil
}

func (c *Cloudflare) Remove(ctx context.Context, r Record) error {
	if err := c.do(ctx, http.MethodDelete, recordsPath(r.Zone)+"/"+url.PathEscape(r.ID), nil, nil); err != nil {
		return fmt.Errorf("remove the TXT record %s: %w", r.Name, err)
	}
	return nil
}

func (c *Cloudflare) Sweep(ctx context.Context, z Zone) error {
	var got []cfRecord
	q := url.Values{"type": {"TXT"}, "comment.exact": {c.comment}, "per_page": {"100"}}
	if err := c.do(ctx, http.MethodGet, recordsPath(z)+"?"+q.Encode(), nil, &got); err != nil {
		return err
	}
	for _, r := range got {
		// Checked here too: a filter the API ignored must not delete someone's record.
		if r.Type != "TXT" || r.Comment != c.comment || !strings.HasPrefix(r.Name, Prefix) {
			continue
		}
		if err := c.Remove(ctx, Record{Zone: z, ID: r.ID, Name: r.Name}); err != nil {
			return err
		}
	}
	return nil
}

// Check makes sure the token sees a zone for every name and may read its records, and
// returns the zones it sees. Whether it may also change them shows with the first
// certificate: trying would need a write.
func (c *Cloudflare) Check(ctx context.Context, names []string) ([]string, error) {
	if err := c.loadZones(ctx); err != nil {
		return nil, err
	}
	if len(c.zones) == 0 {
		return nil, errors.New("the Cloudflare token sees no active zone. " + needs + ", for the zone of this domain")
	}
	use := map[string]Zone{}
	for _, n := range names {
		z, err := c.Zone(ctx, n)
		if err != nil {
			return nil, err
		}
		use[z.ID] = z
	}
	if len(use) == 0 {
		use[c.zones[0].ID] = c.zones[0]
	}
	for _, z := range use {
		var got []cfRecord
		if err := c.do(ctx, http.MethodGet, recordsPath(z)+"?type=TXT&per_page=1", nil, &got); err != nil {
			return nil, fmt.Errorf("zone %s: %w", z.Name, err)
		}
	}
	out := make([]string, 0, len(c.zones))
	for _, z := range c.zones {
		out = append(out, z.Name)
	}
	return out, nil
}
