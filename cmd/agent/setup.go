package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"text/template"
	"time"

	"servergate/deploy"
	"servergate/internal/agent"
	"servergate/internal/config"
	"servergate/internal/docker"
	"servergate/internal/link"
	"servergate/internal/setuputil"
)

// image is the image setup writes into .env. The Dockerfile sets it at build time.
var image = "ghcr.io/magdyelsayyad/mg-server-gate-agent:latest"

// dockerSocket is where setup looks for Docker. Tests point it away from the real one.
var dockerSocket = "/var/run/docker.sock"

const setupUsage = `Writes docker-compose.yml, nginx.conf and .env for the MG Server Gate agent.
Get the token in the core: Servers -> Add server.

  docker run --rm -it \
    -v /var/run/docker.sock:/var/run/docker.sock \
    -v /opt/mg-server-gate-agent:/out \
    ghcr.io/magdyelsayyad/mg-server-gate-agent setup \
    -token '<token from the core>' -port 7443 -allow '<core public IP>'

  cd /opt/mg-server-gate-agent && docker compose up -d

For a server the core cannot reach (behind NAT), give -connect '<core public IP>:7444'
instead of -port and -allow: the agent then connects to the core and opens no port.

Options:
`

// setup installs the agent's files into a folder mounted from the host. It never
// overwrites .env, and only rewrites the other files with -force.
func setup(args []string) int {
	fl := flag.NewFlagSet("setup", flag.ContinueOnError)
	fl.Usage = func() { fmt.Fprint(os.Stderr, setupUsage); fl.PrintDefaults() }
	dir := fl.String("dir", "/out", "folder to write into (mount the host folder here)")
	token := fl.String("token", "", "the link token generated in the core (required)")
	port := fl.Int("port", 0, "control port the core connects to on this host (required without -connect, not 80 or 443)")
	allow := fl.String("allow", "", "the core's IP or domain, comma separated: the only addresses allowed to connect (required without -connect)")
	connect := fl.String("connect", "", "connect to the core at this host:port instead of waiting for it, for a server the core cannot reach")
	bind := fl.String("bind", "0.0.0.0", "host address to publish the control port on (a private IP keeps it off the public interface)")
	nginxName := fl.String("nginx", "", "drive this nginx container you already run, instead of the bundled one")
	bundled := fl.Bool("bundled", false, "start the agent's own nginx on ports 80/443, even if another container uses port 80")
	img := fl.String("image", image, "image to run")
	force := fl.Bool("force", false, "rewrite docker-compose.yml and nginx.conf if they exist (.env is never touched)")
	if err := fl.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if st, err := os.Stat(*dir); err != nil || !st.IsDir() {
		fmt.Fprintf(os.Stderr, "%s is not mounted. Add  -v /opt/mg-server-gate-agent:%s  to the docker run command.\n", *dir, *dir)
		return 1
	}
	envPath := filepath.Join(*dir, ".env")
	_, envErr := os.Stat(envPath)
	haveEnv := envErr == nil
	if haveEnv { // it decides which docker-compose.yml fits
		*connect = envValue(envPath, "GATE_AGENT_CONNECT")
	}

	// The link settings matter only when .env is written now.
	if !haveEnv {
		if _, err := link.ParseToken(*token); err != nil {
			fmt.Fprintln(os.Stderr, "-token:", err)
			fmt.Fprintln(os.Stderr, "Copy the token from the core: Servers -> Add server (or the server's \"Install command\").")
			return 2
		}
		if *connect != "" {
			c, err := config.CheckConnect(*connect)
			if err != nil {
				fmt.Fprintln(os.Stderr, "-connect:", err)
				return 2
			}
			if *port != 0 || *allow != "" {
				fmt.Fprintln(os.Stderr, "Use either -connect, or -port and -allow: with -connect nothing connects to this server.")
				return 2
			}
			*connect = c
		}
		if *connect == "" && (*port < 1 || *port > 65535 || *port == 80 || *port == 443) {
			fmt.Fprintln(os.Stderr, "-port is required: 1-65535, and not 80 or 443 (nginx uses those). Use the port you entered in the core.")
			return 2
		}
		if _, err := agent.NewAllowlist(config.SplitList(*allow)); err != nil && *connect == "" {
			fmt.Fprintln(os.Stderr, "-allow:", err)
			return 2
		}
		if a, err := netip.ParseAddr(*bind); err != nil || (!a.Is4() && !a.Is6()) {
			fmt.Fprintln(os.Stderr, "-bind must be an IP address, for example 0.0.0.0 or a private IP of this server.")
			return 2
		}
	}
	if *bundled && *nginxName != "" {
		fmt.Fprintln(os.Stderr, "Use either -bundled or -nginx, not both.")
		return 2
	}

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	dc := docker.New(dockerSocket)
	_, dockerErr := dc.Version(ctx)
	hostDir := setuputil.HostPath(ctx, dc, dockerErr == nil, *dir)

	if err := setuputil.MkdirAll(*dir, "state", "state/data", "state/vhosts", "state/certs"); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	compose := deploy.AgentCompose
	if *connect != "" {
		compose = deploy.AgentConnectCompose()
	}
	for _, f := range []struct {
		name string
		data []byte
	}{{"docker-compose.yml", compose}, {"nginx.conf", deploy.NginxConf}} {
		wrote, err := setuputil.WriteFile(filepath.Join(*dir, f.name), f.data, 0o644, *force)
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		if wrote {
			fmt.Printf("Wrote %s\n", f.name)
		} else {
			fmt.Printf("Kept the existing %s (use -force to replace it)\n", f.name)
		}
	}

	if haveEnv {
		fmt.Println("Kept the existing .env (-token, -port, -allow and -connect were not applied).")
		fmt.Println("To link to the core with a new token, set GATE_AGENT_TOKEN in .env and run docker compose up -d.")
		fmt.Printf("\nNext:  cd %s && docker compose pull && docker compose up -d\n", hostDir)
		return 0
	}

	existing := *nginxName
	if !*bundled && existing == "" {
		if dockerErr != nil {
			fmt.Println("Docker socket not mounted, so I can't look for a running nginx: using the bundled one.")
		} else if name := setuputil.Port80Container(ctx, dc); name != "" && name != "mg-agent-nginx" {
			existing = name
			fmt.Printf("Found container %q on port 80: the agent will drive it. (Use -bundled to run the agent's own nginx instead.)\n", name)
		} else {
			fmt.Println("No container on port 80: the agent will run its own nginx on ports 80 and 443.")
		}
	}

	v := struct {
		Image, Token, Allow, Bind, Nginx string
		Port                             int
		Bundled                          bool
		Connect                          string
	}{Image: *img, Token: strings.TrimSpace(*token), Allow: strings.Join(config.SplitList(*allow), ","),
		Bind: *bind, Port: *port, Nginx: "mg-agent-nginx", Bundled: existing == "", Connect: *connect}
	if existing != "" {
		v.Nginx = existing
	}
	var buf bytes.Buffer
	if err := template.Must(template.New("env").Parse(deploy.AgentEnvTemplate)).Execute(&buf, v); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	if _, err := setuputil.WriteFile(envPath, buf.Bytes(), 0o600, false); err != nil {
		fmt.Fprintln(os.Stderr, err)
		return 1
	}
	fmt.Println("Wrote .env")

	fmt.Printf("\nDone. Start the agent:\n\n    cd %s && docker compose up -d\n\n", hostDir)
	if v.Connect != "" {
		fmt.Printf("The agent connects to the core at %s. No port is opened on this server for that.\n", v.Connect)
	} else {
		fmt.Printf("The core connects to port %d on this server. Only %s may connect;\n", v.Port, v.Allow)
		fmt.Println("everyone else is disconnected at once. Also allow that port only from the core")
		fmt.Println("in your cloud firewall or security group.")
	}
	fmt.Println("Within about 15 seconds the server shows as online in the core's Servers page.")
	if existing != "" {
		fmt.Printf("\nOne-time step for your nginx (%q): mount the agent's folders into it, read-only,\n", existing)
		fmt.Println("and include them inside http { } of its nginx.conf, then recreate that container:")
		fmt.Printf("    %s/state/vhosts -> /etc/nginx/gate.d\n", hostDir)
		fmt.Printf("    %s/state/certs  -> /etc/nginx/gate-certs\n", hostDir)
		fmt.Println("    include /etc/nginx/gate.d/*.conf;")
	}
	return 0
}
