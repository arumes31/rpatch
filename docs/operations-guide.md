<p align="center">
  <img src="../assets/readme/hero.svg" width="100%" alt="rpatch: patch control for your Linux fleet. Packages and Docker containers, every night, one host at a time, rebooted only when needed.">
</p>

<p align="center">
  <a href="https://github.com/arumes31/rpatch/actions/workflows/ci.yml"><img src="https://github.com/arumes31/rpatch/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="https://github.com/arumes31/rpatch/actions/workflows/cd.yml"><img src="https://github.com/arumes31/rpatch/actions/workflows/cd.yml/badge.svg" alt="CD"></a>
  <a href="https://goreportcard.com/report/github.com/arumes31/rpatch"><img src="https://goreportcard.com/badge/github.com/arumes31/rpatch" alt="Go Report Card"></a>
  <a href="../LICENSE"><img src="https://img.shields.io/badge/License-MIT-blue.svg" alt="MIT License"></a>
</p>

**rpatch** is a self-hosted patch manager for Linux servers. A small agent on
each host keeps one outbound connection to the rpatch server. Every night
rpatch upgrades the packages of one host after the other, reboots a host only
when the update needs it, waits until it is back, and then updates its Docker
containers. You watch it live in a web dashboard and get a summary by webhook
or mail. It replaces unattended-upgrades and Watchtower with one schedule you
control.

<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="../assets/readme/fleet-dark.png">
    <img src="../assets/readme/fleet-light.png" width="100%" alt="The rpatch Fleet page: health tiles, tonight's patch order per schedule, and the host table with status, updates, resources and policy (sample hosts).">
  </picture>
</p>

## Contents

- [Key features](#key-features)
- [How it works](#how-it-works)
- [Set up the server (GHCR image)](#set-up-the-server-ghcr-image)
- [Reverse proxy](#reverse-proxy)
- [Add hosts](#add-hosts)
- [Daily use](#daily-use)
- [Configuration reference](#configuration-reference)
- [Operations](#operations)
- [Admin API](#admin-api)
- [Security model](#security-model)
- [Development](#development)

## Key features

- **Nightly patch windows.** Hosts belong to patch schedules (window, timezone,
  blackout dates). New hosts join the *Default* schedule (03:00–05:30
  Europe/Vienna). Within a schedule hosts are patched one at a time in the
  order you set, and windows of different schedules never overlap. Rings: a
  schedule can run only after another one succeeded the same day. A daily
  update check keeps the update counts fresh between windows.
- **Reboots only when needed.** A host reboots after patching only if the
  update requires it (`/var/run/reboot-required`, a replaced Alpine kernel) and
  its auto-reboot policy is on. rpatch waits for it to come back with a new
  boot ID before it moves on. The host running rpatch itself goes last.
- **Docker container updates (replaces Watchtower).** Right after a host is
  patched, rpatch pulls newer images and recreates the containers that changed,
  keeping their configuration, networks and volumes. A container that does not
  start or turns unhealthy is rolled back. Hosts can instead use their own
  container schedule, only check, or opt out; Watchtower's labels keep working.
  Each container can be updated alone or excluded, Podman works too, and the
  rpatch server container updates itself last, with rollback.
- **Safe by default.**
  - A failed host gets one retry at the end of the window, and two failures in
    a row stop the window.
  - Pre-flight checks skip hosts with too little disk space.
  - A busy dpkg lock is waited out, and an interrupted dpkg is repaired.
  - unattended-upgrades is switched off on the hosts, so it cannot race the window.
- **Live dashboard.** Fleet health, tonight's timeline, per-host disk, memory
  and load, live job output, 180 days of job history, a host table with search,
  sorting and paging, and an Auto / Light / Dark theme (Auto follows the system).
- **One-line host install.** The Add host page shows a command with a one-time
  install token. The host never sees the admin token, and each agent gets its own credentials.
- **Signed everything.** With command signing on (setup step 3), jobs are
  Ed25519-signed per host and expire after 15 minutes. Agent self-updates are signed by a key only CI holds, and agents run
  fixed package-manager and Docker steps, never shell code from the network.
- **Notifications.** Window summaries, stops, missed and blocked windows, failed and slow
  jobs, and host events (offline, disk full, reboot or security updates pending,
  enrollment expiring, outdated agent, clock off) to Discord, Slack, Teams and
  mail, set up on the Notifications page (off by default), with a **Send test** button.
- **Audit log.** Every admin change, sign-in and failed sign-in, with actor and
  IP, kept 30 days.
- **Config export / import.** Schedules, host policies and settings as one JSON
  file, without secrets.

Supported hosts: Debian, Ubuntu and Alpine (apt, apk), systemd or OpenRC,
amd64 and arm64.

## How it works

<p align="center">
  <img src="../assets/readme/architecture.svg" width="100%" alt="Agents on the Linux hosts connect outbound over a WebSocket to a TLS reverse proxy, which forwards only the agent paths (/ws, /download/, /api/v1/auth/*, /api/v1/setup) to the rpatch server. Admins reach the dashboard from the admin network or behind SSO. The server stores its state in PostgreSQL.">
</p>

- The **server** (one container) runs the scheduler, the dashboard and the API.
  It keeps its state in PostgreSQL and serves the agent binaries, which are
  built into the same image.
- The **agent** (`rpatch-agent`, a static binary) runs as a systemd or OpenRC
  service on each host. It connects to the server over HTTPS/WSS. Hosts need no
  inbound port.
- A **patch window** runs `apply_updates` on a host, then `reboot` if required,
  then `update_containers`, then moves to the next host.

## Set up the server (GHCR image)

You need a Linux host with Docker and Docker Compose, and a DNS name (here
`patch.example.com`) that points at your reverse proxy.

**1. Get the compose file.** The image `ghcr.io/arumes31/rpatch/server:main` is
public and multi-arch (amd64, arm64).

```bash
mkdir -p /opt/rpatch && cd /opt/rpatch
curl -fsSLO https://raw.githubusercontent.com/arumes31/rpatch/main/docker-compose.yml
```

**2. Create the secrets** in `/opt/rpatch/.env`:

```bash
umask 077
cat > .env <<EOF
POSTGRES_PASSWORD=$(openssl rand -hex 24)
JWT_SECRET=$(openssl rand -hex 32)
REGISTRATION_SECRET=$(openssl rand -hex 32)
ADMIN_TOKEN=$(openssl rand -hex 32)
BASE_URL=https://patch.example.com
EOF
```

`ADMIN_TOKEN` is your dashboard login and the bearer token for the API. Keep it
in your password manager.

**3. Turn on command signing (recommended).** Agents then refuse any job the
server did not sign for them. Skip this step if `COMMAND_SIGNING_KEY` in `.env`
already has a value, as after the README quick start:

```bash
openssl genpkey -algorithm ed25519 -out command-key.pem
echo "COMMAND_SIGNING_KEY=$(openssl pkey -in command-key.pem -outform DER | tail -c 32 | base64)" >> .env
```

The installer copies the matching public key to every host.

**4. Start it:**

```bash
docker compose up -d
docker compose logs -f server   # "Server listening on port 8080"
```

The server listens on `127.0.0.1:8080`. Set `RPATCH_BIND` in `.env` to bind
another address, for example a VPN address that your proxy reaches. PostgreSQL
is not published. Database migrations run automatically on start.

**5. Set up the [reverse proxy](#reverse-proxy)**, open
`https://patch.example.com` and sign in with `ADMIN_TOKEN`. The login is limited to
5 attempts per minute and gives you a 12-hour session cookie.

If rpatch runs on one of the hosts it patches, set `RPATCH_CONTROL_HOST` to
that host's hostname, so it is patched (and rebooted) after all others.

## Reverse proxy

Agents need a few endpoints from wherever they are. Everything else, the
dashboard and the admin API, can stay on your admin network or behind single
sign-on.

| Path | Who | Purpose |
| :--- | :--- | :--- |
| `/ws` | agents | WebSocket: heartbeats, jobs, results |
| `/api/v1/auth/login`, `/api/v1/auth/refresh` | agents | enrollment, token rotation |
| `= /api/v1/setup` (exact match) | new hosts | installer, protected by the install token |
| `/download/` | agents | agent binaries and the signed update manifest |
| `/health` | agents | `rpatch-agent --verify` |
| everything else | admins | dashboard, `/setup` page, admin API |

Match `/api/v1/setup` exactly. A prefix match would also expose
`/api/v1/setup/token`, which mints install tokens (it still needs the admin
login, but there is no reason to publish it).

### nginx

```nginx
map $http_upgrade $connection_upgrade {
    default upgrade;
    ''      close;
}

upstream rpatch {
    server 127.0.0.1:8080;
}

server {
    listen 443 ssl;
    server_name patch.example.com;
    ssl_certificate     /etc/letsencrypt/live/patch.example.com/fullchain.pem;
    ssl_certificate_key /etc/letsencrypt/live/patch.example.com/privkey.pem;

    # rpatch checks Origin against Host and trusts X-Forwarded-* only from
    # TRUSTED_PROXY: pass the original Host and the client address.
    proxy_set_header Host              $host;
    proxy_set_header X-Forwarded-Proto $scheme;
    proxy_set_header X-Forwarded-For   $proxy_add_x_forwarded_for;
    proxy_http_version 1.1;

    # Public: what agents and new hosts need
    location = /ws {
        proxy_pass http://rpatch;
        proxy_set_header Upgrade    $http_upgrade;
        proxy_set_header Connection $connection_upgrade;
        proxy_read_timeout 3600s;   # agents ping every 30 s
        proxy_send_timeout 3600s;
    }
    location = /api/v1/auth/login   { proxy_pass http://rpatch; }
    location = /api/v1/auth/refresh { proxy_pass http://rpatch; }
    location = /api/v1/setup        { proxy_pass http://rpatch; }
    location ^~ /download/          { proxy_pass http://rpatch; }
    location = /health              { proxy_pass http://rpatch; }

    # Admin: dashboard and admin API, only from your networks
    location / {
        allow 192.168.0.0/16;   # LAN
        allow 100.64.0.0/10;    # e.g. Tailscale
        deny  all;
        proxy_pass http://rpatch;
    }
}
```

This configuration was tested against a running server. From outside the
admin network the agent paths reach rpatch, and every other path returns
`403`.

Then set **`TRUSTED_PROXY`** in `.env` to the proxy's IP address *as the rpatch
container sees it*. With the default port mapping that is usually the Docker
bridge gateway, for example `172.17.0.1`; check `docker compose logs server` for
the remote address. If that address can change, give the Docker network as a
CIDR (`172.18.0.0/16`) or a comma-separated list. With it, rpatch takes the
scheme (for HTTPS install commands and HSTS) and the client IP (for login rate
limits) from the proxy headers.

### Single sign-on instead of IP rules

With an auth proxy (Authelia, Authentik, RAuth, oauth2-proxy, NPM access
lists, …), protect the whole host and add bypass rules for exactly the public
paths in the table above. Agents cannot log in to an SSO page, so `/ws`,
`/download/`, `/api/v1/auth/*`, `= /api/v1/setup` and `/health` must be
reachable without SSO. The dashboard still asks for `ADMIN_TOKEN` behind the SSO.

## Add hosts

1. Open **Add host** in the dashboard, pick a group and copy the command.
2. Run it as root on the new host:

   ```bash
   curl --proto '=https' --tlsv1.2 -fsS -H "X-Setup-Token: <token from the page>" \
     "https://patch.example.com/api/v1/setup?group=default&os=linux" | sh
   ```

3. Click **Wait for the host**. It appears on the Fleet page within seconds.

Each command contains a one-time install token: valid for 1 hour, for one host.
Click **New command** for the next host. The installer:

- downloads the agent for the host's architecture from your server;
- writes `/etc/rpatch/agent.env` (server URL and command public key, mode 0600);
- enrolls the agent, which then authenticates with its own token pair
  (`/etc/rpatch/tokens.json`, rotated on every refresh);
- installs and starts the `rpatch-agent` service (systemd or OpenRC);
- installs `rpatch-uninstall` and runs a self-check (`rpatch-agent --verify`).

Re-running the installer upgrades the agent and keeps the enrollment. Scripts
can create install tokens with `POST /api/v1/setup/token?group=<group>` (admin
login) or fetch the installer directly with `Authorization: Bearer $ADMIN_TOKEN`.

**Remove a host:** use the trash button in its row on the Fleet page. For an
online host rpatch first tells the agent to uninstall itself (`self_destruct`)
and waits for its result; only when that succeeded is the host removed. The
agent reports success once its checks pass and removes itself right after: if
the check fails, the host stays and the error is shown, but a failure during
the removal itself (after the report) leaves the agent installed while the
host is gone from rpatch (run `sudo rpatch-uninstall` there). An offline host
can only be removed from rpatch: its agent stays installed (run
`sudo rpatch-uninstall` there). Removing revokes the enrollment, deletes the
host's container exclusions and disconnects the agent; its job history stays,
and its host events get their `Resolved` notice at the next check. It is
refused while the host has a running job (the host then stays enrolled and
connected). By hand, `DELETE /api/v1/nodes/{id}` removes only the server's
record: for an online host, uninstall the agent first (send `self_destruct`
with `POST /api/v1/nodes/{id}/action` and wait until its job succeeded, or run
`sudo rpatch-uninstall` on the host):

```bash
curl -fsS -X DELETE -H "Authorization: Bearer $ADMIN_TOKEN" https://patch.example.com/api/v1/nodes/<node id>
```

To only release the enrollment (the host leaves the host list at once and
reappears, with its settings and job history, when it enrolls again):

```bash
curl -fsS -X POST -H "Authorization: Bearer $ADMIN_TOKEN" \
  -d '{"id":"<node id from /api/v1/nodes>"}' https://patch.example.com/api/v1/nodes/revoke
```

A reinstalled host can only enroll again after its old enrollment was revoked,
or 30 days after its last token refresh. A host that was switched off for
more than 30 days must be installed again.

## Daily use

### Schedules and patch order

- **Settings → Patch schedules**: edit the Default schedule or add others, each
  with its own window (at least 15 minutes), timezone, blackout dates and on/off switch.
- A window may run past midnight: an end before the start (23:00 to 02:00) is
  on the next day.
- **Fleet page**: pick each host's schedule in its row.
- **Settings → Patch order**: drag hosts, or use their up and down buttons, to
  order them within a schedule. The first host is patched first.
- **Rings** (optional): *Run only after* in a host schedule makes its window
  start only if the chosen schedule's window ran the same day without a failed
  host. Until then the window is retried every minute while it is open, and a
  `window_blocked` notification (once a day) says why. Container schedules
  cannot be part of a ring, cycles are refused, and deleting the predecessor
  removes the link. *Run window now* ignores rings. The dates are compared as
  local dates of each schedule, so put the schedules of a ring in the same
  timezone.
- **Settings → Daily update check** (on by default, 12:00): at that time in
  each schedule's timezone every online, idle host of an enabled host schedule
  checks for updates, three at a time. Not during that schedule's window (then
  after it) and not while a window runs; once per schedule and day, also
  across restarts.

When a window is due while another one runs, it waits. If it closes in the
meantime, you get a `window_missed` notification.

### During a window

- **Run window now** starts a window immediately, for all hosts or for one
  schedule. While a window runs (or the windows are paused) the request is
  queued: up to 5 windows, each schedule once. The Fleet page lists the queue
  with a **Cancel** button per entry. The queue is kept in memory and lost on
  a server restart.
- **Pause window** stops before the next host; the running host finishes. It
  applies to all schedules and survives restarts.
- No new host starts in the last 10 minutes of a window. Work that already
  started is never cut off at the window end: a running patch, its reboot and
  the container update after it finish. The control host is patched if it was
  reached in time, even when container updates on other hosts run long.
- A container update may run up to 3 hours per host.
- The wait for a patch adapts to the host: three times its longest recent run
  plus 10 minutes, between 30 and 95 minutes.
- Job output streams live: click a running job or the log icon of a host.

### Host policy (Fleet page)

- **auto-reboot**: reboot after patching when the update requires it. With it
  off, the host shows *reboot required* until you reboot it yourself.
- **skip in windows**: windows leave the host alone. Manual Check, Patch and Reboot still work.
- Row actions: **Check** (refresh the update count), **Patch** now, **Reboot**
  (asks first), job history, **Uninstall / remove** (asks first, see
  *Remove a host*).
- **Search** filters the table by name, hostname, OS and status; click a column
  header to sort; 25, 50, 100 or all hosts per page. Search, sort and page
  size are remembered in the browser.
- Bulk actions for the selected hosts (on all pages; *select all* takes every
  host that matches the search): Check, Patch, Reboot, Update agent, Set
  schedule, Auto-reboot on / off, Skip in windows on / off. And **Update agents**. The update goes one
  host at a time, control host last, and stops at the first host that does not
  come back with the new version.

### Docker containers

The **Containers** tab lists every host whose agent reports Docker.

- **Mode per host**:
  - *After host patch* (default): containers are updated right after the
    host's packages and reboot.
  - *Own schedule*: a container schedule you create on the same tab.
  - *Check only*: report available updates, change nothing.
  - *Off*.
- **Check** and **Update now** per host.
- **Per container**: click a host's container count to see its containers
  (name, image, state, *update available* from the last check, excluded by
  label or in rpatch). **Update now** updates that one container (as a normal
  job: one job per host at a time); **Exclude** / **Include** keeps rpatch
  away from it on that host. An exclusion wins over every label.
- **Update options** (the Watchtower flags): keep old images, update stopped
  containers, start them afterwards, only opted-in containers, stop timeout.
  The defaults match a typical Watchtower setup (`--stop-timeout 300s`,
  stopped containers included).
- **Keep old images** (0–5, default 1): after an update the agent removes the
  images it replaced beyond the newest N per image, so you can go back by hand.
  It only removes images it replaced itself (listed in
  `/var/lib/rpatch/replaced-images.json`) and never one that any container,
  running or stopped, still uses. Agents older than this version get the old
  *remove old images* switch instead (on for keep 0 or 1).
- **Labels** (an `rpatch.*` label wins over the Watchtower label):

  | Label | Effect |
  |---|---|
  | `rpatch.enable=false` / `com.centurylinklabs.watchtower.enable=false` | never update this container |
  | `rpatch.enable=true` / `com.centurylinklabs.watchtower.enable=true` | opted in (needed when *only opted-in* is on) |
  | `rpatch.stop-timeout=<seconds>` | stop timeout for this container (1–3600) |
  | `com.centurylinklabs.watchtower.stop-signal=<signal>` | stop signal |
  | `rpatch.self=true` | the rpatch server: updated last, see below |

- **Podman**: when `/var/run/docker.sock` does not exist, the agent uses the
  rootful Podman socket `/run/podman/podman.sock` (enable it with
  `systemctl enable --now podman.socket`). `DOCKER_HOST=unix:///path` in
  `/etc/rpatch/agent.env` overrides both. Rootless Podman is not supported.
- **Self-update of the rpatch server**: `docker-compose.yml` labels the server
  container `rpatch.self=true` and `rpatch.enable=true`. The agent on that host
  updates it after all other containers, waits until the new server answers on
  `/health` (up to 90 s), and otherwise puts the old container back. The job
  result waits in the agent's spool while the server restarts and is
  delivered when the agent reconnects. Set `rpatch.enable: "false"` to update
  the server only by hand. The database container is treated like any other
  (the compose file opts it out).
- **How an update works**:
  1. The new container keeps the old one's settings, networks, aliases, static
     IPs and volumes, including anonymous volumes.
  2. Values that came from the old image (command, environment, labels) follow
     the new image.
  3. The old container is kept, renamed, until the new one runs, or turns
     healthy if it has a health check. Otherwise it is restored.
  4. Containers that share another container's network (`network_mode:
     container:…`) are reattached to the new container.
- **Skipped**: images pinned by digest, locally built images and swarm tasks.
- **Failures**: a failed container update shows in the window summary. It never
  stops a patch window.

To replace Watchtower, remove its container (and its compose stack) from each
host once rpatch has updated that host's containers.

### Notifications

Notifications are off until you turn them on. Open **Notifications** in the
menu, enter the Slack, Discord or Teams webhook URLs and, for mail, the SMTP
server with sender and recipients, tick **Send notifications** and save. The
SMTP password is stored in the database and never shown again. Webhook URLs
must be `https://` URLs of a public address. Mail uses STARTTLS (or implicit TLS
on port `465`), except to a relay on `localhost`.

Upgrading from a version that used `SLACK_WEBHOOK_URL`, `SMTP_HOST` and the
related variables: at its first start the new version copies them to the
Notifications page (switched on). After that the variables are ignored and
can be removed from `.env`.

| Event | When | Mail |
| :--- | :--- | :---: |
| `window_summary` | every window: ok, rebooted, failed, skipped, containers updated | ✓ |
| `window_paused` | two consecutive failures stopped a window | ✓ |
| `window_missed` | a window could not start before it closed | ✓ |
| `window_blocked` | a ring window did not start: its predecessor has not run successfully that day (once a day) | ✓ |
| `job_failed` | any job failed | |
| `job_slow` | a patch takes much longer than usual for that host | |

**Host events** are checked every 10 minutes, starting 5 minutes after the
server started (so reconnecting agents are not reported offline). Each has a switch and a
threshold on the Notifications page (all on by default). While a condition
lasts it is notified once a day, and once more (`Resolved: …`) when it ends
or the host is removed. They go to webhooks and mail. What was notified is
stored, so a restart does not repeat it; while notifications are off nothing is
sent.

| Event | Default | When |
| :--- | :--- | :--- |
| `host_offline` | 24 hours | the host is offline for longer |
| `disk_full` | 90 % | a filesystem is fuller |
| `reboot_pending` | 7 days | a reboot is required for longer |
| `security_pending` | 7 days | security updates are pending for longer |
| `enrollment_expiring` | 7 days | the enrollment expires sooner |
| `agent_outdated` | 7 days | the agent version differs from the server's for longer (not on `dev` builds; not for hosts that never connected) |
| `clock_skew` | 5 minutes | the host clock is off by more (agents of this version send their time; the host row shows a *clock off* tag) |

**Send test** sends a test message to every saved target, also while
notifications are off, and shows the result per target.

### Audit log

**Audit** in the menu lists, newest first, every state-changing admin request
(UI or API), sign-in, failed sign-in and sign-out: time, actor (`ui` for the
browser session, `api` for the Bearer token), client IP, action, target (host
or schedule) and the response status. Request bodies are never stored, so
tokens, the SMTP password and webhook URLs do not end up in it. Entries are
kept 30 days.

### Configuration export / import

**Settings → Configuration → Export** downloads one JSON file (`"version": 1`)
with the schedules (with rings), every host's policy (schedule, patch order,
auto-reboot, skip, display name, container mode and schedule), the container
options, the daily check and the notification settings, **without** webhook
URLs and SMTP password. **Import** merges such a file in one transaction:
schedules are matched by name and kind and created or updated (none deleted),
host policies are applied to hosts with the same ID, settings in the file
replace the current ones, and stored secrets are kept. The file is validated
completely first (versions, times, timezones, schedule references, cycles);
an invalid file changes nothing.

## Configuration reference

### Server (environment, `.env`)

| Variable | Required | Description |
| :--- | :---: | :--- |
| `DB_URL` | ✓ | PostgreSQL URL. The compose file builds it from `POSTGRES_PASSWORD`. |
| `JWT_SECRET` | ✓ | Signs agent tokens and admin sessions. Random, at least 32 characters; the server does not start with a shorter one. |
| `REGISTRATION_SECRET` | ✓ | Signs install tokens and enrollment grants. At least 32 characters. |
| `ADMIN_TOKEN` | ✓ | Dashboard login and API bearer token, at least 32 characters. The UI and admin API are locked while it is unset. |
| `BASE_URL` | ✓ | External URL, e.g. `https://patch.example.com`. Must be HTTPS except for loopback. Used in install commands. |
| `COMMAND_SIGNING_KEY` | | Base64 Ed25519 seed (see setup step 3). Agents then only run jobs signed for them. |
| `TRUSTED_PROXY` | | IP of the reverse proxy as the container sees it, or a comma-separated list of IPs/CIDRs. Its `X-Forwarded-Proto`/`-For` are trusted. |
| `RPATCH_CONTROL_HOST` | | Hostname of the host running rpatch; it is patched last. |
| `RPATCH_AGENT_AUTO_UPDATE` | | `true`: the server starts the agent update on its own when an online agent runs another build than the server hands out (the same update as **Update agents**: one host at a time, control host last, stops at the first failure). Not during a patch window; after a failure it tries again 6 hours later. Default off. |
| `TLS_CERT_FILE` / `TLS_KEY_FILE` | | Serve HTTPS directly (TLS 1.2+) instead of behind a TLS proxy. Paths inside the container. |
| `PORT` | | Listen port inside the container. Default `8080`. The compose file does not pass it on. |
| `AGENT_DIR` | | Directory of the agent binaries the server hands out. Default `/app/agents`; only needed when you run the server outside its image. |

Compose only: `POSTGRES_PASSWORD` (required), and `RPATCH_BIND` (address the
server port binds to, default `127.0.0.1`).

The schedules, host policies and container options live in the database and
are edited in the dashboard or through the [API](#admin-api).

### Agent (`/etc/rpatch/agent.env`, written by the installer)

| Variable | Description |
| :--- | :--- |
| `SERVER_URL` | Server URL. HTTPS with a certificate the host trusts. Redirects are refused. |
| `COMMAND_PUB_KEY` | Public half of `COMMAND_SIGNING_KEY`. When set, unsigned or foreign jobs are refused. |
| `TRUSTED_PUB_KEY` | Overrides the self-update key compiled into the agent (rarely needed). |
| `ALLOW_INSECURE_LOOPBACK` | `true` permits an `http://` loopback `SERVER_URL` for development (requires `COMMAND_PUB_KEY`). |

Agent flags: `--verify` (self-check: identity, package manager, disk, server
reachability), `--enroll` (redeem the installer's grant; does nothing when
already enrolled), `--version` (print the version) and `--status` (server
URL, node ID, enrolled or not, token expiry, last successful connection,
version). `--status` exits with 1 when the agent is not connected (no
heartbeat in the last 60 s); it reads files only, starts nothing and does not
contact the server, and works without root for everything but the enrollment
and token expiry (`/etc/rpatch/tokens.json` is readable by root only). On
Windows `--status` needs an administrator shell (the status file shares the
token directory's access rules).
`DOCKER_HOST=unix:///path` sets the container engine socket (see *Podman*).

Files on the host: `/usr/local/bin/rpatch-agent`, `/etc/rpatch/`
(configuration, node ID, tokens), `/var/lib/rpatch/` (job state, results
waiting for delivery, `status.json` for `--status`, `replaced-images.json`), `/etc/apt/apt.conf.d/99rpatch-no-unattended`.

## Operations

**Upgrade the server** (outside a patch window):

```bash
cd /opt/rpatch && docker compose pull server && docker compose up -d server
```

Then click **Update agents** on the Fleet page (or set
`RPATCH_AGENT_AUTO_UPDATE=true`, and the server does it by itself). Agents only install builds that
verify against their compiled-in key and are newer than themselves.

**PostgreSQL 18**: the compose file runs `pgautoupgrade/pgautoupgrade:18-alpine`,
which upgrades an existing PostgreSQL 15 data directory in place on its first
start (back it up first). Do not stop the container until the log says
`Upgrade to PostgreSQL 18… complete`; an interrupted upgrade leaves
`data/postgres/upgrade_in_progress.lock` and the database will not start.

**Back up** the database daily, for example from cron:

```bash
#!/bin/sh
# /opt/rpatch/backup.sh: daily dump, 14 days kept
set -eu
cd /opt/rpatch && mkdir -p backups
f=backups/rpatch-$(date +%F).sql.gz
# Dump first, so a failed pg_dump never replaces a good backup.
docker compose exec -T postgres pg_dump -U postgres rpatch > backups/dump.sql.tmp
gzip -c backups/dump.sql.tmp > "$f.tmp" && rm backups/dump.sql.tmp && mv "$f.tmp" "$f"
find backups -name 'rpatch-*.sql.gz' -mtime +14 -delete
```

Also keep `.env` (and `command-key.pem`, if you made one). Without `JWT_SECRET` every agent has to
be reinstalled. The dumps hold the SMTP password and webhook URLs in clear
text: keep them on encrypted storage or encrypt them (e.g. `age`, `gpg`).

**Restore** into an empty database:

```bash
set -e
gunzip -t backups/rpatch-2026-12-01.sql.gz   # stop here if the archive is damaged
docker compose stop server
docker compose exec -T postgres psql -U postgres -c 'DROP DATABASE rpatch' -c 'CREATE DATABASE rpatch'
gunzip -c backups/rpatch-2026-12-01.sql.gz \
  | docker compose exec -T postgres psql -U postgres -v ON_ERROR_STOP=1 rpatch
docker compose start server
```

`set -e` and `ON_ERROR_STOP=1` stop before the server starts if the restore
fails.

**Rotate secrets.** Edit `.env`, then run `docker compose up -d server`.

| Secret | Effect of rotating it |
| :--- | :--- |
| `ADMIN_TOKEN` | Use the new token from now on. Existing browser sessions end; sign in again. |
| `REGISTRATION_SECRET` | Unused install commands stop working. Nothing else changes. |
| `JWT_SECRET` | Signs out all browsers, and **every agent must be reinstalled** (their tokens become invalid). |
| `COMMAND_SIGNING_KEY` | Every agent keeps the old public key and refuses new jobs until you re-run the installer on it. The enrollment is kept. |
| `POSTGRES_PASSWORD` | Change it in PostgreSQL first (`ALTER USER postgres PASSWORD '…'`), then in `.env`. |

## Admin API

Every endpoint accepts the session cookie or `Authorization: Bearer $ADMIN_TOKEN`.
Bearer requests are limited to 120 per minute per client IP (`429` with
`Retry-After`); the dashboard's session requests are not limited. After 10 wrong
tokens within a minute, every Bearer request from that IP gets `429` until
the minute is over, a correct token included.

| Method and path | Purpose |
| :--- | :--- |
| `GET /api/v1/nodes` | Hosts with status, updates, policy, metrics (`metrics.docker.list`: the containers), `container_exclusions` |
| `GET /api/v1/stats` | Fleet totals |
| `GET /api/v1/overview` | `{"nodes","stats","window","schedules","rollout"}`: the bodies of `/nodes`, `/stats`, `/window`, `/schedules` and `/agents/update` in one response |
| `POST /api/v1/nodes/{id}/action` | `{"action":"check_updates"\|"apply_updates"\|"reboot"\|"update_agent"\|"check_containers"\|"update_containers"\|"self_destruct"}`. `self_destruct` uninstalls the agent (it reports success first, then removes itself; a failure after the report is not reported and leaves the agent installed). |
| `DELETE /api/v1/nodes/{id}` | Remove a host: revoke its enrollment, delete it with its container exclusions, disconnect it; jobs stay, its conditions are resolved at the next check. 409 while a job is open. |
| `PUT /api/v1/nodes/{id}/containers/{name}` | `{"excluded":true\|false}` excludes one container of the host from updates (or includes it again); excluding needs a container the agent lists (409 otherwise: older agents ignore exclusions) |
| `POST /api/v1/nodes/{id}/containers/{name}/update` | Update only this container now (`update_containers` job); 409 while the host is busy or when its agent does not list the container (older agents would update all) |
| `PUT /api/v1/nodes/{id}/policy` | `{"auto_reboot":true,"excluded":false,"slot":10,"display_name":"Mail","schedule_id":1,"container_mode":"after_host"}`. All fields are optional; only the fields in the body change, and a request changes all of them or none. `container_mode` is `after_host`, `schedule` (with `container_schedule_id`), `check` or `off`. |
| `POST /api/v1/nodes/revoke` | `{"id":"<node id>"}` releases a host's enrollment (`mac` is the older name of the field) |
| `GET /api/v1/jobs?node=&limit=` / `GET /api/v1/jobs/{id}[?offset=]` | Job history / one job with output. For a running job, `offset=<output_offset of the last answer>` returns only the output added since. |
| `GET`/`POST /api/v1/schedules` | Schedules with next run and host count / create `{"name","kind":"hosts"\|"containers","window_start","window_end","timezone","enabled","blackout_dates","after_schedule_id"}`. `after_schedule_id` (host schedules, optional) makes it a ring after that schedule. |
| `PUT`/`DELETE /api/v1/schedules/{id}` | Update / delete. Hosts move to Default (host schedules) or back to `after_host` (container schedules). Default cannot be deleted. |
| `PUT /api/v1/schedules/{id}/order` | `{"nodes":["<id>",…]}` patch order, first patched first |
| `GET`/`PUT /api/v1/notifications` | `{"enabled","slack_url","discord_url","teams_url","smtp_host","smtp_port","smtp_user","smtp_pass","mail_from","mail_to","events":{"disk_full":{"on":true,"threshold":90},…}}`. `GET` never returns the password (`smtp_pass_set` says whether one is stored); an empty `smtp_pass` in `PUT` keeps it. Missing events take their defaults. |
| `POST /api/v1/notifications/test` | Send a test to every saved target: `[{"target":"Slack","ok":false,"error":"…"}]` |
| `GET`/`PUT /api/v1/daily-check` | `{"enabled":true,"time":"12:00"}` |
| `GET /api/v1/audit?limit=&before=` | Audit entries, newest first (`limit` 1–500, default 100; `before` = the last `id` for the next page) |
| `GET /api/v1/config/export` / `POST /api/v1/config/import` | Configuration as JSON without secrets / merge such a file (max. 1 MiB): `{"schedules":n,"hosts":n}` |
| `GET`/`PUT /api/v1/containers/settings` | `{"keep_images":1,"include_stopped":true,"revive_stopped":false,"label_enable":false,"stop_timeout":300}`. `keep_images` 0–5; the older `"cleanup":true\|false` is still accepted (keep 1 / 5). |
| `GET /api/v1/window` | Running window, current host, next run, `queue` of manual windows |
| `POST /api/v1/window/run[?schedule=<id>]` | Start a window now (one schedule or all hosts); queued while one runs: `{"queued":true}`. 409 when the queue is full (5) or the schedule is already queued. |
| `DELETE /api/v1/window/queue/{n}` | Cancel a queued window; `n` is its schedule ID (`0` = all hosts) |
| `POST /api/v1/window/pause` | `{"paused":true\|false}` |
| `GET`/`POST /api/v1/agents/update` | Agent rollout status / update all outdated agents |
| `POST /api/v1/setup/token?group=` | Create a one-time install token |
| `GET /api/v1/setup?os=linux&group=` | Installer (install token in `X-Setup-Token`, or admin bearer) |

## Security model

- **Enrollment.** An install token is HMAC-signed, valid for 1 hour and
  enrolls exactly one agent. The agent then holds its own JWT pair:
  - refresh tokens are single-use: a retry with the same token within 2 minutes
    (an agent that lost the answer) gets a fresh pair that replaces the first
    one, but only while that first successor is still unused; any other reuse,
    including one within 2 minutes after the successor was redeemed, revokes
    all tokens of that host;
  - a host ID is never handed out twice while it is enrolled.
- **Agent connections.** The WebSocket binds the node identity to the token. A
  revoked host is disconnected and cannot reconnect.
- **Jobs.** With `COMMAND_SIGNING_KEY`, every job is signed for one host and
  expires after 15 minutes, and replays are refused. Agents ignore shell
  scripts in jobs; they only run their fixed package-manager, reboot and Docker
  steps.
- **Agent updates.** CD signs the release manifest with a key only it holds.
  Agents verify it against a key compiled into them and accept only newer builds.
- **Dashboard.** Login with `ADMIN_TOKEN` gives an HttpOnly, Secure,
  SameSite=Strict cookie. Signing out revokes the session on the server
  (until the next server restart), and changing `ADMIN_TOKEN` ends every
  session. State-changing requests must be same-origin, and the
  login is rate limited. Over HTTPS the server sends HSTS. The Content-Security-Policy allows scripts only from
  rpatch itself (no inline scripts), and pages load only bundled assets.
- **Transport.** Agents require HTTPS with a trusted certificate, refuse
  redirects, and the installer pins HTTPS (`--proto '=https'`).

## Development

```bash
# Server tests, lint (in Docker, as CI does)
docker run --rm -v "$PWD:/src" -w /src/server golang:1.27.5 go test ./...
docker run --rm -v "$PWD:/src" -w /src/server golangci/golangci-lint:latest golangci-lint run

# Database integration tests need a disposable PostgreSQL (run in server/)
cd server && RPATCH_MIGRATION_TEST_URL=postgres://postgres:password@localhost:5432/rpatch?sslmode=disable \
  go test -tags integration -p 1 ./... && cd ..

# Agent
docker run --rm -v "$PWD:/src" -w /src/agent golang:1.27.5 go test ./...
```

[CONTRIBUTING.md](../CONTRIBUTING.md) has the checks to run before a push.

The web UI is plain ES modules in `server/static/assets/js` (no build step). The
fonts are WOFF2 subsets made with fonttools + brotli: `pyftsubset <font>.ttf --flavor=woff2
--layout-features="*" --unicodes="U+0000-024F,U+2000-206F,U+20AC,U+2122,U+2190-2193,U+2212,U+2713,U+2715"`.

`e2e/run.sh` installs a real agent in a container against a real server.

## License

rpatch is released under the [MIT License](../LICENSE).
