<p align="center">
  <picture>
    <source media="(prefers-color-scheme: dark)" srcset="./assets/readme/logo-dark.svg">
    <img src="./assets/readme/logo-light.svg" width="220" alt="rpatch logo">
  </picture>
</p>

<div align="center">
<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/banner-dark.svg">
  <img alt="rpatch: Patch your Linux fleet, one host at a time" src=".github/assets/banner-light.svg" width="100%">
</picture>

**Patch your Linux fleet, one host at a time.**

</div>

# rpatch

rpatch applies Linux package and container updates in scheduled maintenance windows. The server owns the schedule and dashboard; each host runs an agent that connects outbound. Enroll a disposable test host before adding production machines.

<p align="center"><img src="assets/readme/fleet.png" width="100%" alt="rpatch Fleet page with sample hosts and a patch schedule"></p>

<details><summary>Contents</summary>

- [Features](#key-features)
- [How it works](#how-it-works)
- [Quick start](#quick-start)
- [Enroll the first host](#enroll-the-first-host)
- [Configuration and operations](#configuration-and-operations)

</details>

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

The server runs the scheduler, API and dashboard backed by PostgreSQL. The host agent connects to the server over HTTPS/WSS; hosts need no inbound port. An approved update window can install packages, reboot if policy allows, and then update containers.

## Quick start

1. Set up [the server](#set-up-the-server-ghcr-image) with Compose, its PostgreSQL instance and unique secrets.
2. Publish the [documented reverse-proxy routes](docs/operations-guide.md#reverse-proxy) over HTTPS. Keep the admin dashboard on the admin network or behind SSO.
3. [Enroll one test host](#enroll-the-first-host), inspect its policy and its maintenance schedule, then confirm it reports in before enrolling more.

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
server did not sign for them:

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

**5. Set up the [reverse proxy](docs/operations-guide.md#reverse-proxy)**, open
`https://patch.example.com` and sign in with `ADMIN_TOKEN`. The login is limited to
5 attempts per minute and gives you a 12-hour session cookie.

If rpatch runs on one of the hosts it patches, set `RPATCH_CONTROL_HOST` to
that host's hostname, so it is patched (and rebooted) after all others.

## Enroll the first host

From the dashboard, use **Add host** to generate that host's one-time enrollment command. Run it on the target host, not on the rpatch server. The host needs outbound HTTPS/WSS to the server. Keep the dashboard token on the server side and follow [the enrollment guide](docs/operations-guide.md#add-hosts), including the explicit signing and reboot guidance.

## Configuration and operations

- [Configuration reference](docs/operations-guide.md#configuration-reference)
- [Safe operating procedures and backup/restore](docs/operations-guide.md#operations)
- [Host schedules and daily use](docs/operations-guide.md#daily-use)
- [Admin API](docs/operations-guide.md#admin-api) and [security model](docs/operations-guide.md#security-model)
- [Development](docs/operations-guide.md#development)

## License

[MIT](LICENSE).
