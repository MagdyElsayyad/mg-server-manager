// Package dns01 proves to Let's Encrypt that a domain is ours by publishing TXT records
// at its DNS host (the DNS-01 challenge of RFC 8555). It is the only proof accepted for
// wildcard names, and the only one that works when port 80 is not reachable.
package dns01

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"slices"
	"strings"
	"time"
)

// Prefix is the label the records are published under.
const Prefix = "_acme-challenge."

// Zone is a domain as the DNS host manages it.
type Zone struct {
	ID          string
	Name        string
	NameServers []string
}

// Record is a TXT record a Provider made.
type Record struct {
	Zone  Zone
	ID    string
	Name  string
	Value string
}

// Provider changes the TXT records of one DNS host.
type Provider interface {
	// Zone finds the zone that holds name.
	Zone(ctx context.Context, name string) (Zone, error)
	// Add publishes one more value at name, next to any that are there.
	Add(ctx context.Context, z Zone, name, value string) (Record, error)
	Remove(ctx context.Context, r Record) error
	// Sweep removes the records an interrupted run of this server left in the zone.
	Sweep(ctx context.Context, z Zone) error
}

// Waiter waits until new records are served by the zone's own name servers. Let's
// Encrypt asks those, and one early question that finds nothing fails the order.
type Waiter struct {
	Max    time.Duration // give up after this long
	Every  time.Duration
	Settle time.Duration // extra time once they are seen: one address is many machines (anycast)

	// Servers returns the addresses (ip:port) to ask; nil looks up the zone's own.
	Servers func(context.Context, Zone) []string
}

// DefaultWaiter fits Cloudflare, which usually serves a new record within seconds.
var DefaultWaiter = Waiter{Max: 2 * time.Minute, Every: 2 * time.Second, Settle: 5 * time.Second}

var (
	errNotVisible = errors.New("the name servers do not serve the new TXT record yet")
	errNoServers  = errors.New("could not find the zone's name servers")
)

// Wait returns once every name server serves every record. An error means that could not
// be seen in time, which a firewall that blocks DNS also causes: the caller may still try.
func (w Waiter) Wait(ctx context.Context, recs []Record) error {
	ctx, cancel := context.WithTimeout(ctx, w.Max)
	defer cancel()
	find := w.Servers
	if find == nil {
		find = zoneServers
	}
	type question struct {
		server, name string
		values       []string
	}
	var open []question
	servers := map[string][]string{}
	for _, r := range recs {
		if _, ok := servers[r.Zone.ID]; !ok {
			servers[r.Zone.ID] = find(ctx, r.Zone)
		}
		if len(servers[r.Zone.ID]) == 0 {
			// Nobody to ask: a fixed pause is the best that is left.
			if err := sleep(ctx, w.Max/4); err != nil {
				return err
			}
			return errNoServers
		}
		for _, s := range servers[r.Zone.ID] {
			i := slices.IndexFunc(open, func(q question) bool { return q.server == s && q.name == r.Name })
			if i < 0 {
				open = append(open, question{server: s, name: r.Name})
				i = len(open) - 1
			}
			open[i].values = append(open[i].values, r.Value)
		}
	}
	for {
		open = slices.DeleteFunc(open, func(q question) bool {
			got := lookupTXT(ctx, q.server, q.name)
			return !slices.ContainsFunc(q.values, func(v string) bool { return !slices.Contains(got, v) })
		})
		if len(open) == 0 {
			return sleep(ctx, w.Settle)
		}
		if err := sleep(ctx, w.Every); err != nil {
			return errNotVisible
		}
	}
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// zoneServers returns an address of each of the zone's name servers.
func zoneServers(ctx context.Context, z Zone) []string {
	hosts := z.NameServers
	if len(hosts) == 0 {
		ns, _ := net.DefaultResolver.LookupNS(ctx, z.Name+".")
		for _, n := range ns {
			hosts = append(hosts, n.Host)
		}
	}
	var out []string
	for _, h := range hosts {
		h = strings.TrimSuffix(h, ".") + "."
		// IPv4 first: many servers have no IPv6 route.
		ips, err := net.DefaultResolver.LookupNetIP(ctx, "ip4", h)
		if err != nil || len(ips) == 0 {
			ips, _ = net.DefaultResolver.LookupNetIP(ctx, "ip6", h)
		}
		if len(ips) > 0 {
			out = append(out, netip.AddrPortFrom(ips[0].Unmap(), 53).String())
		}
	}
	return out
}

// lookupTXT asks one name server directly, past every cache.
func lookupTXT(ctx context.Context, server, name string) []string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	r := &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, network, server)
	}}
	got, _ := r.LookupTXT(ctx, strings.TrimSuffix(name, ".")+".")
	return got
}
