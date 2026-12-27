package nginx

import (
	"fmt"
	"strings"
	"testing"
)

const sitesDump = `nginx: the configuration file /etc/nginx/nginx.conf syntax is ok
nginx: configuration file /etc/nginx/nginx.conf test is successful
# configuration file /etc/nginx/nginx.conf:
http {
    log_format main '$remote_addr "{not a block;" $status';
    include /etc/nginx/conf.d/*.conf;
}

# configuration file /etc/nginx/conf.d/status.conf:
server { listen 127.0.0.1:8081; server_name localhost; location / { stub_status; } }

# configuration file /etc/nginx/sites-enabled/portal:
upstream portal {
    server 127.0.0.1:3400 max_fails=1;
    server 127.0.0.1:3401;
}
server {
    server_name portal.example.com www.portal.example.com; # both
    if ($host = portal.example.com) {
        return 301 https://www.portal.example.com$request_uri;
    }
    location /static/ { proxy_pass http://portal; }
    location / { proxy_pass http://portal; }
    listen [::]:443 ssl ipv6only=on; # managed by Certbot
    listen 443 ssl;
}
server {
    if ($host = portal.example.com) {
        return 301 https://$host$request_uri;
    }
    listen 80;
    server_name portal.example.com www.portal.example.com;
    return 404;
}

# configuration file /etc/nginx/sites-enabled/app:
server {
    listen 80;
    server_name App.example.com;
    location ^~ /.well-known/acme-challenge/ { root /var/www/letsencrypt; }
    location / { return 301 https://$host$request_uri; }
}
server {
    listen 443 ssl http2;
    root /srv/unused;
    server_name app.example.com;
    location /api/ { proxy_pass http://127.0.0.1:5020; }
    location /api/socket.io { proxy_pass http://127.0.0.1:5020; }
    location / { add_header X-A "a;b}" always; proxy_pass http://127.0.0.1:5021; }
}

# configuration file /etc/nginx/sites-enabled/plain:
server { listen 80 default_server; server_name api.example.com _; location ~ \.php$ { fastcgi_pass unix:/run/php.sock; } root /srv/www; }
server { listen 80; server_name old.example.com; return 301 https://api.example.com${request_uri}; }
server { listen 80 default_server; server_name _; return 444; }

# configuration file /etc/nginx/gate.d/gate-mine.example.com.conf:
server { listen 80; server_name mine.example.com; location / { proxy_pass http://127.0.0.1:1; } }
`

func TestParseSites(t *testing.T) {
	var got []string
	for _, s := range parseSites(sitesDump) {
		var to []string
		for _, x := range s.Targets {
			to = append(to, strings.TrimSpace(fmt.Sprintf("%s %s %s %s", x.Path, x.Kind, x.To, strings.Join(x.Via, "+"))))
		}
		got = append(got, fmt.Sprintf("%s https=%v [%s] %s", strings.Join(s.Names, ","), s.HTTPS, strings.Join(to, "; "), s.File))
	}
	want := []string{
		"api.example.com https=false [/ files /srv/www; \\.php$ proxy unix:/run/php.sock] /etc/nginx/sites-enabled/plain",
		"app.example.com https=true [/ proxy http://127.0.0.1:5021; /api/ proxy http://127.0.0.1:5020] /etc/nginx/sites-enabled/app",
		"old.example.com https=false [/ redirect https://api.example.com${request_uri}] /etc/nginx/sites-enabled/plain",
		"portal.example.com,www.portal.example.com https=true [/ proxy http://portal 127.0.0.1:3400+127.0.0.1:3401] /etc/nginx/sites-enabled/portal",
	}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Fatalf("got:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
}

// A file cut short or with syntax the gate does not follow must not panic or hide others.
func TestParseSitesOddInput(t *testing.T) {
	for _, s := range []string{"", "}", "{", "server {", `a "b`, `a \`, "a ${b", "a $", "# configuration file x:"} {
		parseSites("# configuration file /x:\n" + s)
	}
	dump := "# configuration file /a:\ncontent_by_lua_block { local s = \"}\" .. '{' {\n" +
		"# configuration file /b:\nserver { server_name ok.example.com; }\n"
	if got := parseSites(dump); len(got) != 1 || got[0].Names[0] != "ok.example.com" || got[0].Targets == nil {
		t.Fatalf("got %+v", got)
	}
}
