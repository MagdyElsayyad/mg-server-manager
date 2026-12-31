// Package registry asks an image registry which image a tag points to now. It only
// sends anonymous HEAD requests: nothing is downloaded and no credentials are used.
package registry

import (
	"errors"
	"net"
	"regexp"
	"strconv"
	"strings"
)

const (
	hubName = "docker.io"            // what image references call Docker Hub
	hubHost = "registry-1.docker.io" // where its registry API answers
)

// Ref is an image reference with the parts Docker leaves out filled in:
// "nginx" is docker.io, library/nginx, latest.
type Ref struct {
	Host   string // host[:port], "docker.io" for Docker Hub
	Path   string
	Tag    string // "" when only a digest is given
	Digest string // set for name@digest
}

var (
	hostRe = regexp.MustCompile(`^(?:[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?(?:\.[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?)*|\[[a-fA-F0-9:]+\])(?::([0-9]{1,5}))?$`)
	pathRe = regexp.MustCompile(`^[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*(?:/[a-z0-9]+(?:(?:[._]|__|-+)[a-z0-9]+)*)*$`)
	tagRe  = regexp.MustCompile(`^[a-zA-Z0-9_][a-zA-Z0-9._-]{0,127}$`)
	digRe  = regexp.MustCompile(`^(?:sha256:[a-f0-9]{64}|sha512:[a-f0-9]{128})$`)
	idRe   = regexp.MustCompile(`^[a-f0-9]{64}$`)

	errRef = errors.New("not a valid image reference")
)

// Parse reads an image reference the way Docker does.
func Parse(s string) (Ref, error) {
	var r Ref
	name, digest, pinned := strings.Cut(s, "@")
	if pinned {
		if !digRe.MatchString(digest) {
			return Ref{}, errRef
		}
		r.Digest = digest
	}
	if i := strings.LastIndex(name, ":"); i > strings.LastIndex(name, "/") {
		name, r.Tag = name[:i], name[i+1:]
		if !tagRe.MatchString(r.Tag) {
			return Ref{}, errRef
		}
	} else if !pinned {
		r.Tag = "latest"
	}
	if idRe.MatchString(name) || name == "sha256" { // an image ID, not a name
		return Ref{}, errRef
	}
	// The first part is a registry only when it cannot be a Docker Hub user name.
	r.Host, r.Path = hubName, name
	if first, rest, ok := strings.Cut(name, "/"); ok &&
		(strings.ContainsAny(first, ".:") || first == "localhost" || first != strings.ToLower(first)) {
		r.Host, r.Path = first, rest
	}
	if r.Host == "index.docker.io" {
		r.Host = hubName
	}
	if r.Host == hubName && !strings.Contains(r.Path, "/") {
		r.Path = "library/" + r.Path
	}
	m := hostRe.FindStringSubmatch(r.Host)
	if m == nil || !pathRe.MatchString(r.Path) || len(r.Host)+1+len(r.Path) > 255 {
		return Ref{}, errRef
	}
	if m[1] != "" {
		if p, _ := strconv.Atoi(m[1]); p < 1 || p > 65535 {
			return Ref{}, errRef
		}
	}
	return r, nil
}

// Repo names the repository in full, without tag or digest.
func (r Ref) Repo() string { return r.Host + "/" + r.Path }

// String is the short form Docker shows, always with its tag: "nginx:latest".
func (r Ref) String() string {
	s := r.Repo()
	if r.Host == hubName {
		s = strings.TrimPrefix(r.Path, "library/")
	}
	if r.Tag != "" {
		s += ":" + r.Tag
	}
	if r.Digest != "" {
		s += "@" + r.Digest
	}
	return s
}

// Local reports whether the registry is on this machine itself. As with Docker, only
// those are asked over plain HTTP.
func (r Ref) Local() bool {
	host := r.Host
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return isLocal(strings.Trim(host, "[]"))
}

func isLocal(host string) bool {
	ip := net.ParseIP(host)
	return strings.EqualFold(host, "localhost") || ip != nil && ip.IsLoopback()
}
