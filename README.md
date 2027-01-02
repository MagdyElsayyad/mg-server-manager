<img src="web/static/favicon.svg" width="72" height="72" alt="">

# MG Server Gate

One small container to run Docker servers from the browser: the one it runs on, plus any number of others through **mg-server-gate-agent** (see "Add more servers").

- **Monitor** the host (CPU, memory, disk, network, disk I/O) and every container, with 7 days of history. The **Memory** page shows where a server's memory goes: containers, PM2 apps, services and their processes, the kernel, file cache and swap. It also suggests what to do, and can restart, stop, start and delete containers and PM2 apps, or give a container a memory limit.
- **Control containers:** start, stop, restart, remove, live logs and details, plus Docker disk clean-up.
- **Connect domains to apps:** pick a container (or a host port or internal address) and a port. The gate writes the nginx vhost, checks it with `nginx -t`, reloads nginx, and gets a Let's Encrypt certificate that renews by itself. **All domains** lists and edits the domains of every server in one place.
- **Control nginx:** status, config test, reload, full `nginx -T` view and logs.
- **Alerts** by webhook (Slack, Discord, any JSON endpoint), Telegram, ntfy or email: high CPU, memory or disk, crashed or unhealthy containers, container memory that keeps growing, and certificates about to expire.
- **Deploy apps from git:** pick a repository and the servers it runs on. The gate checks it out there and runs your deploy command (`docker compose up -d --build` by default), by hand, or on every push to the branch through a webhook or polling. See "Deploy apps from git".

## Footprint

Measured on Docker 29 with the stack running:

| | |
|---|---|
| Image | about 20 MB (one Go binary on distroless) |
| Memory at idle | 5 to 13 MB (capped at 128 MB in compose) |
| CPU | about 0% between samples (host every 15 s, containers every 30 s) |
| Dependencies | Go standard library, `golang.org/x/crypto`, `golang.org/x/term` |
| Storage | one `state.json` plus a gzipped metrics file; no database |

For comparison: Coolify idles at 500 MB or more and Dokploy at about 350 MB (both need 2 GB of RAM), and Dockge + Nginx Proxy Manager + Beszel together use roughly 250 to 300 MB.

## How it fits together

```
Internet ──► nginx :80/:443 ──► your containers (by name, on their Docker network)
               │   ▲
               │   └── the gate writes  gate.d/gate-<domain>.conf, runs nginx -t, reloads
               └────── /.well-known/acme-challenge/ ──► gate (answers Let's Encrypt)

gate ──► /var/run/docker.sock   containers, logs, stats, exec nginx -t
     ──► /host/proc, /host/root  host metrics (read-only)
```

- The gate only ever writes files named `gate-*.conf` in its own folder. Hand-written nginx configs are never touched.
- Every change is tested with `nginx -t` first. If nginx rejects it, the previous files are put back, and you see nginx's own error message.
- If nginx and a target container share no Docker network, the gate connects nginx to one of the container's networks. Upstreams are resolved per request, so one stopped container never stops nginx from starting.
- Before asking Let's Encrypt for a certificate, the gate checks that `http://<domain>/` actually reaches it. Wrong DNS shows up as a clear message instead of using up Let's Encrypt's rate limits.

## Install

Needs Docker with the Compose plugin, ports 80 and 443 open, and DNS A records pointing at the server. No git clone: everything ships inside the image `ghcr.io/magdyelsayyad/mg-server-gate` (linux/amd64 and linux/arm64).

```bash
sudo mkdir -p /opt/mg-server-gate
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate:/out \
  ghcr.io/magdyelsayyad/mg-server-gate setup -bundled
cd /opt/mg-server-gate && sudo docker compose up -d
```

`setup` writes `docker-compose.yml`, `nginx.conf`, `.env` and the `state/` folder, and asks for the admin password (press Enter to generate one). `-bundled` makes the gate run its own nginx (`mg-gate-nginx`) on ports 80 and 443. See "Standalone install" below for every step. For a non-interactive install, pass the password with `-e GATE_ADMIN_PASSWORD=...` (leave out `-it`). Running `setup` again never touches `.env`, and only replaces the other files with `-force`.

Then from your own computer:

```bash
ssh -L 7070:127.0.0.1:7070 you@your-server
# open http://localhost:7070 and sign in with GATE_ADMIN_USER / GATE_ADMIN_PASSWORD from .env
```

### Open the gate directly on a port (no SSH tunnel)

Add `-port <n>` to `setup` to open the gate at `http://<server-ip>:<n>` from any browser:

```bash
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate:/out \
  ghcr.io/magdyelsayyad/mg-server-gate setup -bundled -port 8080
cd /opt/mg-server-gate && sudo docker compose up -d
# open http://<server-ip>:8080
```

This writes `GATE_BIND=0.0.0.0` and `GATE_PORT=8080` into `.env`. Any port works except 80 and 443, which nginx uses. If the port doesn't answer, allow it in your cloud provider's firewall or security group.

To do the same on a gate that's already installed, edit `/opt/mg-server-gate/.env`, set `GATE_BIND=0.0.0.0` and `GATE_PORT=<n>`, then run `sudo docker compose up -d`. Running `setup -port` again doesn't change an existing `.env`.

**The page is then open to the whole internet over plain HTTP, and anyone who signs in is root on the server.** Your password crosses the network unencrypted. As soon as you're in, add your IP under **Settings → Who can open the gate**, and give the gate an HTTPS domain (see "Give the gate its own address"). After that, set `GATE_BIND=127.0.0.1` again so the plain-HTTP port is closed.

**Update:** from the panel (see "Update from the panel" below), or on the server: `cd /opt/mg-server-gate && sudo docker compose pull && sudo docker compose up -d`. To stay on one version, set `GATE_IMAGE` in `.env` to a `:sha-<commit>` or `:<version>` tag.

### Update from the panel

**Servers → Check for updates** downloads the newest image for the core and every online agent and marks the ones that have one. **Update** on a row installs it on that server; **Update all** does the agents one at a time, then the core. Each server is unreachable for about a minute; websites keep running, since nginx is a separate container. After the core updates, the panel reloads and you sign in again.

How it works: the server pulls the image it was started from (`GATE_IMAGE`), and when that is newer it starts a short-lived helper container from the new image. The helper stops the gate or agent, creates it again with exactly the same settings on the new image, and waits for its health check. If the new version does not report healthy within two minutes, the helper removes it and starts the previous container again: the row then says **Last update failed**, with the helper's log under **Details**.

- An update also brings the bundled nginx's `nginx.conf` up to date, if it is still exactly as an earlier version wrote it. nginx tests the new file first; if it refuses it, the old one stays. An nginx you run yourself is never changed.
- A pinned `GATE_IMAGE` tag stays pinned: the panel only installs a newer build of that same tag. Change the tag in `.env` and run `docker compose up -d` to move to another one.
- A server whose image is built on the server itself (`mg-server-gate:local`) cannot update from the panel. Rebuild it there.
- Servers still on a version without the **Update** button need one update on the server first.
- While an update is pending, the running image is also tagged `:mg-previous`, so the helper can tell the image's settings from the container's. A successful update removes that tag.

### Build on the server instead (no registry)

To skip GHCR and GitHub Actions, build the image on the server itself:

```bash
git clone https://github.com/MagdyElsayyad/mg-server-manager.git ~/server-gate-src
cd ~/server-gate-src
sudo docker build --build-arg VERSION=$(git rev-parse --short HEAD) -t mg-server-gate:local .

sudo mkdir -p /opt/mg-server-gate
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate:/out \
  mg-server-gate:local setup -bundled -image mg-server-gate:local
cd /opt/mg-server-gate && sudo docker compose up -d
```

`setup -image` writes `GATE_IMAGE=mg-server-gate:local` into `.env`, so compose uses the local image and only pulls `nginx`.

**Update:** pull the source and rebuild, then recreate the gate. Don't run `docker compose pull`, because `mg-server-gate:local` exists in no registry.

```bash
cd ~/server-gate-src && git pull
sudo docker build --build-arg VERSION=$(git rev-parse --short HEAD) -t mg-server-gate:local .
cd /opt/mg-server-gate && sudo docker compose up -d
```

### Push an image to GHCR by hand (no GitHub Actions)

On Windows the scripts in `scripts/` do step 2 below for you, for both packages (step 1, the token, and step 3, making a new package public, stay manual). They check the tree is committed, set up a multi-platform builder, sign in (from `GHCR_TOKEN`, an existing `docker login`, or a hidden prompt), then build and push `:latest` and `:sha-<commit>`:

```powershell
.\scripts\publish.ps1                    # core, agent and deploy runner
.\scripts\publish-core.ps1               # only mg-server-gate
.\scripts\publish-agent.ps1              # only mg-server-gate-agent
.\scripts\publish-runner.ps1             # only mg-server-gate-runner
.\scripts\publish.ps1 -Version 1.2.0     # also tag :1.2.0
.\scripts\publish.ps1 -DryRun            # print the commands only
```

Other options: `-NoPush` (build only), `-NoLatest`, `-AllowDirty`, `-Platforms`. If PowerShell refuses to run scripts, run `Set-ExecutionPolicy -Scope CurrentUser RemoteSigned` once. To do it by hand instead:

Build on your own computer and push to `ghcr.io/magdyelsayyad/mg-server-gate`. Servers then install and update with the normal commands above.

**1. Create a token.** GHCR accepts only classic personal access tokens:

1. On GitHub, open **Settings → Developer settings → Personal access tokens → Tokens (classic)** (or go to https://github.com/settings/tokens).
2. Click **Generate new token → Generate new token (classic)**.
3. Give it a name (for example `ghcr-push`) and an expiration date.
4. Tick **`write:packages`**. GitHub ticks `read:packages` with it. Leave everything else unticked.
5. Click **Generate token** and copy it right away, because GitHub shows it only once.

**2. Sign in, build and push:**

```bash
echo '<your-token>' | docker login ghcr.io -u magdyelsayyad --password-stdin

docker buildx build --platform linux/amd64,linux/arm64 \
  --build-arg VERSION=$(git rev-parse --short HEAD) \
  -t ghcr.io/magdyelsayyad/mg-server-gate:latest \
  -t ghcr.io/magdyelsayyad/mg-server-gate:sha-$(git rev-parse --short HEAD) \
  --push .

# the agent: same command with --target agent
docker buildx build --platform linux/amd64,linux/arm64 --target agent \
  --build-arg VERSION=$(git rev-parse --short HEAD) \
  -t ghcr.io/magdyelsayyad/mg-server-gate-agent:latest \
  -t ghcr.io/magdyelsayyad/mg-server-gate-agent:sha-$(git rev-parse --short HEAD) \
  --push .
```

On Windows PowerShell, `\` doesn't continue a line, so use this instead. It breaks lines with a backtick:

```powershell
'<your-token>' | docker login ghcr.io -u magdyelsayyad --password-stdin

$sha = git rev-parse --short HEAD
docker buildx build --platform linux/amd64,linux/arm64 `
  --build-arg VERSION=$sha `
  -t ghcr.io/magdyelsayyad/mg-server-gate:latest `
  -t ghcr.io/magdyelsayyad/mg-server-gate:sha-$sha `
  --push .

# the agent: same command with --target agent
docker buildx build --platform linux/amd64,linux/arm64 --target agent `
  --build-arg VERSION=$sha `
  -t ghcr.io/magdyelsayyad/mg-server-gate-agent:latest `
  -t ghcr.io/magdyelsayyad/mg-server-gate-agent:sha-$sha `
  --push .
```

If buildx says multi-platform builds aren't supported, create a builder once with `docker buildx create --use`. Keep the token out of the repo and out of `.env` files. Revoke it from the same GitHub page when you no longer need it.

**3. Make the package public.** GitHub makes a package pushed by hand private, so servers can't pull it and `setup` fails with `error from registry: unauthorized`. You only need to do this once:

1. Open https://github.com/magdyelsayyad?tab=packages and click **mg-server-gate** (and later **mg-server-gate-agent**).
2. Click **Package settings** at the bottom of the right sidebar.
3. Under **Danger Zone**, click **Change visibility**, choose **Public**, type the package name to confirm, and click **I understand the consequences, change package visibility**.

Check it from any machine that isn't signed in to GHCR: `docker pull ghcr.io/magdyelsayyad/mg-server-gate:latest` should now work.

To keep the package private instead, sign in on each server before running `setup` or `docker compose pull`. Use a separate classic token with only `read:packages` ticked, not your push token:

```bash
echo '<read-token>' | sudo docker login ghcr.io -u magdyelsayyad --password-stdin
```

## Standalone install

On a fresh server with nothing on ports 80 and 443, the gate runs its own nginx (`mg-gate-nginx`) next to itself. These are the full steps, starting from an empty Ubuntu or Debian server.

**1. Install Docker** (skip this if `docker compose version` already works):

```bash
curl -fsSL https://get.docker.com | sudo sh
```

**2. Open ports 80 and 443** in the firewall and in your cloud provider's security group. With `ufw`:

```bash
sudo ufw allow 80/tcp && sudo ufw allow 443/tcp
```

Until the gate has its own domain, you reach it either through an SSH tunnel (the default) or directly on a port you choose with `-port` in step 4. Only in the second case does that port need to be open in your cloud provider's firewall.

**3. Point DNS at the server:** for each domain you will serve (for example `panel.example.com` and `app.example.com`), add an A record with the server's public IP.

**4. Write the files**, forcing the bundled nginx:

```bash
sudo mkdir -p /opt/mg-server-gate
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate:/out \
  ghcr.io/magdyelsayyad/mg-server-gate setup -bundled
```

Type an admin password of at least 12 characters, or press Enter to have one generated. A generated password is printed once and saved in `/opt/mg-server-gate/.env`. If you built the image on the server, end the command with `mg-server-gate:local setup -bundled -image mg-server-gate:local` instead. To open the gate directly in a browser without an SSH tunnel, add `-port 8080` (or any port other than 80 and 443) to the end of the command.

**5. Start the gate and its nginx:**

```bash
cd /opt/mg-server-gate && sudo docker compose up -d
sudo docker compose ps
```

You should see two containers, `mg-server-gate` and `mg-gate-nginx`. After about 30 seconds, `mg-server-gate` shows as `healthy`.

**6. Sign in.** If you used `-port 8080`, open `http://<server-ip>:8080`. Otherwise, open a tunnel from your own computer:

```bash
ssh -L 7070:127.0.0.1:7070 you@your-server
```

and open http://localhost:7070. Sign in with `GATE_ADMIN_USER` and `GATE_ADMIN_PASSWORD` from `.env`. Then follow "Give the gate its own address" below.

If `docker compose up` reports that port 80 or 443 is already allocated, something else is listening there. Find it with `sudo ss -ltnp 'sport = :80'`, stop it (for example `sudo systemctl disable --now nginx`), then run `docker compose up -d` again.

## Image updates

The **Containers** page marks containers whose image has a newer version under the same tag:

- **Update available**: the tag points to a newer image in its registry. Run `docker compose pull && docker compose up -d` in the project's folder on the server.
- **Newer image downloaded**: the newer image is already on the server, but the container still runs the old one. `docker compose up -d` creates it again.

A container that is not part of a compose project has to be created again from the new image, with the same settings.

The gate only tells you. It never pulls an image or restarts a container for this.

- It asks when you open the page and the last check is more than 12 hours old, or when you press **Check for image updates**. There is no check in the background. Each server asks for its own images.
- Only the same tag is compared: `postgres:16` is marked when `16` is rebuilt, not when `17` comes out. Images given by digest and images built on the server are left out.
- Before Docker 29.2, the containerd image store (the default on a new Docker 29) does not say which images were built on the server. The gate then asks the registry about those too, by name, and lists them under **could not be checked** when it does not have them. If a public image has the same name as yours, your container can be marked by mistake. An image from `docker load` can be treated the same way on newer versions.
- It asks the registry for the tag's digest and downloads nothing, which does not count as a pull on Docker Hub. When a registry says there are too many requests, the gate leaves it alone for as long as it asks (an hour if it does not say).
- It asks without signing in, so private images are listed under **could not be checked**. So are images from a registry on the server's own `localhost`, which the gate cannot reach from inside its container, and from one without HTTPS or with a certificate the gate does not trust.

## Use an nginx you already run

If an nginx container already serves ports 80 and 443, the gate can drive it instead of starting its own. `setup` picks it up on its own when it finds a container on port 80. You can also name it with `-nginx <container>`. In both cases `.env` gets `GATE_NGINX_CONTAINER=<container>`, and the bundled nginx is left out.

The gate never edits your nginx.conf, so nginx has to load the gate's folder. You do this once. Until it's done, domains you add in the gate won't work, and the gate's Nginx page shows "nginx is not loading the gate's vhosts" with the steps below, filled in with this server's own folders and container names, ready to copy.

**1. Mount the gate's folders into your nginx container, read-only.** In that container's compose file:

```yaml
    volumes:
      - /opt/mg-server-gate/state/vhosts:/etc/nginx/gate.d:ro
      - /opt/mg-server-gate/state/certs:/etc/nginx/gate-certs:ro
```

The container paths must stay exactly as shown, because the gate's vhosts refer to them. If you installed the gate somewhere else, change only the left side. On an agent server, the folder is `/opt/mg-server-gate-agent`.

**2. Include the folder inside the `http { }` block** of your nginx.conf:

```nginx
http {
    # ... your existing settings and server blocks ...
    include /etc/nginx/gate.d/*.conf;
}
```

**3. Recreate the container and test it.** A reload is not enough, because new mounts only take effect when the container is recreated:

```bash
sudo docker compose up -d --force-recreate <nginx service>
sudo docker exec <nginx container> nginx -t
```

**4. Check the gate.** You don't need to restart the gate. Within about 15 seconds it notices the new nginx container, reconnects it, and writes its vhosts. On the Nginx page, press **Check again**: **Gate vhosts loaded** should say **Yes**. If it doesn't:

- Make sure `GATE_NGINX_CONTAINER` in the gate's `.env` matches the container's name. If you changed it, run `sudo docker compose up -d` in the gate's folder.
- Press **Test** on the Nginx page and read nginx's error. The usual causes are a mistyped mount path, or an `include` placed outside `http { }`.

You don't add networks to your nginx's compose file. On start, the gate joins nginx to its own network so that Let's Encrypt challenges reach it, and it connects nginx to each target container's network when you add a domain. Those connections aren't in your compose file, so recreating nginx loses them. The gate checks nginx's container every 15 seconds and makes them again when it sees a new one. Any server blocks you already have stay as they are. Don't serve the same domain from both: when you add a domain, the gate warns you if one of your own configs already serves it. The Domains page lists the sites from your own configs too, view only.

## Telegram and ntfy alerts

Besides a webhook and email, the **Alerts** page can send to a Telegram chat and to an [ntfy](https://ntfy.sh) topic. Fill in the ones you want, save, then press **Send test alert**: it tries every channel you saved and names the ones that fail. The core sends the alerts of all servers and the results of deploys, so only the core needs to reach `api.telegram.org` or your ntfy server.

**Telegram**

1. In Telegram, send `/newbot` to **@BotFather**. It gives you the bot token.
2. Open a chat with your new bot and send it `/start`: a bot can't write to you first. For a group, add the bot and send `/start` there. For a channel, make the bot an admin.
3. Open `https://api.telegram.org/bot<token>/getUpdates` in your browser. The chat ID is the number after `"chat":{"id":`, with its minus sign if it has one. A public channel can use its `@name` instead.

**ntfy**

Enter the topic's address, such as `https://ntfy.sh/your-topic` or a topic on your own server. On the public ntfy.sh anyone who knows a topic can read it, so choose a name nobody can guess, or use a topic that needs an access token and enter that too. A token is sent only over `https://`, or over `http://` to an IP address on the gate's machine or local network (such as `http://192.168.1.20/alerts`). Problems are sent with high priority, "Resolved" with the default one.

The tokens are kept on the core. The panel never shows them again, agents never get them, and the encrypted settings backup includes them. An ntfy token is sent only to the server you entered it for. To remove the Telegram token, empty the chat ID and save. To remove the ntfy token, empty the topic URL or tick **Forget the saved token**.

## Telegram bot: storage and cleanup

The same bot can answer you. Set up Telegram alerts with **your own chat** as the chat ID (a number without a minus sign), then on the **Alerts** page, under **Telegram bot**, choose a PIN of 6 to 12 digits and enter your password.

- `/storage`, or the **Storage details** button under a disk alert, shows what takes a server's disk: images, volumes, logs, build cache, the biggest containers and volumes, and, on request, the largest folders.
- **Clean up** asks for the PIN, then removes the server's unused build cache and its untagged images (one pulled only by digest has no tag either). Nothing a container uses, no volume and no tagged image is removed, and logs are left alone.

The gate asks Telegram for new messages, so it needs no address that Telegram can reach. The bot answers only your chat: messages and button presses from anyone else get no reply, and it stays off for a group or channel. The bot deletes the message with your PIN, allows five tries in 15 minutes, and a cleanup waits two minutes for it. The PIN passes through Telegram's servers, so don't reuse your password. The PIN is not part of the settings backup, and changing the alerts' chat ID, from the form or by restoring a backup, switches the bot off until you set a PIN again.

Give each gate its own bot: Telegram delivers a bot's messages to one reader only.

## High traffic

- nginx reuses its connections to your app. For a container or a host name this needs nginx 1.27.3 or newer; for an IP or a host port, 1.15.3. An older nginx opens a new connection for each request.
- A domain can limit the **requests per second per visitor**. It is off by default. Bursts of twice the rate (at least 20 requests) are let through; beyond that nginx answers 429. Behind Cloudflare the visitor's own IP is counted. Behind another load balancer all visitors share one IP, so leave it off unless your nginx restores the real one.
- The gate never edits your own nginx.conf. In it, raise `worker_connections` and `worker_rlimit_nofile`, and set `ssl_session_cache` in the `http { }` block. [deploy/nginx.conf](deploy/nginx.conf) shows the values the bundled nginx uses.
- The bundled nginx gets a newer `nginx.conf` with the update of its gate or agent, by a reload that does not interrupt traffic. A file you edited is left as it is, and the Nginx page says so. To take the new one anyway, run `setup -force` in the same folder (`.env` is kept, `docker-compose.yml` and `nginx.conf` are rewritten), then press **Re-apply and reload** on the Nginx page.

## Crash alerts

An app that crashes and is started again at once looks healthy most of the time. So the gate also counts restarts: **5 within 10 minutes** raise an alert, for Docker containers and for the apps of a PM2 on the host. It says "Resolved" after 15 minutes without another restart, or when you stop the container yourself. It works on every server, and the switch is the one for containers in **Alerts → When to alert**.

- **Containers.** Only restarts by Docker's restart policy count. Restarting a container yourself, or deploying a new version, does not. A container killed for lack of memory has an alert of its own, at once.
- **PM2 apps.** The gate looks at each sample (`GATE_SAMPLE_INTERVAL`, 15 seconds) whether an app's process was replaced by another one, so the alert says "at least 5 times". PM2 stops restarting an app that keeps crashing right at its start: that raises an alert too, if the gate saw the app running at two samples before. It closes 15 minutes after the app runs again, or when you stop or remove it. An app you removed can take a while to be noticed, up to a day if it was down for long.
- An app that is broken from its first start, for example after a reboot or `pm2 update`, is **not** reported. In cluster mode each worker is counted on its own, so crashes spread over many workers can stay below the limit.
- Why a PM2 app is gone, and what its name is, the gate asks PM2 in a short-lived container, at most one a minute. If that fails, it tries again after 5 minutes and then less and less often. Until PM2 answers, an open alert stays open, and an app that is gone without one is not reported. The same question is not repeated at once for an app that goes away again within an hour: the alert that PM2 gave up on it then comes 15 minutes late or, for an app that does this again and again, later.
- For PM2 the reason for a restart is not known, so restarting an app yourself 5 times in 10 minutes counts, and so does a `cron_restart` every 2 minutes or less. With a sample interval above 2 minutes, only apps PM2 gave up on are found.
- The counts are kept in memory: after the gate or an agent restarts, counting starts over. An app PM2 gave up on before that is not reported. An alert that was already open stays open, and its 15 quiet minutes start again.

## Give the gate its own address

Once you can sign in (through the SSH tunnel or the direct port):

1. In **Settings → Who can open the gate**, click **Add my IP** and save. The gate refuses a list that would lock you out.
2. In **Domains**, add `panel.example.com` → container `mg-server-gate`, port `7070`, with HTTPS on. Use `7070` even if you chose another port with `-port`: that's the port inside the container. For a second lock at the nginx level, also put your IPs under "Only allow these IPs".
3. Open `https://panel.example.com`.

If `panel.example.com` is on Cloudflare, set its record to **DNS only** (grey cloud). See "Domains behind Cloudflare" below.

## Add more servers (agents)

One gate, the **core**, can control any number of other servers. Each of them runs **mg-server-gate-agent**, a small container with no UI and no sign-in. From the core you get everything you have on its own server: metrics, containers, logs, Docker clean-up, nginx, domains with Let's Encrypt, and alerts. Switch between servers with the **Server** menu at the top of the sidebar. The **Servers** page lists them all with CPU, memory, disk and online state.

Alerts are set once, on the core's own **Alerts** page, and cover every server. The core gives each agent its thresholds, collects what each agent finds, and sends the alerts through its own webhook, Telegram, ntfy and email, naming the server. It also sends an alert when an agent stops answering for longer than the "For (minutes)" setting, and another when the agent answers again. An agent's own Alerts page shows its alerts and the limits it was given, but you can't change them there.

```
your browser ──► core (mg-server-gate) ──mutual TLS──► agent :<port>  (server 2)
                                        └─mutual TLS──► agent :<port>  (server 3)
```

Normally the core connects to the agent. An agent the core cannot reach connects to the core instead (see "Agents behind NAT"), over the same mutual TLS. The agent's port answers only the core:

1. **Address allowlist.** The agent closes every connection that doesn't come from the addresses you give at install (`-allow`), before reading a single byte.
2. **Mutual TLS with pinned certificates.** The token carries the fingerprint of the core's certificate, so the agent accepts no other client. The core pins the agent's certificate the first time they talk. It accepts that certificate only after the agent proves it holds the token's secret for that exact certificate.
3. **Token.** It's made in the core, one per server. A new token cuts off the old one at once.

**1. In the core,** open **Servers → Add server**. Enter a name, the new server's IP or domain (where the core will connect), and a port for the agent, for example `7443`. Any port works except 80 and 443. You get a token and an install command.

**2. Check the `-allow` address in that command.** It must be the core's **public IP: the address the core connects from**. The core fills in the public IPs on its own network interfaces. On a server behind 1:1 NAT (AWS, Google Cloud, Azure), the interfaces carry only private addresses, so the core uses the IP you opened the panel on if it's public. Otherwise it leaves `<this-core's-public-ip>`, and you type the IP in the field above the command. To find it, run `curl -4 ifconfig.me` on the core server. Several entries are comma separated.

Use an IP, not a domain. A domain behind Cloudflare's proxy (orange cloud) or any other proxy resolves to the proxy's addresses, not to the core. The agent then refuses the core, and the Servers page says `closed the connection`. A domain works only if it points straight at the core (DNS only, grey cloud). The agent looks it up again every 5 minutes.

**3. On the new server,** with Docker installed, run the command. It looks like this:

```bash
sudo mkdir -p /opt/mg-server-gate-agent
sudo docker run --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate-agent:/out \
  ghcr.io/magdyelsayyad/mg-server-gate-agent setup -bundled \
  -token 'sga1.…' \
  -port 7443 \
  -allow '203.0.113.10'
cd /opt/mg-server-gate-agent && sudo docker compose up -d
```

`-bundled` gives the agent its own nginx, `mg-agent-nginx`, on ports 80 and 443. If the command from the core has no `-bundled`, add it right after `setup`. Leave it out only when you want the agent to drive an nginx you already run (see "Use an nginx you already run"). Without it, setup drives whichever container holds port 80 at install time. If that's an app's own nginx, and the app later moves off port 80, nothing serves your domains. See "Agent drives the wrong nginx" below.

**4. Open the port in the cloud firewall or security group for the core's IP only.** If the server will host websites, open 80 and 443 to everyone, as for the core. The agent's allowlist always applies, but a firewall rule is a good second lock.

With `ufw`, note that Docker-published ports skip ufw's rules. `ufw allow from <core-ip> to any port 7443` is harmless but does nothing, and other addresses still reach the port. To make the firewall block them, add a rule to Docker's `DOCKER-USER` chain through ufw. Replace `7443` and `203.0.113.10` with your port and the core's IP, and run this once (paste it whole):

```bash
sudo tee -a /etc/ufw/after.rules > /dev/null <<'EOF'

*filter
:DOCKER-USER - [0:0]
-A DOCKER-USER -p tcp -m conntrack --ctorigdstport 7443 --ctdir ORIGINAL ! -s 203.0.113.10 -j DROP
COMMIT
EOF
sudo ufw reload
sudo iptables -L DOCKER-USER -n -v    # shows the DROP rule
```

`ufw reload` loads it only while ufw is active (`sudo ufw status`). Before `sudo ufw enable`, run `sudo ufw allow OpenSSH` so you don't lock yourself out.

Within about 15 seconds the server shows as **Online** in the core. If it doesn't, the Servers page shows why:

- **Timed out:** nothing is listening on the port, or a firewall drops the core.
- **Closed the connection:** the agent refused the core. Run `cd /opt/mg-server-gate-agent && sudo docker compose logs --tail 20` on the agent.
  - `refused N connection(s) from addresses not in GATE_AGENT_ALLOW (latest X.X.X.X)`: the core connects from `X.X.X.X`. Put that IP in `.env`, for example `sudo sed -i 's/^GATE_AGENT_ALLOW=.*/GATE_AGENT_ALLOW=X.X.X.X/' .env`, then run `sudo docker compose up -d`. Check `grep GATE_AGENT_ALLOW .env` too: a domain there is the usual cause (see step 2).
  - No `refused` line: the token is out of date. Click **New token** in the core and set it as below.

`setup` options:

| Option | Meaning |
|---|---|
| `-token` | The token from the core (required). |
| `-port` | Host port the core connects to (required, not 80 or 443). |
| `-allow` | The core's public IP or CIDR, comma separated (required). A domain only if it isn't behind a proxy. |
| `-bind` | Host address to publish the port on. Default `0.0.0.0`; give a private IP if the core reaches this server over a private network (VPC, WireGuard). |
| `-bundled` / `-nginx <name>` | Same as for the core: run the agent's own nginx (`mg-agent-nginx`) on 80/443, or drive an nginx container you already run. Without either, setup picks the container on port 80 if there is one. |
| `-image`, `-force`, `-dir` | Same as for the core. |

**Agent settings** (`/opt/mg-server-gate-agent/.env`, apply with `sudo docker compose up -d`):

| Variable | Meaning |
|---|---|
| `GATE_AGENT_TOKEN` | The token from the core. Paste a new one here after **New token** in the core. |
| `GATE_AGENT_ALLOW` | The only addresses allowed to connect: the core's public IPs or CIDRs (a domain only if it isn't behind a proxy). |
| `GATE_AGENT_BIND` / `GATE_AGENT_PORT` | Where the control port is published on the host. |
| `GATE_IMAGE`, `COMPOSE_PROFILES`, `GATE_NGINX_CONTAINER`, `GATE_ACME_*`, `GATE_SAMPLE_INTERVAL`, `GATE_HTTP_PORT`, `GATE_HTTPS_PORT` | Same meaning as for the core. |

**Update an agent:** click **Update** on its row in **Servers** (see "Update from the panel"), or on the server: `cd /opt/mg-server-gate-agent && sudo docker compose pull && sudo docker compose up -d`. Keep the core and its agents on the same version: the Servers page flags an agent whose version differs.

**Move an agent to another core, or replace a lost token:** in the core, click **New token** (or add the server again on a new core), then set `GATE_AGENT_TOKEN` in the agent's `.env` to the new token and run `sudo docker compose up -d`.

**If the core's `state/` folder is lost,** it gets a new certificate, and every agent refuses it. Add each server again and give each agent its new token. Back up `/opt/mg-server-gate/state/data/state.json` to avoid that.

**Remove a server:** click **Remove** in the core, then on that server run `cd /opt/mg-server-gate-agent && sudo docker compose down`.

### Agents behind NAT

Normally the core connects to the agent. If the core can't reach a server (it's behind NAT, on a home line, or behind a firewall that only lets connections out), its agent can connect to the core instead. This is off until you turn it on, on both sides:

```
server behind NAT ──agent opens the connection──► core :7444
                  ◄──then the same mutual TLS as before, over that connection──
```

**1. On the core server,** open a link port. Set `GATE_LINK_LISTEN` in `.env`, and publish the port in a file of its own, which `setup -force` leaves alone. The commands below write that file new: if you already have a `docker-compose.override.yml`, add these lines to it by hand instead.

```bash
cd /opt/mg-server-gate
sudo sed -i '/^GATE_LINK_LISTEN=/d' .env
echo 'GATE_LINK_LISTEN=:7444' | sudo tee -a .env
sudo tee docker-compose.override.yml <<'EOF'
services:
  gate:
    environment:
      GATE_LINK_LISTEN: ${GATE_LINK_LISTEN:-}
    ports:
      - '7444:7444'
EOF
sudo docker compose up -d
```

Open that port in the core's cloud firewall too. If you know which addresses your agents come from, allow only those.

**2. In the core's panel,** open **Servers → Add server** and tick **This server cannot be reached from the core: let it connect**. The install command then has `-connect '<core-ip>:7444'` in place of `-port` and `-allow`. Run it on the new server. Its agent opens no control port. Use the core's IP, or a domain that points straight at it: Cloudflare's proxy doesn't pass this port on.

**To change an agent that is already installed,** first change the box under **Edit** in the panel, then the agent's `.env`. The panel shows these steps when you save. The install command alone doesn't do it, because `setup` never changes an existing `.env`.

- To let it connect: tick the box, and add `GATE_AGENT_CONNECT=<core-ip>:7444` to `.env`.
- To go back: untick the box, remove that line, and set `GATE_AGENT_ALLOW=<core-ip>` and `GATE_AGENT_PORT=<port>`.

Then let `setup` write the `docker-compose.yml` that fits (without or with the control port), and restart. These commands also fetch the newest image, because an agent older than this option ignores `GATE_AGENT_CONNECT` and says nothing about it. If `GATE_IMAGE` in `.env` names an older version, change that first.

```bash
sudo docker run --pull always --rm -it \
  -v /var/run/docker.sock:/var/run/docker.sock \
  -v /opt/mg-server-gate-agent:/out \
  ghcr.io/magdyelsayyad/mg-server-gate-agent setup -force
cd /opt/mg-server-gate-agent && sudo docker compose pull && sudo docker compose up -d
```

How it works:

- The agent keeps three connections waiting, and the core takes one when it needs it. If that one breaks, the core takes the next, so a cut connection doesn't show the server as offline. Both sides notice a dead connection within about 45 seconds. While the core is down, the agent tries again after about a second, then less and less often, down to every 30 seconds.
- The core and the agent check each other's certificates exactly as in the usual direction. Before that, the agent proves that it holds the token without sending it, so strangers can't get on the list of waiting agents. Connections that haven't done so yet are limited to 128 in all and 16 per address, for 5 seconds each. When those places are full, the oldest one is closed to make room, so silent connections from the agent's own network don't keep it out.
- Removing the server, or **New token**, cuts its connections at once.
- **The link port is one more port of the core that others can reach,** and `GATE_AGENT_ALLOW` plays no part here: someone who steals a token could connect as that server from anywhere. If a token leaks, make a new one.
- **When the core moves to another machine,** a restored backup brings these servers and their tokens, but not `GATE_LINK_LISTEN` or the published port: do step 1 on the new core too. The agents keep calling the old address until you change `GATE_AGENT_CONNECT` on each of them and run `sudo docker compose up -d` there. If you may move one day, use a domain that points straight at the core: the agent looks it up again on every try, so changing its DNS record and stopping the old core is enough.

If the server stays offline, `sudo docker logs mg-server-gate-agent` on it says why. A line with `agent: control port` there means that it still waits for the core to connect: its version is too old, or `docker-compose.yml` was not written again. A private network such as WireGuard or Tailscale, with `-bind`, also works and needs no open port on the core.

| Variable | Where | Meaning |
|---|---|---|
| `GATE_LINK_LISTEN` | core | Where agents may connect, for example `:7444`. Empty: off. |
| `GATE_AGENT_CONNECT` | agent (`setup -connect`) | The core's `host:port`. The agent then connects there, opens no control port and doesn't need `GATE_AGENT_ALLOW`. |

### Agent drives the wrong nginx

Signs: the agent's **Nginx** page in the core names an app's nginx (for example `myapp-nginx`) instead of `mg-agent-nginx`. It says "nginx is not loading the gate's vhosts", **Gate vhosts loaded** is **No**, and domains don't answer even though every app container is up. This happens when the agent was installed without `-bundled` while an app's nginx held port 80.

On the agent server:

```bash
grep -E 'COMPOSE_PROFILES|GATE_NGINX_CONTAINER' /opt/mg-server-gate-agent/.env
# wrong: COMPOSE_PROFILES=  (empty)  and  GATE_NGINX_CONTAINER=<app>-nginx

cd /opt/mg-server-gate-agent
sudo sed -i 's/^COMPOSE_PROFILES=.*/COMPOSE_PROFILES=bundled/; s/^GATE_NGINX_CONTAINER=.*/GATE_NGINX_CONTAINER=mg-agent-nginx/' .env
ls nginx.conf     # if it's missing, run the install command again with: setup -bundled -force ... (.env is kept)
sudo docker compose up -d
sudo docker ps --format '{{.Names}}\t{{.Ports}}' | grep -E 'mg-agent-nginx|mg-server-gate-agent'
# mg-agent-nginx must show 0.0.0.0:80->80/tcp and 0.0.0.0:443->443/tcp
```

If `up` says port 80 or 443 is already allocated, the app's nginx still holds it. Move the app to another port, or bind it to `127.0.0.1`, then run `up` again. To find the owner, run `sudo ss -ltnp 'sport = :80'`.

Then, in the core with that server selected, open the **Nginx** page. It should name `mg-agent-nginx`, and **Gate vhosts loaded** should say **Yes**. Open each domain under **Domains** and press **Save**. Saving connects `mg-agent-nginx` to the target container's network and issues the certificate. Don't mount the gate's folders into the app's nginx: once it's off 80/443, it can't serve your domains or get certificates.

## Compose files

On the **Containers** page, every compose project has a **Compose file** button. It shows the project's file as it is on the server. A `.env` next to it is mentioned, never shown.

When the project is one the gate can change, you can also:

- **Edit the file.** **Review changes** shows what is different before anything is saved. Docker Compose checks the new file first (`docker compose config`): if it does not accept it, nothing changes. The new file keeps the old one's owner and mode, and the last file that worked stays next to it as `<name>.gate-backup`.
- **Save and apply** also runs `docker compose up -d`. If that fails, the log says why and **Put the old file back and apply it** goes back to the last file that worked, also after several failed tries. The failed edit then takes its place as `<name>.gate-backup`.
- **Redeploy** runs `docker compose up -d` with the file as it is. If that fails for a file you only saved before, the same button takes you back. It is also there when you open the file again later, as long as that file has not been started from here.

The gate changes nothing, and says why, when:

- the folder is a git checkout: edit the file in its repository
- the project is made of more than one compose file, or the file is a symbolic link or outside the project's folder
- its `.env` (or the file given with `--env-file`) is a link that leads out of the project's folder
- an override file (`compose.override.yml`) is there but not used, or the project's containers were started from different files or folders
- it is the project of the gate, of the agent, or of the nginx it drives

Good to know:

- The work is done by a short-lived container from the runner image (see `GATE_RUNNER_IMAGE`), with the Docker socket and the project's folder mounted at the same path. It is stopped after 20 minutes. Anything the file reads from outside that folder is not there. An `env_file` in another place makes the check fail; one with `required: false` would be skipped without a word, so the gate stops and asks before it applies the file (a runner image of your own needs Docker Compose 2.35 or newer to tell; with an older one the gate asks whenever the file has `required` in it). It does not notice a link that leads out of the folder in two rarer places: the `.env` of a subfolder used with `include:`, and a linked subfolder that holds an optional `env_file`. Their values would be missing.
- Variables come from the project's `.env`, or the file it was started with (`--env-file`). Variables from your own shell are not known. If one used as `${NAME}`, or only named under `environment:`, has no value, the gate stops and asks before it applies the file. It cannot see a name without a value inside an `env_file`, or in the `args:` of a `build:`: Docker Compose leaves those out without a word. A secret made from a missing variable (`environment:` under `secrets:`) is not seen either: `up` then fails once the container has to be recreated, and putting the old file back does not help. So keep such values in `.env`. A file that uses `~` or `$HOME` can be saved but not applied from here.
- "Worked" means that `docker compose up -d` run from here succeeded, or that the file was not written by the gate. A file that was saved but not applied from here, or that failed, is kept as `<name>.gate-replaced` when the next one replaces it. A small hidden file, `.<name>.gate-pending`, marks it until then.
- `up -d` starts as many containers of a service as the file asks for: extra ones from `--scale` are removed.
- Images from a private registry must already be on the server, as your `docker login` is not used.
- `up -d` can recreate containers that did not change when the server's own Docker Compose has another version. Containers of services you removed from the file keep running: remove them on the Containers page.
- A profile given on the command line (`--profile`) is not known: changes to its services are saved, but the job says it succeeded without applying them. Set `COMPOSE_PROFILES` in the project's `.env` instead.
- There is no `docker compose down`, and new projects are not made here.

## Deploy apps from git

The **Apps** page deploys git repositories to your servers: the core's own and any agent. An app is one repository, one branch and one way of signing in, deployed to one or more **servers**. Each server entry is a folder on a server, with its own deploy command, `.env` and variables. Every deploy checks the branch out in that folder and runs that entry's deploy command there.

### Add an app

1. **Apps → Add app.** Give the app a name, the repository URL and branch, and pick how the gate signs in:
   - **Deploy key** with the SSH URL (`git@github.com:owner/repo.git`). The gate makes a key for this app. After saving, the app shows the public key: add it under the repository's **Settings → Deploy keys**, with write access off. One key per app, read-only, for that one repository.
   - **Access token** with the HTTPS URL (`https://github.com/owner/repo.git`): a fine-grained token with *Contents: read* on the repository. It is sent only to that repository's host. For a host other than GitHub or GitLab, type it as `user:token`.
   - **Public repository:** no sign-in, with the `https://` URL. Plain `http://` repositories are refused.

   **Variables for every server** (optional) are set for every server's deploy command (see variables below).

   **Deploy one by one** (on by default) matters when the app is on the same server more than once: each copy there waits for the one before it to finish, whether that one succeeded or failed. Turn it off to deploy them at the same time. Different servers always deploy at the same time.
2. Saving opens the app's own page. Press **Test access** there to check that the gate can read the branch.

### Add a server to the app

On the app's page, **Servers → Add server** opens a dialog:

1. **Server** and **Folder:** where the checkout lives on that server's host, for example `/opt/apps/shop`. The first deploy creates it. Files git doesn't track (a `.env`, data folders) are left alone on every deploy. One folder of one server holds one checkout: the gate refuses a folder that this app, or another one, already uses on that server. Add the same server again with another folder to run a second copy there, for example `/opt/apps/shop` for production and `/opt/apps/shop-staging` for staging.
2. **Deploy command:** runs in that folder after the checkout. The default is `docker compose up -d --build --remove-orphans`. For your own script, write `./deploy.sh` (or `bash deploy.sh`). Lines run in order and the deploy stops at the first that fails. `MG_COMMIT`, `MG_BRANCH`, `MG_APP`, `MG_DIR` and `MG_SERVER` are set.
3. **Deploy on every push** decides whether this entry gets every push to the branch. The others are deployed only when you press **Deploy**, which lets you, for example, auto-deploy staging and deploy production by hand. The **time limit** (default 20 minutes) stops a deploy that hangs.
4. **Pause peak recording while deploying** (on by default) keeps a build's load out of the **Peak usage** of that server and its containers. Charts and alerts still see it. A server with an agent needs the agent updated for this.
5. **Environment variables** (optional): `NAME` / value pairs set for the deploy command only. Build steps see them, and docker compose fills `${NAME}` in the compose file with them (build args included). They are not written to disk, and the log lists only their names. They are added to the app's variables for every server, and one with the same name replaces the shared one here (for example a different `API_URL` on staging and production). Tick **Secret** to hide a value in the panel once saved; leave a saved secret's box empty to keep it. Paste `KEY=value` lines into a name box to add many at once. Names starting with `MG_` or `GIT_`, and `PATH`, `HOME` and `DOCKER_HOST`, are reserved.
6. **.env file** (optional): written as `.env` in the folder before every deploy, readable only by root. Leave it empty to keep a `.env` you put on the server by hand.

**Copy settings from** starts a new entry with another one's command, `.env` and variables. Secret values are never sent back to the panel, so type those again. **Edit** changes an entry, and **Remove** stops deploying there and clears its history there, leaving its containers and folder in place.

Apps saved by an older version move over on their own: each server gets the app's former folder, command, `.env` and time limit, and its own `.env` and variables stay as they were.

### Deploy on push

Both triggers deploy only to the servers with auto-deploy on, and only for the app's branch.

**Webhook** (instant). In the repository: **Settings → Webhooks → Add webhook**:
- *Payload URL:* the URL the app shows, `https://<the gate's domain>/hooks/<app id>`
- *Content type:* `application/json`
- *Secret:* the secret the app shows
- *Events:* just the push event

GitLab (Settings → Webhooks, *Secret token*, push events), Gitea and Forgejo work the same way. GitHub must be able to reach the gate, so give the gate an HTTPS domain first (see "Give the gate its own address"). `/hooks/` is the one path open past the IP allowlist, and every delivery must carry the app's signature. If the gate's domain has "Only allow these IPs" set in nginx, GitHub is blocked there: use polling instead, or allow GitHub's hook addresses.

**Polling** (no inbound access). Tick *Also check the branch every N minutes*. The core asks the git server for the branch's tip (like `git ls-remote`) and deploys a new commit. Use it when the gate has no public address. Webhook and polling can be on together: a commit is deployed once.

### How a deploy runs

```
push ─► webhook /hooks/<app> ─┐
        or polling ───────────┴─► core ──► each auto-deploy server (the core's own, or an agent over mutual TLS)
                                             └─► runner container:  git fetch + checkout in /opt/apps/<app>
                                                                    then the deploy command, with the host's Docker
```

- The core holds each app's settings and credentials. It sends them with each deploy, and no server keeps them. The runner gets its key or token as a file, deletes it after the checkout, and the credentials never show in `docker inspect`.
- Each deploy runs in a short-lived container from `ghcr.io/magdyelsayyad/mg-server-gate-runner` (git, ssh, bash, and the docker CLI with compose), with the host's Docker socket and the app's folder mounted at the same path. Relative bind mounts in your compose file point at the right place on the host, and the compose project name is the folder's name, as when you run `docker compose` there yourself.
- Your command runs **inside that container**, not on the host shell: use the docker CLI, not `systemctl` or host packages.
- An SSH git server's host key is pinned on first contact. GitHub's and GitLab's published keys are built in.
- One deploy per folder at a time: two folders of one app on one server deploy side by side. A push that arrives during a deploy runs right after it, and only the newest one waits. **Cancel** stops a running deploy, and the **time limit** stops one that hangs.
- **History** shows the last 10 deploys in that folder, with their logs. **Roll back** goes back to an earlier version, and **Deploy again** runs a version once more (see [Check that the app came up](#check-that-the-app-came-up)).
- Failed deploys, automatic deploys, and the first success after a failure are sent through the alert channels: webhook, Telegram, ntfy and email (Alerts page).
- Deleting an app stops deploying it and clears its history. Its containers and folders stay on the servers. **Duplicate** copies the repository, access and shared variables, not the servers: add those to the copy in other folders.
- Keep the core and its agents on the same version. An older agent still deploys, but it runs one deploy of an app at a time even across folders, and shows all of the app's runs in each folder's history.

### Check that the app came up

Without this check, a deploy succeeds when its command exits with 0, even if the app dies a second later. Turn on **Check that it came up** in a server's **Edit** dialog, with how long to wait (60 seconds by default, 10 to 600). It is off for the servers you already have. For a new one it is ticked while the deploy command is the default one.

After the command, the deploy looks at the docker compose containers started from the app's folder, or from a folder inside it that is not another app's checkout:

- It **succeeds** when every container runs (and is healthy, if it has a health check) or has exited with 0, such as a migration, and nothing changes for 10 seconds.
- It **fails** at once when a container is unhealthy or exited with an error, and at the end of the wait when one still starts or keeps restarting. The log shows the container's last 20 lines, and the message names it: `web is unhealthy`.

Containers that were already stopped and that the command left alone do not count, nor do those of `docker compose run` or the ones the command itself stopped, such as the old half of a blue/green deploy. (A stopped app that ends with an error code of its own, not 143 or 137, does count: remove it with `docker compose rm -sf`.) With no compose containers, the log says there was nothing to check and the deploy succeeds. A failed check stops nothing and undoes nothing: the new containers stay as they are. An app that dies later than those 10 seconds is not noticed. Give it a health check in its compose file: the deploy then waits until the app really answers, not only until it has started. The wait is part of the deploy's time limit: with the 10 seconds that everything must stay up, and time for the checkout and the command, it must be at least 40 seconds shorter. A server with an agent needs the agent updated: an older one deploys without the check, and the server's row then says so.

To go back, press **Roll back** on an earlier version in **History**. It checks out that commit and runs the deploy command again. It does not bring back the database, the `.env` file or the image of that time, and the next push deploys the newest commit again.

## Backup and restore

**Settings → Backup and restore → Download encrypted backup** saves one JSON file with everything the gate is set up with: the servers and their tokens, the core's certificate that the agents trust, apps with their deploy keys and tokens, the domains of every server (read from each agent), alerts and the allowlist. A server that can't be reached is left out of the file, and the page says which.

Because the file holds every secret, the gate asks for your password again and for a passphrase of at least 12 characters, and encrypts the file with it (Argon2id and AES-256-GCM). Only the date and how many servers, apps and domains it holds are readable without the passphrase. Keep the passphrase apart from the file: without it the backup cannot be restored. Files made before backups were encrypted still restore.

**Restore from file** replaces all of that with the file's contents:

1. Pick the file and enter its passphrase. The core's own domains go first. If nginx refuses them, nothing is changed.
2. Then the servers, apps, alerts and allowlist. A file whose allowlist doesn't include your IP is refused, so a restore can't lock you out.
3. Then each linked agent gets its domains back. The page lists every server with the result.

Not in the file: the sign-in (it always comes from `.env`), certificates (issued again from Let's Encrypt after the restore), the Let's Encrypt account, metrics history, and the database backup settings with their password (keep that password apart, see "Database backups"). A domain whose container doesn't exist yet on its server is restored switched off. Turn it on once the app is deployed. Deploys that were running when the backup was made are marked as interrupted.

To move the gate to a new machine, install it there, restore the file, and point the agents' firewalls (`-allow`) at the new core's IP. The agents keep trusting it because the backup carries the old core's certificate.

## Database backups

**Backups**, on each server's own menu, backs up the PostgreSQL (also PostGIS, TimescaleDB and pgvector), MySQL and MariaDB containers of that server once a day, and proves the backups by restoring them. MongoDB, Redis and plain volumes are not covered.

1. **Settings:** choose where the backups go, at what time (the server's own time zone), and how many to keep (7 daily and 4 weekly by default, and always every backup of the last two days). They go to a folder on the server or to any S3-compatible bucket. The folder may not be, or lead through a link to, a system folder such as `/etc`, and may not be inside a folder only its owner can enter, such as most home folders: the gate could not check it there. A folder on the same disk does not help when that disk is lost; the page warns about it. Give every server its own folder or prefix: servers that share one wait for each other, and need the same password.
2. **Keep the password.** The gate makes a password that encrypts every backup and shows it once; **Show password** shows it again, after asking for your admin password (and the two-factor code, when it is on). Put it in a password manager, *outside this server*: if the server and the password are both lost, nobody can open the backups. The gate's own settings backup does not hold it. Going back to a gate version without database backups erases it from the server the next time that version saves a setting, so copy it first.
3. **Switch on** the databases to back up. A database is known by its container's name. **History** shows its last 30 runs with their logs, and can give it a time of its own.

How it works:

- Each backup is a full dump (`pg_dumpall`, or `mysqldump`/`mariadb-dump --single-transaction --all-databases`) of everything in that database server, users included, taken while it runs. It is stored with [restic](https://restic.net), encrypted and without repeating what is already there. If the dump fails, nothing is saved and the last good backup stays.
- Once a day is more than two days old, only its newest backup is kept. After an accident, restore within two days if you need the earlier backup of that same day.
- If the backups are gone from a destination that had them, the backup fails instead of starting again there, because a disk that is not mounted looks the same. If they were deleted, tick **Start a new repository** in the settings. If the earlier backups turn out to be there still, the next backup fails once and says so, and the gate goes on with them and their password.
- A backup that is due while Docker does not answer is made as soon as it does.
- The work runs in a short-lived container from the runner image, one at a time on each server, for at most 6 hours. The dump never passes through the gate. The gate has to be able to sign in with what the database container's own environment says (`POSTGRES_USER`, `MYSQL_ROOT_PASSWORD`, `MARIADB_ROOT_PASSWORD`, or their `_FILE` forms), and that password never leaves the container. A root password changed later inside MySQL makes the backup fail with "Access denied".
- **Test restore** loads the last good backup into a throw-away database made from the same image, with no network, compares the number of tables in each database with what was there when it was backed up, and removes it. Your real database is not touched. Settings can run this once a week. It needs free disk space for a second copy.
- A failed backup or restore test, and a database with no good backup for 26 hours (whatever the reason), is reported through the channels under **Alerts** on the core's own server. On other servers it only shows on their Backups page.
- The S3 key needs to read, write, list and delete. Whoever takes over the server has that key too, so turn on versioning or object lock at the provider.

**Restore by hand.** The gate has no button that restores over a running database. **History → Restore by hand** shows the commands for that database; they also name this server (`--host`), in case others share the destination. For PostgreSQL and a folder they are:

```bash
read -rsp 'Backup password: ' RESTIC_PASSWORD; export RESTIC_PASSWORD
# list the backups, then write the newest to a file (delete it afterwards)
docker run --rm -e RESTIC_PASSWORD -v /var/backups/databases:/repo --entrypoint restic \
  ghcr.io/magdyelsayyad/mg-server-gate-runner:latest -r /repo snapshots --tag shop-db
docker run --rm -e RESTIC_PASSWORD -v /var/backups/databases:/repo --entrypoint restic \
  ghcr.io/magdyelsayyad/mg-server-gate-runner:latest -r /repo dump latest --tag shop-db /shop-db.sql > shop-db.sql
# load it into a new, empty container with the same POSTGRES_USER, then point your app at that one
# (errors that this role or database already exists are expected)
docker exec -i new-database sh -c 'exec psql -U "${POSTGRES_USER:-postgres}" -d postgres' < shop-db.sql
```

This works without the gate, from any machine with Docker (or restic 0.17 or newer) that can reach the backups. TimescaleDB needs [steps of its own](https://www.tigerdata.com/docs/self-hosted/latest/backup-and-restore) around the last command. After reinstalling the gate, enter the old password under **Settings → Backup password** to go on with the same backups. The new gate does not clean up those made before: they stay until you remove them with `restic forget`.

If you set `GATE_RUNNER_IMAGE` to an image of your own, add `restic` (0.17 or newer) to it.

## Moving from "Server Gate" to "MG Server Gate"

The images, containers, compose projects and Docker networks now carry the `mg-` prefix: `ghcr.io/magdyelsayyad/mg-server-gate`, container `mg-server-gate`, nginx `mg-gate-nginx`. The settings in `.env` keep their names, and `state/` is reused as is. To move an existing install:

```bash
cd /opt/server-gate
sudo sed -i 's#^GATE_IMAGE=.*#GATE_IMAGE=ghcr.io/magdyelsayyad/mg-server-gate:latest#' .env
sudo docker compose down
sudo docker run --rm -it -v /var/run/docker.sock:/var/run/docker.sock -v "$PWD:/out" \
  ghcr.io/magdyelsayyad/mg-server-gate setup -force
sudo docker compose up -d
```

`setup -force` rewrites `docker-compose.yml` and `nginx.conf` and leaves `.env` alone. If `.env` says `GATE_NGINX_CONTAINER=gate-nginx`, the bundled nginx keeps that name, which works. Change it to `mg-gate-nginx` to match the new names. You can also keep the folder `/opt/server-gate`, or move it to `/opt/mg-server-gate` while the stack is down.

## Security

The gate holds the Docker socket, so **anyone who can sign in is effectively root on the server.** With agents, that means root on every linked server too, so the core's password and allowlist protect them all. It is built around that:

- Sign-in is a username and password, set in `.env` (`GATE_ADMIN_USER`, `GATE_ADMIN_PASSWORD`, at least 12 characters). The gate stores only a bcrypt hash and re-applies `.env` at every start. Use a long random password, and turn on [two-factor sign-in](#two-factor-sign-in): without it, the password and the IP allowlist are the only locks. Keep `.env` readable only by root (`setup` creates it with mode 600).
- An IP allowlist (from `GATE_ALLOWED_IPS` plus the list in Settings) is checked before anything else. Only `/healthz`, the ACME challenge path and app webhooks (`/hooks/<app id>`) are open to everyone. A webhook is refused unless it carries the app's HMAC signature (or GitLab token), and it can only deploy the app's own branch to the servers you chose. A webhook never deploys the commit its body names: the core reads the branch's tip from the git host and deploys that, so a delivery sent again later can't roll an app back. Each delivery ID is accepted once, and an address that keeps sending wrongly signed deliveries to an app is refused for 15 minutes.
- App deploy keys, access tokens and `.env` contents are stored in the core's `state.json` (mode 600). Back it up and keep it private.
- Sign-ins are limited to 8 failures per IP per 15 minutes. The IP is the connection's own unless it comes from the gate's nginx (or `GATE_TRUSTED_PROXIES`), so a client can't pick another one with `X-Forwarded-For`. Behind nginx, with Cloudflare trusted (**Settings → Cloudflare**), Cloudflare's edge is skipped too, so a visit through Cloudflare counts against the visitor, not the edge server. Sessions live in memory for 12 hours, so a restart signs everyone out.
- Changes require a custom header and a same-origin check (CSRF). Cookies are `HttpOnly` and `SameSite=Strict`. The UI is served with a strict Content-Security-Policy, and API answers with one that runs no script at all. What an agent answers passes through the core with only the headers the panel needs and a known content type, so a compromised agent can't run code in the panel.
- Domain names, container names, IPs and ports are checked against strict patterns before they reach an nginx file. "Extra nginx directives" is the one free-form field: it may hold blocks of its own but can't close the `location` it is written into or leave a quote open, and `nginx -t` still checks it.
- The port is bound to `127.0.0.1` by default. `setup -port` publishes it to the internet over plain HTTP: use that only to get started, then switch to an HTTPS domain and set `GATE_BIND=127.0.0.1` again.
- The container runs with a read-only filesystem, no Linux capabilities and `no-new-privileges`.
- To control a host's PM2 apps, the gate starts a container for about half a second per request. For [crash alerts](#crash-alerts) it also starts one by itself, at most once a minute, to learn an app's name or why it is gone. It runs as the user PM2 runs as, with only that user's PM2 folder mounted (read-only), and no network or capabilities. PM2 also holds each app's environment: only names, ids and states leave that container.

### Two-factor sign-in

**Settings → Two-factor sign-in → Turn on** asks for your password, shows a QR code for any authenticator app, and turns it on once you enter the code the app shows. After that, signing in, making a settings backup, and changing or turning off two-factor all need the password and a code. Turning it on signs out every other session.

- You get 10 recovery codes, shown once. Each one works once in place of a code, for when the phone is lost. The gate keeps only their hashes. **New recovery codes** replaces them.
- Every code works once. Wrong codes count toward the 8 tries per IP. After 10 wrong codes in a row from any addresses, codes from the app are refused for 15 minutes, and twice as long after each further wrong one, up to a day. Recovery codes still work then. Only someone who knows the password can cause this, so if it was not you, change the password.
- Codes depend on the time: if a right code is refused, check the clocks of the phone and the server.
- Changing the password in `.env` keeps two-factor on. Changing `GATE_ADMIN_USER` makes a new account, which starts without it. A settings backup does not carry it: after a restore on a new machine, turn it on again. It is kept in `twofactor.json` (mode 600) next to `state.json`. If an update is rolled back to a version from before two-factor sign-in, that version signs in with the password alone, and two-factor is on again after the next update.

### Locked out?

Forgot the password, or want to change it: edit `GATE_ADMIN_PASSWORD` in `.env` on the server, then run `docker compose up -d`. The new password replaces the old one at start-up.

Lost the phone and the recovery codes: run this on the server, then sign in right away with your username and password. It turns two-factor sign-in off; turn it on again in Settings. If the disk is full, free some space first, because the gate has to save the change.

```bash
sudo docker exec mg-server-gate /mg-gate reset-2fa
```

Allowlist lockout: set `GATE_ALLOWED_IPS=<your ip>` in `.env` and run `docker compose up -d`.

### Activity log

**Activity** lists who did what in the panel, and when: every change to containers, domains, apps, servers and settings, on the core and on its agents, with the user, the IP and whether it worked. It also lists sign-ins, failed sign-ins, sign-outs, webhooks that reach an app, and when someone viewed a server's install token or opened an app's page, which shows its webhook secret (once for each sign-in and address, and again when the page was closed for 5 minutes). Filter it by server or text.

The log is `activity.jsonl` in the core's `state/data/` folder (mode 600, one JSON object per line). At 2 MB it becomes `activity.jsonl.1`, replacing the one before, so the newest 2 to 4 MB are kept: about 10,000 actions or more. It holds names (of containers, volumes, domains, apps, folders), never what was sent with a request: no passwords, keys, `.env` contents or commands. A PM2 app is listed by its number and its PM2's folder (or process ID, when the folder is not known), and an update check looks the same as an update. A failed sign-in shows the name only when it is the admin's, because people type passwords into the wrong box. Repeated failed sign-ins, sign-ins that stop at the question for another step, and refused webhooks are folded into one line with a count, and get at most about 60 lines an hour together: what comes after that is only counted, in a line without a name or address. Under a nonstop attack the log then still reaches back about a week. A two-factor code refused after the right password is its own line, "Gave the right password, but the two-factor code was refused", folded by address but never pushed into the line that only counts: if that was not you, somebody knows your password, so change it. "No answer" means the panel did not learn the outcome, for example because the page was closed first: the action may still have worked.

It is a record for you, not proof: whoever is root on the server can edit the file. A settings backup does not include it. Not listed: what is done on the server without the panel; deploys the gate starts itself after checking a branch (they are in the app's own list); opening the Alerts page, which shows the alert webhook URL; and opening a server's Overview or the Apps list, whose data includes the apps' webhook secrets although the page does not show them.

## Settings (`.env`)

| Variable | Default | Meaning |
|---|---|---|
| `GATE_IMAGE` | `ghcr.io/magdyelsayyad/mg-server-gate:latest` | Image to run; pin a tag to stop updates. |
| `COMPOSE_PROFILES` | `bundled` | `bundled` starts the gate's nginx. Leave it as is. |
| `GATE_NGINX_CONTAINER` | `mg-gate-nginx` | The nginx container the gate controls. Leave it as is. |
| `GATE_NGINX_CERT_DIR` | `/etc/nginx/gate-certs` | Where nginx sees the gate's certificates. Leave it as is. |
| `GATE_ADMIN_USER` | `admin` | Admin username. |
| `GATE_ADMIN_PASSWORD` | required | Admin password, at least 12 characters. Wrap it in single quotes if it contains `$` or spaces. |
| `GATE_ALLOWED_IPS` | empty | IPs or CIDRs allowed to open the gate, comma separated. |
| `GATE_ACME_EMAIL` | empty | Contact for Let's Encrypt (optional). |
| `GATE_ACME_DIRECTORY` | Let's Encrypt production | Set to the staging URL to test. |
| `GATE_SAMPLE_INTERVAL` | `15s` | Host sampling rate (containers: twice this). |
| `GATE_BIND` / `GATE_PORT` | `127.0.0.1` / `7070` | Where the gate's own port is published. `setup -port <n>` sets `0.0.0.0` / `<n>`, which opens it at `http://<server-ip>:<n>`. |
| `GATE_LINK_LISTEN` | empty (off) | Lets agents on servers the core can't reach connect to it, for example `:7444`. The port must be published too: see "Agents behind NAT". |
| `GATE_HTTP_PORT` / `GATE_HTTPS_PORT` | `80` / `443` | Host ports of the bundled nginx. Keep 80 and 443; see "Changing the nginx ports" below. |
| `GATE_CLOUDFLARE` | `off` | `on` forces the **Settings → Cloudflare** switch: read the visitor's real IP when a domain is proxied through Cloudflare. The gate trusts Cloudflare's edge ranges behind its nginx, refreshed from cloudflare.com once a day. Older compose files don't pass it on: add `GATE_CLOUDFLARE: ${GATE_CLOUDFLARE:-}` under `environment`, or run `setup -force`. |
| `GATE_TRUSTED_PROXIES` | (none) | Extra proxies in front of nginx, such as a load balancer, whose `X-Forwarded-For` is believed. The gate always trusts its own nginx container, whose addresses it reads from Docker. |
| `GATE_RUNNER_IMAGE` | `ghcr.io/magdyelsayyad/mg-server-gate-runner:latest` | Image app deploys run in, on this server (also an agent setting). It needs `sh`, git, ssh and the docker CLI. Older compose files don't pass it on: add `GATE_RUNNER_IMAGE: ${GATE_RUNNER_IMAGE:-}` under `environment`, or run `setup -force`. |

### Changing the nginx ports

`GATE_HTTP_PORT` and `GATE_HTTPS_PORT` only change the **host** ports that the bundled nginx publishes. Inside the container, nginx still listens on 80 and 443. With `GATE_HTTP_PORT=8081`, plain HTTP reaches your sites at `http://app.example.com:8081` and no longer on port 80. Three things then break:

1. **Let's Encrypt certificates stop working.** Let's Encrypt always checks a domain on port 80, and you can't change that. The gate's own pre-check also calls `http://<domain>/` on port 80. New certificates fail with a "domain doesn't reach the gate" message, and existing ones can't renew, so they expire within 90 days.
2. **HTTP-to-HTTPS redirects lose the port.** The vhosts redirect to `https://<domain>/` with no port number. That works only while `GATE_HTTPS_PORT` stays 443. If you change it, visitors are sent to port 443, where nothing answers.
3. **Visitors must type the port**, because browsers only go to 80 and 443 by themselves.

Also, don't give it the same number as `GATE_PORT` (for example both 8080), or `docker compose up` fails with "port is already allocated".

Change these ports only when something else in front of the server handles ports 80 and 443 and forwards traffic to the new port. Examples are another reverse proxy, a load balancer, or Cloudflare with its own certificates. In that case, turn HTTPS off on the gate's domains, because the front proxy handles certificates.

If you only wanted to free port 80 from another service, stop that service instead and keep 80 and 443 (see "port already allocated" under "Standalone install"). After editing either port, run `sudo docker compose up -d` in `/opt/mg-server-gate`.

## Uptime checks

The **Uptime** page watches your sites from the core, so a server that died is noticed too. Nothing is watched until you choose it: press **Watch all domains** (one check per domain, for its first name), switch on single names, or use **Add address** for any other `http://` or `https://` address, also an internal one. The names come from the domains of every server and from the other sites in their nginx. Wildcard and regular-expression names can't be opened and are left out.

- **The check:** one GET every minute on a new connection, at most 8 at a time and 200 in all, with a limit of 10 seconds (5 to connect to a server that just did not accept a connection). It shows up in access logs as `mg-server-gate-uptime`. Certificates are verified and redirects are not followed. A site in nginx that has an HTTPS block is opened over HTTPS.
- **Up** is any answer below 500, so a 401, a 403 or a redirect is fine. **Edit** sets a path (for example `/health`) or the one status that counts as up.
- **Down** is 3 failed tries in a row, 20 seconds apart, so you hear of it within about 2 minutes. The alert goes to the channels set on the core's **Alerts** page and says why: DNS, refused, timeout, certificate or the HTTP status. The cooldown set there applies to each site; a site that is still down when it ends is reported then. You also hear when it is back and how long it was down. **Alert me** turns this off per check.
- **When a server with many sites dies**, each watched site sends its own alert. The first comes as fast as for a single site, the others follow as the 8 places allow: in a simulation, the last of 50 came after about 3 minutes and the last of 150 after about 7, or 5 and 13 minutes when the server accepts connections but never answers. During that time its sites are tried less often than every minute; sites elsewhere are not held up.
- **Certificates** of sites the gate doesn't manage give one warning when they end within the days set on the core's Alerts page.
- **A domain you switch off or remove** in the gate is no longer checked and sends no alert. It resumes when you switch it back on.
- **When the core itself is offline**, you get one message instead of one per site, and the time does not count against them. The gate assumes this when every watched site fails (at least 2 different hosts) and the core's own DNS server gives no answer for up to 3 of their names, nor for the host of your webhook, ntfy server, Telegram or mail server. With only IP addresses watched, it goes by "no route" errors. It asks no outside service. So if all your sites are in one DNS zone, that zone breaks, and no alert channel of yours has a public name, it looks as if the core were offline. If the message can't leave the server, you get it once the network is back.

The page shows the last 24 hours and 30 days. The history is in `uptime.json.gz` in the data folder and survives restarts. The list of checks is part of the settings backup, the history is not.

The core must be able to open the sites itself. If a site works in your browser but shows as down with a timeout, the core's server probably can't reach its own public address (common behind a home router or some NAT setups).

## Domain targets

| Target | nginx sends traffic to | Use for |
|---|---|---|
| Container | `http://<container-name>:<port>` on a shared Docker network | Apps in Docker (the usual case). Use the port the app listens on *inside* the container. |
| Host port | `http://<docker-gateway>:<port>` | An app running on the server outside Docker. It must listen on `0.0.0.0`, not `127.0.0.1`. |
| Address | `http://<ip-or-host>:<port>` | Anything else nginx can reach, such as another machine on a private network. |

## Wildcard certificates

A domain can use a wildcard name such as `*.example.com`, so every subdomain reaches one app without adding each one. Let's Encrypt gives a wildcard certificate only to someone who can change the domain's DNS, so the DNS of the domain must be at Cloudflare.

1. In Cloudflare, open **My Profile → API Tokens** and create a custom token with the permissions **Zone → Zone → Read** and **Zone → DNS → Edit**. Under **Zone Resources**, include only the zones of the domains on this server.
2. In the gate, open **Domains → Add domain**, enter the names, turn on **Prove ownership through DNS** and paste the token. The gate checks with Cloudflare that the token sees the zone before it saves it.
3. In Cloudflare's DNS, add an `A` record named `*` that points at the server.

For each certificate, the gate adds TXT records named `_acme-challenge`, waits until Cloudflare's name servers show them, asks Let's Encrypt to check, and removes them. If the gate is stopped in the middle, they stay until its next certificate in that zone, or until you delete them. Only its own records are touched. This needs outgoing HTTPS to `api.cloudflare.com`. If outgoing DNS (port 53) is blocked, it still works, but each certificate takes two minutes longer.

Good to know:

- `*.example.com` covers `app.example.com`, but not `example.com` (add it as a second name) and not `a.b.example.com` (add `*.b.example.com`).
- To send one subdomain elsewhere, add it as a domain of its own. nginx prefers the exact name over the wildcard. Until that domain has its own certificate (HTTPS is off, or the certificate is still being requested or has failed), its `https://` address still reaches the wildcard's app, with the wildcard's certificate and no browser warning.
- The switch also works for ordinary names. Use it when port 80 is not reachable from the internet, or for domains behind Cloudflare's proxy. The gate then skips its check over HTTP, and **Check DNS** tells whether the token can prove the names.
- There is one token per server, shared by its domains. It is stored on the server that issues the certificates, in the gate's data folder, and is never shown again. It is part of the encrypted settings backup.
- Without a token (after **Remove token**), these domains keep working until their certificates expire. They can still be edited, and switched off and on, but a change that needs a new certificate is refused. After you replace a token that stopped working, save each domain whose renewal failed to try it at once.
- **Whoever has the token can change every DNS record of its zones**, and so send visitors and mail elsewhere. That is why it should be limited to the zones it is needed for. If a server is broken into, delete the token in Cloudflare.
- Not supported: other DNS providers, and an `_acme-challenge` name that is delegated to another zone with a CNAME record.
- A server controlled as an agent needs an agent version that has this feature. The form says so when it is too old.

## Domains behind Cloudflare

Domains whose Cloudflare record is **DNS only** (grey cloud) need nothing extra. Domains that are **Proxied** (orange cloud) need these settings in the Cloudflare dashboard for each site:

1. **SSL/TLS → Overview: choose Full (strict).** Don't use Flexible. With Flexible, Cloudflare talks to your server over HTTP, the gate's nginx redirects it to HTTPS, and browsers loop with `ERR_TOO_MANY_REDIRECTS`. Full (strict) connects over HTTPS and checks the Let's Encrypt certificate the gate issued.
2. **SSL/TLS → Edge Certificates: turn Always Use HTTPS off.** When it's on, Cloudflare redirects every `http://` request, including the check the gate makes before asking Let's Encrypt for a certificate. That check doesn't follow redirects, so it fails with "does not point at this server yet (HTTP 301)". Keep **Force HTTPS** on in the gate's domain form instead: nginx then does the same redirect and still lets Let's Encrypt through.
3. **Don't block Let's Encrypt.** Keep Under Attack mode off for these domains. If a WAF or Bot Fight rule challenges visitors, add an exception for the path `/.well-known/acme-challenge/`, or certificates can't be issued or renewed.
4. **Leave "Only allow these IPs" empty on proxied domains.** Behind the orange cloud, every visit reaches nginx from a Cloudflare address, so an allowlist there blocks everyone, you included. If you need IP limits, use Cloudflare's WAF or Access rules.
5. **For the gate's own domain (for example `panel.example.com`), turn on Settings → Cloudflare → Trust Cloudflare.** The gate then knows Cloudflare's addresses and reads the visitor's real IP from what Cloudflare forwards, so **Add my IP**, the allowlist and the sign-in limit see you, not Cloudflare. It loads Cloudflare's list from cloudflare.com once a day, with a copy built in for when that fails. It is off by default, because anyone sending requests from Cloudflare's network could otherwise pretend to be another visitor. If an IP allowlist keeps you from the panel, set `GATE_CLOUDFLARE=on` in `.env` instead. The switch is not part of backups. DNS only is still simpler: nothing between you and the gate.

| | Proxied (orange cloud) | DNS only (grey cloud) |
|---|---|---|
| SSL/TLS mode | Full (strict) | Not used |
| Always Use HTTPS | Off | Not used |
| "Only allow these IPs" in the gate | Leave empty | Works |
| Good for the gate's own domain | Yes | Yes (simpler) |

## Memory that keeps growing

An app that slowly takes more and more memory looks fine on any single day. The gate keeps the lowest memory of every hour for each container, for up to 7 days, and compares the last 30 hours. When that floor rises steadily, by at least 20% and 100 MB from one day to the same time the next, the **Memory** page says that the container's memory keeps growing: from what to what, how fast, and when it reaches its memory limit if it has one.

- It takes about 32 hours after a container starts. Restarting or recreating the container starts over.
- A single jump, a start that levels off, garbage collection and a load that comes back every day do not count.
- The gate sees that memory grows, not why. A cache that is still filling up looks the same as an app that never lets go of its memory.
- File cache is left out, because Linux gives it back when memory is needed. The numbers can be lower than those of `docker stats`.
- It covers containers, not PM2 apps or services.

To be told through the alert channels (webhook, Telegram, ntfy or email), turn on **Alerts → A container's memory keeps growing**. It is off by default and applies to every server; agents need this version or newer, and get the setting from the core when they are updated.

The alert ends when the container stops or restarts, or about a day after its memory stops growing. Until then the **Memory** page shows it too.

## Develop

```bash
# Build and vet without a local Go install
docker run --rm -v "$PWD:/src" -w /src golang:1.26-alpine sh -c 'go vet ./... && go test ./... && go build ./cmd/gate ./cmd/agent'

# Try a local build the way a server installs it
docker build -t mg-server-gate:dev .
mkdir -p /tmp/sg && docker run --rm -it -v /var/run/docker.sock:/var/run/docker.sock -v /tmp/sg:/out \
  mg-server-gate:dev setup -image mg-server-gate:dev
cd /tmp/sg && docker compose up -d --pull never

# The agent image (the core's Servers page gives the token)
docker build --target agent -t mg-server-gate-agent:dev .
```

Publishing: `.github/workflows/image.yml` builds amd64 and arm64 images of the core (`mg-server-gate`) and the agent (`mg-server-gate-agent`) and pushes them to GHCR on every push to `master` (`:latest`, `:sha-<commit>`; changes to Markdown files alone are skipped), and on tags like `v1.2.3` (`:1.2.3`).

Layout:

- `cmd/gate`: the core: entry point and `setup`
- `cmd/agent`: mg-server-gate-agent: entry point and `setup`
- `deploy`: the compose files, nginx.conf and .env templates that `setup` writes (embedded in the binaries; the agent's are in `deploy/agent`)
- `internal/node`: the API for one server (containers, domains, nginx, alerts), served by the core for itself and by agents
- `internal/fleet`: the core's side of agents: pairing, pinned mutual-TLS connections, status polling and the proxy
- `internal/agent`: the agent's side: the address allowlist and the mutual-TLS control server
- `internal/link`: the token, self-signed certificates and the pairing proof both sides share
- `internal/docker`: minimal Engine API client
- `internal/metrics`: `/proc` reader and the history ring buffers
- `internal/nginx`: vhost templates, apply/test/rollback
- `internal/certs`: ACME (HTTP-01, or DNS-01 through Cloudflare) issuance and renewal
- `internal/alerts`: rules, webhook, email, Telegram and ntfy
- `internal/server`: the core's HTTP API, sign-in, and `/api/s/<server>/…` routing
- `web/static`: the UI (plain ES modules, no build step), embedded in the binary

## Known limits

- Every agent must be reachable from the core on its port (public IP with the allowlist, or a private network with `-bind`), unless it connects to the core itself (see "Agents behind NAT"), which needs one more port open on the core.
- One admin account, with a password and optional two-factor codes (no passkeys).
- Certificates proven through DNS, wildcards included, work only with DNS at Cloudflare, one token per server, and no `_acme-challenge` delegated with a CNAME.
- Compose files are edited from the gate only for projects with a single file outside a git checkout, and projects are neither created nor taken down (see "Compose files").
- App deploy commands run in the runner container with the host's Docker, not in a host shell. Bitbucket webhooks are not supported (use polling).
- Alert history keeps the last 500 events (on the core: of all servers together), without the results of deploys. Metric history and alert history survive restarts.

## Contributing

Issues and pull requests are welcome. See [CONTRIBUTING.md](CONTRIBUTING.md), and [SECURITY.md](SECURITY.md) for reporting vulnerabilities.

## Author

Created by [Magdy Elsayyad](https://www.linkedin.com/in/magdy-elsayyad-14a086193/).

## License

[MIT](LICENSE)

## Changelog

See [CHANGELOG.md](CHANGELOG.md).
