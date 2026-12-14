# Contributing

Bug reports, fixes and small features are welcome. For anything large, open an
issue first so we can agree on the shape before you write it.

## Setup

You need Go (the version in `go.mod`) and, to run the dashboard scripts' syntax
check, Node. The harnesses (Claude Code, pi, opencode, Codex) and a model backend are
only needed for the real-harness tests.

```sh
go build ./...
go test ./...                                   # unit tests; broker tests use a fake adapter
go run web/devserver/main.go                    # dashboard against a mock broker on :7979 (token "dev")
```

Run a sandboxed broker without touching your real setup:

```sh
AT_CONFIG_DIR=/tmp/at-cfg AT_DATA_DIR=/tmp/at-data AT_SOCKET=/tmp/at.sock go run ./cmd/agents-teams serve
```

`AT_IT=1 go test ./internal/adapter/adaptertest` runs against real harnesses and
models; it is not part of CI.

## Before you open a pull request

CI runs the same checks:

```sh
gofmt -l .            # must print nothing
go vet ./...
go test ./...
for f in web/static/*.js; do node --check "$f"; done
```

- Add or update a test with every behaviour change. Broker behaviour is tested
  through `newTestBrokerWith` in `internal/broker` with a fake adapter; external
  tools (such as the `unswarm` CLI) are stubbed, never called.
- The dashboard is plain ES modules with no build step. Keep it that way.
- Keep `docs/API.md` and the README in step with RPC and config changes.
- Do not commit tokens, keys, or paths from your machine.
- One logical change per commit, with a message that says why.

## Design

`docs/DESIGN.md` describes the model: roles, grants, policy, leases, the model
registry and capacity. Read it before changing delegation or scheduling.
