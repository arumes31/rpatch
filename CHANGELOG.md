# Changelog

This file lists changes that users notice, in the format of [Keep a Changelog](https://keepachangelog.com/en/1.1.0/). Versions will follow [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

There is no release yet. Every change on `main` is published as `ghcr.io/arumes31/rpatch/server:main` once CI passes. This list starts with the rename from patchli to rpatch at the end of November 2026.

## [Unreleased]

### Added

- Patch jobs with live output, nightly patch windows, reboots with confirmation by boot ID, and one retry for a failed host.
- Several patch schedules with their own window, timezone, blackout dates and host order, and rings that run only after another schedule succeeded.
- Container updates for Docker and rootful Podman after a host is patched or on their own schedule, with rollback, Watchtower labels and exclusions per container.
- Self-update of the rpatch server container, with rollback.
- Dashboard with sign-in, search, sorting, paging, bulk actions, pending packages per host, and light and dark themes.
- One-time install tokens per host, an installer self-check and an uninstaller.
- Signed agent self-updates, started by hand or automatically with `RPATCH_AGENT_AUTO_UPDATE`.
- Notifications to Slack, Discord, Teams and mail, with host events and a test button.
- Audit log of admin changes and sign-ins, a daily update check, a queue for manual windows, and configuration export and import.
- `rpatch-agent --status` and `--version`.
- Health check in the server image.
- Contribution, security and conduct guidelines, issue forms and this changelog.

### Changed

- The compose file runs PostgreSQL 18 and upgrades an existing PostgreSQL 15 data directory in place. Back it up first.
- Notifications are set up in the dashboard. The `SMTP_*`, `MAIL_*` and `*_WEBHOOK_URL` variables are imported once and then ignored.
- Images are published only after CI passed for the newest commit of the branch.
- Updated dependencies, among them the PostgreSQL driver pgx to 5.14.0. For an external database: PostgreSQL 14 is no longer supported, and `sslmode=verify-ca` without a root certificate now also checks the host name.
- New blueprint gear logo and a shorter README. The details are in the operations guide.

### Fixed

- The agent waits for a busy dpkg lock, cleans the apt cache when space is low, and reconnects after a silent connection loss.
- Patches, reboots and container updates that already started finish after the window ends.
- Slow agent downloads no longer stop at a fixed time limit.

### Security

- Agents never pass package names from a job to the package manager.
- Too many wrong API tokens block the client address for up to a minute.
- Signing out revokes the session on the server.
- Container updates ignore an image reference that was inherited from image labels.
- Agent credentials issued before a revocation stay invalid after the host enrolls again. If you revoked a host because of a stolen token before this update, revoke and re-install it once more.
- Host names and job errors sent by agents can no longer create mentions in Slack and Discord, disguised links in Slack, or fake log lines.
- The images require patched BusyBox packages.

[Unreleased]: https://github.com/arumes31/rpatch/commits/main
