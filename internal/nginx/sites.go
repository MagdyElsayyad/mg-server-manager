package nginx

import (
	"context"
	"path/filepath"
	"slices"
	"sort"
	"strings"
)

// Site is a website nginx serves from a config the gate does not own. The gate only
// shows it.
type Site struct {
	Names   []string     `json:"names"`
	File    string       `json:"file"`
	HTTPS   bool         `json:"https"`
	Targets []SiteTarget `json:"targets"`
}

// SiteTarget is what nginx does with requests under Path.
type SiteTarget struct {
	Path string   `json:"path"`
	Kind string   `json:"kind"` // "proxy", "files", "redirect"
	To   string   `json:"to"`
	Via  []string `json:"via,omitempty"` // the servers of the upstream block To names
}

// Sites lists the websites in nginx's own configs, sorted by name.
func (m *Manager) Sites(ctx context.Context) ([]Site, error) {
	if _, err := m.nginx(ctx); err != nil {
		return nil, err // says which container and what is wrong with it
	}
	dump, err := m.Dump(ctx)
	if err != nil {
		return nil, err
	}
	return parseSites(dump), nil
}

// block is a directive with its arguments, and its body when it has one.
type block struct {
	name string
	args []string
	body []block
}

// parseSites reads the output of `nginx -T`. Each file is parsed on its own, so one
// with syntax the gate does not follow (Lua blocks, for example) cannot hide the rest.
func parseSites(dump string) []Site {
	type parsed struct {
		file string
		body []block
	}
	var files []parsed
	upstreams := map[string][]string{}
	for _, f := range splitDump(dump) {
		if strings.HasPrefix(filepath.Base(f.name), "gate-") {
			continue
		}
		body := parseConfig(f.text)
		files = append(files, parsed{f.name, body})
		walk(body, func(b block) {
			if b.name != "upstream" || len(b.args) != 1 {
				return
			}
			for _, d := range b.body {
				if d.name == "server" && len(d.args) > 0 {
					upstreams[b.args[0]] = append(upstreams[b.args[0]], d.args[0])
				}
			}
		})
	}
	var out []Site
	for _, f := range files {
		out = append(out, fileSites(f.file, f.body, upstreams)...)
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Names[0] < out[j].Names[0] })
	return out
}

// fileSites joins the server blocks of one file that serve the same names: usually one
// for HTTPS and one that only sends HTTP visitors there.
func fileSites(file string, body []block, upstreams map[string][]string) []Site {
	var order []string
	sites := map[string]*Site{}
	walk(body, func(b block) {
		if b.name != "server" || b.body == nil {
			return
		}
		var names []string
		tls := false
		for _, d := range b.body {
			switch d.name {
			case "server_name":
				for _, n := range d.args {
					if n = strings.ToLower(n); n != "" && n != "_" && n != "localhost" && !slices.Contains(names, n) {
						names = append(names, n)
					}
				}
			case "listen":
				tls = tls || slices.Contains(d.args, "ssl") || slices.Contains(d.args, "quic")
			case "ssl":
				tls = tls || slices.Equal(d.args, []string{"on"})
			}
		}
		if len(names) == 0 {
			return
		}
		targets := siteTargets(b.body, upstreams)
		key := strings.Join(slices.Sorted(slices.Values(names)), " ")
		s := sites[key]
		switch {
		case s == nil:
			sites[key] = &Site{Names: names, File: file, HTTPS: tls, Targets: targets}
			order = append(order, key)
		case tls && !s.HTTPS: // what HTTPS visitors get is the site
			s.HTTPS, s.Targets = true, targets
		case tls == s.HTTPS:
			for _, t := range targets {
				s.Targets = addTarget(s.Targets, t)
			}
		}
	})
	out := make([]Site, 0, len(order))
	for _, k := range order {
		out = append(out, *sites[k])
	}
	return out
}

// siteTargets lists where a server block sends requests. Redirects count only when it
// does nothing else, and conditions (`if`) are left out.
func siteTargets(body []block, upstreams map[string][]string) []SiteTarget {
	targets, redirects := []SiteTarget{}, []SiteTarget{}
	var visit func(body []block, path string)
	visit = func(body []block, path string) {
		for _, d := range body {
			if len(d.args) == 0 {
				continue
			}
			last := d.args[len(d.args)-1]
			switch d.name {
			case "location":
				if !strings.Contains(last, "acme-challenge") {
					visit(d.body, last)
				}
			case "proxy_pass", "grpc_pass", "fastcgi_pass", "uwsgi_pass", "scgi_pass":
				host := last
				if _, rest, ok := strings.Cut(last, "://"); ok {
					host = rest
				}
				host, _, _ = strings.Cut(host, "/")
				targets = addTarget(targets, SiteTarget{Path: path, Kind: "proxy", To: last, Via: upstreams[host]})
			case "root", "alias":
				targets = addTarget(targets, SiteTarget{Path: path, Kind: "files", To: last})
			case "return":
				if strings.Contains(last, "://") {
					redirects = addTarget(redirects, SiteTarget{Path: path, Kind: "redirect", To: last})
				}
			}
		}
	}
	visit(body, "/")
	if len(targets) == 0 {
		return redirects
	}
	// A root next to a "/" that is passed on only backs up other locations.
	if slices.ContainsFunc(targets, func(t SiteTarget) bool { return t.Kind == "proxy" && t.Path == "/" }) {
		targets = slices.DeleteFunc(targets, func(t SiteTarget) bool { return t.Kind == "files" && t.Path == "/" })
	}
	// The main location first: files often list the special ones before it.
	sort.SliceStable(targets, func(i, j int) bool { return targets[i].Path == "/" && targets[j].Path != "/" })
	return targets
}

// addTarget appends t. Paths that go to the same place are listed once, as "/" when
// that is one of them.
func addTarget(list []SiteTarget, t SiteTarget) []SiteTarget {
	i := slices.IndexFunc(list, func(x SiteTarget) bool { return x.Kind == t.Kind && x.To == t.To })
	if i < 0 {
		return append(list, t)
	}
	if t.Path == "/" {
		list[i].Path = "/"
	}
	return list
}

func walk(body []block, fn func(block)) {
	for _, b := range body {
		fn(b)
		walk(b.body, fn)
	}
}

type dumpFile struct{ name, text string }

// splitDump cuts the output of `nginx -T` into its files. What comes before the first
// one is nginx's own messages.
func splitDump(dump string) []dumpFile {
	var out []dumpFile
	var text strings.Builder
	name := ""
	flush := func() {
		if name != "" {
			out = append(out, dumpFile{name, text.String()})
		}
		text.Reset()
	}
	for _, line := range strings.Split(dump, "\n") {
		if f, ok := strings.CutPrefix(line, "# configuration file "); ok {
			flush()
			name = strings.TrimSuffix(strings.TrimSpace(f), ":")
			continue
		}
		text.WriteString(line + "\n")
	}
	flush()
	return out
}

// parseConfig reads nginx syntax into blocks. nginx has accepted the file already, so
// it only has to follow the structure, not report errors.
func parseConfig(text string) []block {
	toks := tokens(text)
	i := 0
	var parse func() []block
	parse = func() []block {
		out := []block{}
		var words []string
		for i < len(toks) {
			t := toks[i]
			i++
			if !t.symbol {
				words = append(words, t.text)
				continue
			}
			if t.text == "}" {
				return out
			}
			var body []block
			if t.text == "{" {
				body = parse()
			}
			if len(words) > 0 {
				out = append(out, block{name: words[0], args: words[1:], body: body})
			}
			words = nil
		}
		return out
	}
	return parse()
}

type token struct {
	text   string
	symbol bool // one of { } ;
}

func tokens(text string) []token {
	var out []token
	for i := 0; i < len(text); {
		switch c := text[i]; {
		case c == ' ' || c == '\t' || c == '\r' || c == '\n':
			i++
		case c == '#':
			for i < len(text) && text[i] != '\n' {
				i++
			}
		case c == '{' || c == '}' || c == ';':
			out = append(out, token{string(c), true})
			i++
		case c == '"' || c == '\'':
			var b strings.Builder
			for i++; i < len(text) && text[i] != c; i++ {
				if text[i] == '\\' && i+1 < len(text) {
					i++
				}
				b.WriteByte(text[i])
			}
			i++
			out = append(out, token{b.String(), false})
		default:
			start := i
			for i < len(text) && !strings.ContainsRune(" \t\r\n;{}", rune(text[i])) {
				if text[i] == '\\' {
					i++
				} else if text[i] == '$' && i+1 < len(text) && text[i+1] == '{' { // ${name}
					for i < len(text) && text[i] != '}' {
						i++
					}
				}
				i++
			}
			i = min(i, len(text))
			out = append(out, token{text[start:i], false})
		}
	}
	return out
}
