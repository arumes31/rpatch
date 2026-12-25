# Contributing to rpatch

Thank you for helping. For a larger change, open an [issue](https://github.com/arumes31/rpatch/issues) first so we can agree on the approach. Report security problems [in private](SECURITY.md). The [Code of Conduct](CODE_OF_CONDUCT.md) applies everywhere in this project.

## What is where

| Path | Content |
| :-- | :-- |
| `server/` | Go module: HTTP API, scheduler, PostgreSQL, and the dashboard in `server/static` (plain ES modules, no build step) |
| `agent/` | Go module: the agent that runs as root on each host |
| `e2e/` | End-to-end test with a real installer and agent |
| `docs/operations-guide.md` | Setup, daily use, operations, API and security model |
| `.github/assets/` | README images and [how to regenerate them](.github/assets/README.md) |

You need Go 1.27.5, or only Docker. The two modules have no common `go.work`, so run Go commands inside `server/` or `agent/`.

## Run the tests

Unit tests need no database. Run them in the module you changed:

```bash
go test -race ./...
```

Without a local Go, from the repository root:

```bash
docker run --rm -v "$PWD:/src" -w /src/server golang:1.27.5 go test -race ./...
docker run --rm -v "$PWD:/src" -w /src/agent golang:1.27.5 go test -race ./...
```

Integration tests need a PostgreSQL that may be wiped. Run them if you touched the database, patching or the API:

```bash
docker run -d --rm --name rpatch-test-db -p 127.0.0.1:5432:5432 \
  -e POSTGRES_PASSWORD=password -e POSTGRES_DB=rpatch postgres:18-alpine
for i in $(seq 60); do docker exec rpatch-test-db pg_isready -h localhost && break; sleep 1; done
(cd server &&
  RPATCH_MIGRATION_TEST_URL='postgres://postgres:password@localhost:5432/rpatch?sslmode=disable' \
  go test -tags integration -p 1 ./...)
docker stop rpatch-test-db
```

The end-to-end test installs a real agent in a container, patches it and removes it again. It needs Docker, `jq`, `curl`, `openssl` and the free port 8080, and takes several minutes:

```bash
sh e2e/run.sh
```

## Before you push

Run these in every module you touched. CI runs the same checks and more:

```bash
gofmt -l .                      # prints nothing
golangci-lint run --timeout=5m  # the version is pinned in .github/workflows/ci.yml
go test -race ./...
```

- Keep server coverage, integration tests included, at 80 % or more. CI fails below that.
- A bug fix needs a test that fails without it.
- Installed agents must keep working with a newer server, and new agents with an older server.
- Never change a migration that is on `main`. Add a new one.
- Update the docs and the Unreleased section of [CHANGELOG.md](CHANGELOG.md) if users notice the change.

## Pull requests

Create a branch, keep commits small and use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/) subjects such as `fix(agent): wait for the dpkg lock`. A merge to `main` publishes new images that running installations pull, so `main` must always work.

To release, push a `vX.Y.Z` tag on a `main` commit that has a `sha-` image. Commits that change only Markdown files get no image.
