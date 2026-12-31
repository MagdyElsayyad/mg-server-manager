package certs

import (
	"context"
	"errors"
	"fmt"
	"log"
	"time"

	"golang.org/x/crypto/acme"

	"servergate/internal/dns01"
)

// ErrNoToken is why a domain proven through DNS gets no certificate without a token.
var ErrNoToken = errors.New("no Cloudflare token is saved on this server: open the domain and add one under \"Prove ownership through DNS\"")

// dnsWait is a variable so tests need not wait.
var dnsWait = dns01.DefaultWaiter

// proveDNS answers the dns-01 challenge of every authorization that is still open. All
// records exist at the same time: example.com and *.example.com are proven by two values
// under one name. It removes the records again however it ends,
// except when the process stops first: then the Sweep of the next certificate in that zone does.
func (m *Manager) proveDNS(ctx context.Context, client *acme.Client, authzURLs []string) (err error) {
	set := m.st.Snapshot().DNS
	if set == nil || set.Token == "" {
		return ErrNoToken
	}
	owner, err := acme.JWKThumbprint(client.Key.Public())
	if err != nil {
		return err
	}
	var dns dns01.Provider = dns01.NewCloudflare(set.Token, owner[:16])

	zones := map[string]dns01.Zone{}
	var recs []dns01.Record
	defer func() {
		// Also when ctx has ended.
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
		defer cancel()
		clean := err == nil
		for _, r := range recs {
			if rerr := dns.Remove(ctx, r); rerr != nil {
				log.Printf("certs: %v", rerr)
				clean = false
			}
		}
		if clean {
			return
		}
		// A call that failed half way may have made a record nobody told us about.
		for _, z := range zones {
			if serr := dns.Sweep(ctx, z); serr != nil {
				log.Printf("certs: old TXT records in %s: %v; the next certificate tries again", z.Name, serr)
			}
		}
	}()

	type proof struct {
		uri, name string
		chal      *acme.Challenge
	}
	var open []proof
	for _, u := range authzURLs {
		z, err := client.GetAuthorization(ctx, u)
		if err != nil {
			return fmt.Errorf("acme authorization: %w", err)
		}
		if z.Status == acme.StatusValid {
			continue
		}
		p := proof{uri: u, name: z.Identifier.Value}
		for _, c := range z.Challenges {
			if c.Type == "dns-01" {
				p.chal = c
			}
		}
		if p.chal == nil {
			return fmt.Errorf("no dns-01 challenge offered for %s", p.name)
		}
		value, err := client.DNS01ChallengeRecord(p.chal.Token)
		if err != nil {
			return err
		}
		zone, err := dns.Zone(ctx, p.name)
		if err != nil {
			return err
		}
		if _, ok := zones[zone.ID]; !ok {
			zones[zone.ID] = zone
			// One certificate is issued at a time, so what is there is from a run that
			// was cut off.
			if err := dns.Sweep(ctx, zone); err != nil {
				return err
			}
		}
		r, err := dns.Add(ctx, zone, dns01.Prefix+p.name, value)
		if err != nil {
			return err
		}
		recs = append(recs, r)
		open = append(open, p)
	}
	if len(open) == 0 {
		return nil
	}
	if err := dnsWait.Wait(ctx, recs); err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		log.Printf("certs: %v; asking Let's Encrypt anyway", err)
	}
	for _, p := range open {
		if _, err := client.Accept(ctx, p.chal); err != nil {
			return fmt.Errorf("acme accept: %w", err)
		}
	}
	for _, p := range open {
		if _, err := client.WaitAuthorization(ctx, p.uri); err != nil {
			return fmt.Errorf("validation of %s through DNS failed: %w", p.name, err)
		}
	}
	return nil
}
