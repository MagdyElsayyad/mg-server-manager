package nginx

import "strings"

// safeName is what a domain is called in file, folder, upstream and zone names. Only a
// wildcard differs from its primary name: *.example.com is _wildcard.example.com, which
// no real domain can be, since host names have no underscore.
func safeName(primary string) string {
	if rest, ok := strings.CutPrefix(primary, "*."); ok {
		return "_wildcard." + rest
	}
	return primary
}

// serves reports whether a server_name covers one of the wanted names as exactly as they
// are written. An exact name next to a wildcard is no conflict: nginx prefers the exact one.
func serves(serverName string, want map[string]bool) bool {
	if want[serverName] {
		return true
	}
	// ".example.com" is short for example.com and *.example.com.
	rest, ok := strings.CutPrefix(serverName, ".")
	return ok && (want[rest] || want["*."+rest])
}
