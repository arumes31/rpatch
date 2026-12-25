## What and why

<!-- What changes for users or operators? Link the issue if there is one. -->

## Checks

- [ ] `gofmt`, `golangci-lint run` and `go test -race ./...` pass in every module I touched
- [ ] Integration tests pass if I touched the database, patching or the API
- [ ] A bug fix has a test that fails without it
- [ ] Agents that are already installed still work with this server, and the other way round
- [ ] Docs, README and the Unreleased section of CHANGELOG.md are up to date if behavior changed
