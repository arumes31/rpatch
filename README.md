<div align="center">

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/banner-dark.svg">
  <img src=".github/assets/banner-light.svg" width="100%" alt="rpatch: patch your Linux fleet, one host at a time">
</picture>

**Nightly package and container updates for Linux, with reboots only when needed.**

[Docs](docs/operations-guide.md) · [Quick start](#quick-start) · [Changelog](CHANGELOG.md) · [Issues](https://github.com/arumes31/rpatch/issues)

[![Go version][badge-go]](server/go.mod) [![CI][badge-ci]](https://github.com/arumes31/rpatch/actions/workflows/ci.yml) [![License: MIT][badge-license]](LICENSE) [![Image on GHCR][badge-ghcr]][ghcr-server] [![GitHub stars][badge-stars]][stars]

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="assets/readme/fleet-dark.png">
  <img src="assets/readme/fleet-light.png" width="100%" alt="The rpatch Fleet page during a patch window: health tiles, the patch order of three schedules, and the host table (sample hosts)">
</picture>

</div>

rpatch is a self-hosted patch manager. One server holds the schedule and the dashboard. A small agent on each Linux host connects to it, so your hosts need no open port. It replaces unattended-upgrades and Watchtower with one schedule you control.

> [!IMPORTANT]
> Agents run as root and can reboot their host. Enroll a disposable test host first, and look at its policy and schedule before you add production machines.

<details>
<summary><b>Contents</b></summary>

[Features](#features) · [How it works](#how-it-works) · [Quick start](#quick-start) · [Installation](#installation) · [Configuration](#configuration) · [Documentation](#documentation) · [Contributing](#contributing) · [Support](#support) · [License](#license)

</details>

## Features

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/features-dark.svg">
  <img src=".github/assets/features-light.svg" width="100%" alt="Patch windows, host by host. Smart reboots, only if needed. Containers, with rollback. Signed jobs, Ed25519. Live status of every host. Alerts by chat and mail.">
</picture>

- **Patch windows.** Each schedule has its own window, timezone, blackout dates and host order. Two failed hosts in a row stop the window.
- **Reboots.** A host reboots only if the update requires it and its policy allows it. The next host waits until it is back.
- **Containers.** Docker and Podman containers get new images after their host is patched. One that fails to start is rolled back. Watchtower labels keep working.
- **Signed jobs.** With a signing key, each job is signed for one host and expires after 15 minutes. Agents run fixed steps, never shell code from the network.
- **Dashboard.** Live job output, 180 days of job history, pending packages, disk, memory and load per host.
- **Alerts.** Window summaries and host problems go to Slack, Discord, Teams and mail.

Supported hosts: Debian, Ubuntu and Alpine with systemd or OpenRC, on amd64 and arm64. [All features](docs/operations-guide.md#key-features)

## How it works

<picture>
  <source media="(prefers-color-scheme: dark)" srcset=".github/assets/how-it-works-dark.svg">
  <img src=".github/assets/how-it-works-light.svg" width="100%" alt="1. Agents connect to the server. 2. A patch window opens on your schedule. 3. One host is patched, rebooted if needed, and its containers are updated. Then the next host starts.">
</picture>

1. Agents keep one outbound HTTPS/WSS connection to the server.
2. When a window opens, the server sends a job to the first host only.
3. That host is patched, rebooted if needed and gets its container updates, then the next one starts.

The server keeps its state in PostgreSQL. See the [architecture](docs/operations-guide.md#how-it-works).

## Quick start

You need Docker with Compose, `curl` and `openssl`. This downloads the compose file, writes random secrets to `.env` and starts the server with its database:

```bash
mkdir rpatch && cd rpatch &&
  curl -fsSLO https://raw.githubusercontent.com/arumes31/rpatch/main/docker-compose.yml &&
  (umask 077
    for v in POSTGRES_PASSWORD JWT_SECRET REGISTRATION_SECRET ADMIN_TOKEN; do
      echo "$v=$(openssl rand -hex 32)"
    done > .env
    echo "COMMAND_SIGNING_KEY=$(openssl rand -base64 32)" >> .env
    echo "BASE_URL=http://localhost:8080" >> .env) &&
  docker compose up -d --wait
```

Open <http://localhost:8080> and sign in with the `ADMIN_TOKEN` from `.env`. Hosts cannot reach `localhost`, so continue with [Installation](#installation) to patch real machines.

## Installation

<details open>
<summary><b>Docker Compose with the GHCR image</b> (recommended)</summary>

Follow the quick start on your server, then make it reachable:

1. In `.env`, set `BASE_URL` to your external address, for example `https://patch.example.com`.
2. Set up the [reverse proxy](docs/operations-guide.md#reverse-proxy) with HTTPS. Publish only the agent paths and keep the dashboard on your admin network or behind SSO.
3. Run `docker compose up -d` again, open the dashboard, choose **Add host** and run the command it shows on your test host.
4. Copy `.env` to a safe place. It holds every secret, and without `JWT_SECRET` every agent must be installed again.

This is the core of [`docker-compose.yml`](docker-compose.yml). The full file adds the optional settings and lets rpatch update itself.

```yaml
services:
  server:
    image: ghcr.io/arumes31/rpatch/server:main
    restart: unless-stopped
    ports:
      - "${RPATCH_BIND:-127.0.0.1}:8080:8080"   # your reverse proxy connects here
    environment:
      DB_URL: postgres://postgres:${POSTGRES_PASSWORD}@postgres:5432/rpatch?sslmode=disable
      JWT_SECRET: ${JWT_SECRET}                    # signs agent and browser sessions
      REGISTRATION_SECRET: ${REGISTRATION_SECRET}  # signs install tokens
      ADMIN_TOKEN: ${ADMIN_TOKEN}                  # dashboard login and API token
      BASE_URL: ${BASE_URL}                        # external HTTPS address
      COMMAND_SIGNING_KEY: ${COMMAND_SIGNING_KEY}  # agents refuse unsigned jobs
    depends_on:
      postgres: { condition: service_healthy }
  postgres:
    image: pgautoupgrade/pgautoupgrade:18-alpine
    restart: unless-stopped
    environment:
      PGDATA: /var/lib/postgresql/data
      POSTGRES_PASSWORD: ${POSTGRES_PASSWORD}
      POSTGRES_DB: rpatch
    healthcheck:
      test: ["CMD-SHELL", "pg_isready -h 127.0.0.1 -U postgres -d rpatch"]
      interval: 5s
      retries: 20
    volumes:
      - ./data/postgres:/var/lib/postgresql/data   # back this up
```

</details>

<details>
<summary><b>docker run</b></summary>

Create `.env` with the `(umask ...)` block of the quick start, then start PostgreSQL and the server. The server restarts until the database accepts connections.

```bash
. ./.env
docker network create rpatch
docker run -d --name rpatch-db --network rpatch --restart unless-stopped \
  -e POSTGRES_PASSWORD="$POSTGRES_PASSWORD" -e POSTGRES_DB=rpatch \
  -v rpatch-db:/var/lib/postgresql postgres:18-alpine
docker run -d --name rpatch --network rpatch --restart unless-stopped \
  -p 127.0.0.1:8080:8080 --env-file .env \
  -e DB_URL="postgres://postgres:$POSTGRES_PASSWORD@rpatch-db:5432/rpatch?sslmode=disable" \
  ghcr.io/arumes31/rpatch/server:main
```

</details>

<details>
<summary><b>Build from source</b></summary>

```bash
git clone https://github.com/arumes31/rpatch.git && cd rpatch
```

Create `.env` with the `(umask ...)` block of the quick start, then build and start:

```bash
docker compose build server
docker compose up -d
```

Agents from your own build cannot update themselves: only the published image carries signed agent binaries.

</details>

<details>
<summary><b>Agent on a host</b></summary>

Choose **Add host** in the dashboard and run the command as root on the new host. Its token works for one host and one hour. The installer sets up the `rpatch-agent` service and adds `rpatch-uninstall`. See [Add hosts](docs/operations-guide.md#add-hosts).

</details>

### Image tags

| Tag | Content |
| :-- | :-- |
| `main`, `edge` | Latest commit on `main` that passed CI |
| `sha-<short>` | One fixed commit |
| `X.Y.Z`, `X.Y`, `latest` | Releases, from the first `vX.Y.Z` git tag on |

There is no release yet, so use `main`. [`ghcr.io/arumes31/rpatch/server`][ghcr-server] is built for amd64 and arm64, [`ghcr.io/arumes31/rpatch/agent`][ghcr-agent] for amd64, arm64 and 386.

### Update

[Back up the database](docs/operations-guide.md#operations) first and stay outside a patch window:

```bash
docker compose pull server && docker compose up -d server
```

<details>
<summary><b>Troubleshooting</b></summary>

- **`denied` when pulling:** the images are public, so an old login is in the way. Run `docker logout ghcr.io` and pull again.
- **Apple Silicon and other arm64 machines:** the images include arm64. Remove any `--platform linux/amd64` or `DOCKER_DEFAULT_PLATFORM` setting.
- **`permission denied` in `./data/server`:** the server runs as UID and GID 65532 and only reads your TLS files there. Run `sudo chown -R 65532:65532 data/server`.
- **The server does not start or stays unhealthy:** read `docker compose logs -f server`, or `docker logs -f rpatch` after `docker run`. It stops when a secret has fewer than 32 characters.

</details>

## Configuration

Set these in `.env`. Secrets need at least 32 characters. Schedules, host policies and notifications live in the dashboard. The [full reference](docs/operations-guide.md#configuration-reference) has the details and the agent settings.

| Variable | Default | Required | Description |
| :-- | :-- | :-: | :-- |
| `POSTGRES_PASSWORD` | | yes | Database password |
| `JWT_SECRET` | | yes | Signs agent tokens and sessions |
| `REGISTRATION_SECRET` | | yes | Signs install tokens |
| `ADMIN_TOKEN` | | yes | Dashboard login and API token |
| `BASE_URL` | | yes | External address, HTTPS except on localhost |
| `COMMAND_SIGNING_KEY` | off | no | Ed25519 seed (base64) that signs jobs, recommended |
| `TRUSTED_PROXY` | | no | Reverse proxy IPs or CIDRs |
| `RPATCH_BIND` | `127.0.0.1` | no | Address of port 8080, Compose only |
| `RPATCH_CONTROL_HOST` | | no | Host that runs rpatch, patched last |
| `RPATCH_AGENT_AUTO_UPDATE` | `false` | no | Update outdated agents without a click |
| `TLS_CERT_FILE`, `TLS_KEY_FILE` | | no | Serve HTTPS without a proxy, set both |
| `DB_URL` | set by Compose | yes | PostgreSQL URL for `docker run` |
| `PORT` | `8080` | no | Listen port, `docker run` only. Change the second port in `-p` too |

## Documentation

- [Reverse proxy and SSO](docs/operations-guide.md#reverse-proxy)
- [Daily use](docs/operations-guide.md#daily-use) and [operations](docs/operations-guide.md#operations): upgrade, backup, restore, secret rotation
- [Admin API](docs/operations-guide.md#admin-api) and [security model](docs/operations-guide.md#security-model)

## Contributing

[CONTRIBUTING.md](CONTRIBUTING.md) explains the setup and the checks. New here? Look at the [good first issues](https://github.com/arumes31/rpatch/labels/good%20first%20issue).<br>
<a href="https://github.com/arumes31/rpatch/graphs/contributors"><img src="https://contrib.rocks/image?repo=arumes31/rpatch" alt="Contributors to rpatch"></a>

## Support

Ask questions and report bugs in the [issues](https://github.com/arumes31/rpatch/issues). Report vulnerabilities in private, as [SECURITY.md](SECURITY.md) describes.

<details>
<summary><b>Star history</b></summary>

<a href="https://star-history.com/#arumes31/rpatch&Date"><picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://api.star-history.com/svg?repos=arumes31/rpatch&type=Date&theme=dark">
  <img src="https://api.star-history.com/svg?repos=arumes31/rpatch&type=Date" width="600" alt="Star history of arumes31/rpatch">
</picture></a>

</details>

## License

[MIT](LICENSE)

[badge-go]: https://img.shields.io/github/go-mod/go-version/arumes31/rpatch?filename=server%2Fgo.mod&style=flat-square&labelColor=black&logo=go&logoColor=white
[badge-ci]: https://img.shields.io/github/actions/workflow/status/arumes31/rpatch/ci.yml?branch=main&style=flat-square&labelColor=black&logo=githubactions&logoColor=white&label=CI
[badge-license]: https://img.shields.io/github/license/arumes31/rpatch?style=flat-square&labelColor=black&logo=opensourceinitiative&logoColor=white
[badge-ghcr]: https://img.shields.io/badge/ghcr.io-server-0f766e?style=flat-square&labelColor=black&logo=docker&logoColor=white
[badge-stars]: https://img.shields.io/github/stars/arumes31/rpatch?style=flat-square&labelColor=black&logo=github&logoColor=white
[ghcr-server]: https://github.com/arumes31/rpatch/pkgs/container/rpatch%2Fserver
[ghcr-agent]: https://github.com/arumes31/rpatch/pkgs/container/rpatch%2Fagent
[stars]: https://github.com/arumes31/rpatch
