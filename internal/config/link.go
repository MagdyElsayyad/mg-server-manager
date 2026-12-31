package config

import (
	"fmt"
	"net"
	"net/netip"
	"regexp"
	"strconv"
	"strings"
)

var hostNameRe = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*$`)

func splitPort(s string) (host, port string, err error) {
	host, port, err = net.SplitHostPort(s)
	if err != nil {
		return "", "", err
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", "", fmt.Errorf("the port must be between 1 and 65535")
	}
	return host, port, nil
}

// CheckConnect validates the address an agent connects to: the core's IP or domain and
// its link port.
func CheckConnect(s string) (string, error) {
	host, port, err := splitPort(strings.TrimSpace(s))
	if err != nil {
		return "", fmt.Errorf("%q is not a host and port, for example 203.0.113.10:7444", s)
	}
	host = strings.TrimSuffix(strings.ToLower(host), ".")
	if ip, err := netip.ParseAddr(host); (err != nil || ip.Zone() != "") && (len(host) > 253 || !hostNameRe.MatchString(host)) {
		return "", fmt.Errorf("%q is not a valid IP address or host name", host)
	}
	return net.JoinHostPort(host, port), nil
}

// checkLinkListen validates the address the core waits for agents on.
func checkLinkListen(s, listen string) error {
	host, port, err := splitPort(s)
	if err != nil {
		return fmt.Errorf("%q is not a port to listen on, for example :7444", s)
	}
	if host != "" {
		if _, err := netip.ParseAddr(host); err != nil {
			return fmt.Errorf("%q: give an IP address or nothing before the port, for example :7444", s)
		}
	}
	if _, own, err := net.SplitHostPort(listen); err == nil && own == port {
		return fmt.Errorf("port %s is the gate's own port: choose another, for example :7444", port)
	}
	return nil
}
