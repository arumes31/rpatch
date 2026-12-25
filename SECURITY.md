# Security policy

## Supported versions

There is no release yet. Fixes go into the latest `main` images only:

- `ghcr.io/arumes31/rpatch/server:main`
- the agent builds that this server hands out, and `ghcr.io/arumes31/rpatch/agent:main`

Update the server and then the agents before you report a problem.

## Report a vulnerability

Use [GitHub private reporting](https://github.com/arumes31/rpatch/security/advisories/new). Do not open a public issue.

Please include the affected version (commit), the steps to reproduce and what an attacker gains. Remove real tokens and host names. The maintainer answers in the private report.

## What the parts can do

**Agent.** It runs as root on each host. It upgrades packages, reboots the host, recreates containers through the Docker or Podman socket, updates its own binary and can uninstall itself. It runs only these built-in steps and ignores shell code in jobs.

**Server.** It decides when agents run these steps, so protect it like the hosts themselves:

- Whoever has `ADMIN_TOKEN` can patch and reboot hosts, update containers, and add or remove hosts.
- Whoever controls the server also controls the installer that new hosts run as root.
- Agents installed while `COMMAND_SIGNING_KEY` is set refuse jobs that this key did not sign for them. If you set the key later, re-run the installer on the older hosts. The key is in the server's environment, so it does not protect against a compromised server.
- Agents accept only self-updates signed by the key that the publishing workflow holds.

**Where secrets are.** `.env` holds all server secrets. The database, and every backup of it, holds the SMTP password and the webhook URLs in clear text. An agent keeps its tokens in `/etc/rpatch/tokens.json`, readable by root only.

Publish only the agent paths of the server and keep the dashboard on your admin network or behind SSO. The [operations guide](docs/operations-guide.md#reverse-proxy) has a tested nginx configuration, and its [security model](docs/operations-guide.md#security-model) explains enrollment, tokens and signatures.
