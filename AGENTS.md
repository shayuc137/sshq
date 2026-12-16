# sshq

Cross-platform SSH management CLI built for AI agents. Single Go binary, distributed through GitHub Releases.

Commands cover remote execution, file transfer, SSH config management, cluster execution, tunnels, probing and a connection-pooling daemon. Setup, project layout, code style and commit format are in [CONTRIBUTING.md](CONTRIBUTING.md).

## Commands

```bash
go build ./...
go vet ./...
staticcheck ./...
go test -race ./...
go run ./cmd/sshq docs --verify skills/sshq/references/   # generated docs match the command tree
```

CI runs vet, staticcheck, tests and the build on Linux, and the test suite again on macOS and Windows.

## Read before you change

These documents record contracts and past failures that the code alone does not show. Read the one for the area you are touching.

| Area | Read first |
|---|---|
| `internal/cli`, `internal/output`, `schemas/`; any command, flag, output field or error code | [docs/dev/cli-conventions.md](docs/dev/cli-conventions.md) |
| A new command, or a change to what a command prints or suggests | [docs/dev/agent-ergonomics.md](docs/dev/agent-ergonomics.md) |
| `internal/ipc`, `internal/pool`, `internal/tunnel`, daemon handlers | [docs/dev/ipc-protocol.md](docs/dev/ipc-protocol.md) |
| `internal/sshclient`, `internal/hostkey`, `internal/config`, `internal/probe`; authentication, ProxyJump, retries | [docs/dev/connections.md](docs/dev/connections.md) |
| `internal/exec`, `internal/remote`, `internal/powershell`; shell detection, quoting, encoding | [docs/dev/remote-execution.md](docs/dev/remote-execution.md) |
| `internal/transfer`, the `cp` command | [docs/dev/file-transfer.md](docs/dev/file-transfer.md) |
| `internal/appconfig`, `internal/policy`, `internal/credential`, `internal/audit`, `internal/updater` | [docs/dev/security.md](docs/dev/security.md) |
| Writing tests, or deciding whether a change is done | [docs/dev/testing.md](docs/dev/testing.md) |
| Why the project is built this way | [docs/dev/design-decisions.md](docs/dev/design-decisions.md) |

When a change makes one of these documents wrong, fix the document in the same change.

## Keep user-facing docs in step

After changing a command, flag or metadata format, regenerate the skill reference:

```bash
go run ./cmd/sshq docs --skill skills/sshq/references/
```

`docs --verify` only catches differences in the command tree. When behaviour changes but flags do not, also update the guides in `docs/en/` and `docs/zh-CN/`, `skills/sshq/SKILL.md` and `CHANGELOG.md` by hand.

## Where documents go

- **Committed**: lasting contracts and the reasons behind them go in `docs/dev/`. A decision that is costly to reverse and had real alternatives gets its own ADR in `docs/decisions/`.
- **Not committed**: ideas, specs, plans, task lists and handoff notes are working papers. Write them to `docs/ideas/`, `SPEC*.md`, `spec/` or `tasks/`, which git ignores. Do not force-add them, even if a workflow or skill says to commit the spec.
- When the work is done, move whatever stays true from the working papers into `docs/dev/`.
- Ignored files do not appear in a new worktree. Refer to them by absolute path in the main checkout.

## Boundaries

- Never put real hostnames, IP addresses, usernames or credentials in code, tests, docs or examples.
- Do not upgrade production dependencies as a side effect of another change.
- Ask before changing a public flag, JSON field, exit code or default security behaviour.
