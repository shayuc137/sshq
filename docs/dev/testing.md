# Testing & Definition of Done

Testing strategy, CI gates, known test pitfalls, and completion criteria for `sshq`.

## Test Layers & CI Matrix

CI (`.github/workflows/ci.yml`) runs on every push and pull request to `main` using Go 1.26:
- **`test` job (`ubuntu-latest`)**: `go vet ./...`, `staticcheck ./...`, `go test -race -v ./...`, and `go build -o sshq ./cmd/sshq/`.
- **`platform` job (`macos-latest`, `windows-latest`)**: `go test -race ./...`.

> Note: `.github/workflows/ci.yml` does **not** currently execute `go run ./cmd/sshq docs --verify skills/sshq/references/`. Always run it locally after CLI or docs changes (see `AGENTS.md`). `go test ./...` does run `internal/cli/docs_contract_test.go`, which checks documented commands, error code tables, and flag coverage.

Releases (`.github/workflows/release.yml`, `.goreleaser.yml`) build 6 version-less archives (`linux`/`darwin`/`windows` × `amd64`/`arm64`) plus `checksums.txt`.

### Key Contract & Regression Suites

| Suite | Location | What it locks down |
|---|---|---|
| Envelope & failure contracts | `internal/cli/contract_test.go` | 5 golden outputs (`exec`, `cluster-exec`, `cp`, `probe`, `ls`) validated against `schemas/envelope-v3.schema.json`; 8-case `TestContractFailureMatrix` (`code != "internal_error"`); `TestContractIPCAndDirectErrorCodesMatch` (compares an injected `sshclient.ErrNetwork` across `connErrorToOutput` and `handleExec`). Regenerate goldens with `go test ./internal/cli -run Contract -update` and review the diff. |
| Docs & Cobra contracts | `internal/cli/docs_contract_test.go` | `bash`-fenced `sshq ...` lines pass Cobra `Find`/`ParseFlags`/`Args` (syntax check, not runtime execution); root shortcut shares `exec` flags; `envelope-v3.schema.json` and `SKILL.md` error codes equal `output.AllCodes()`; root persistent flags appear in generated refs; every top-level command is assigned in `skillGroups`. |
| Exec status, output cap & framing | `internal/cli/exec_result_test.go`, `internal/cli/exec_test.go`, `internal/exec/script_test.go` | In-process fake SSH server covering TCP drops, missing `exit-status`, 10/11/16 MiB buffered cap draining and `OutputLimitError`, POSIX script early exit, streaming write failure vs non-zero exit, daemon UTF-8/escaped-byte chunking, cluster lost/large results, post-send IPC disconnect `action` checks, and PowerShell cleanup preserving run errors. |
| Auth candidate merging | `internal/sshclient/auth_test.go` | 12 modes covering agent + explicit key + default key fallback, password fallback, and agent socket cleanup on all success/failure paths. |
| Transfer destination & commit | `internal/transfer/dest_test.go`, `sftp_test.go` | Full `resolveTarget` matrix, `relUnder` edge cases, idempotent `dst/` retries, `-r` on single file, directory overwrite rejection via in-memory `sftp.InMemHandler()`. |
| Self-updater | `internal/updater/*_test.go`, `internal/cli/update_test.go` | Semver comparison, host/redirect allowlist, checksums, unique-file archive extraction, swap/rollback fault injection, Windows running-exe `.old` swap (`replace_windows_test.go`). |

## Testing Pitfalls & Mandatory Guards

### 1. Isolate User Directories & Close Handles (`TestMain`) (2026-10-22)

**Past failure**: `internal/cli` tests originally set only `XDG_CONFIG_HOME`, so on Linux/macOS/Windows they silently read the developer's real `~/.ssh/config`, `~/.ssh/id_ed25519`, `profiles.json`, or connected to a live local daemon. Unclosed audit loggers also passed on Linux but failed `t.TempDir()` cleanup on Windows (`being used by another process`).

**Rules**:
- `internal/cli/main_test.go` defines `TestMain` and `setTestConfigDir(t)` isolating all six directory variables (`HOME`, `USERPROFILE`, `XDG_CONFIG_HOME`, `XDG_CACHE_HOME`, `APPDATA`, `LOCALAPPDATA`). Any other package whose tests execute the root command or call `os.UserConfigDir` / `os.UserHomeDir` must apply the same isolation.
- Use `setTestConfigDir(t)` (which returns the platform's real `os.UserConfigDir()`) instead of manually joining `$XDG_CONFIG_HOME/sshq`.
- Always close opened files and `audit.Logger` instances in `t.Cleanup` (see `TestReconcileAuditLifecycle` in `internal/cli/daemon_audit_test.go`), even when Linux does not complain.
- Verify zero host-state leaks on Linux with `strace -f -e trace=openat -o log ./cli.test` and check for hits on `$HOME/.config/sshq` or `$HOME/.ssh`.

### 2. Verify Daemon Presence in Manual and Integration Tests (2026-07-11)

Because CLI commands automatically fall back to direct connections when the daemon is stopped, a passing `exec` or `cp` proves nothing about the daemon path if the daemon died unexpectedly.

**Rules**:
- Every manual or integration check of daemon behavior must record presence evidence: `-v` output showing `daemon reused=<bool>` (emitted only on the daemon path) or non-empty `connections` in `sshq daemon status`.
- `sshq daemon start` runs in the foreground; launch it in scripts with `setsid ... &` so subshell/task teardown does not kill the daemon process group prematurely.

### 3. Never Hardcode the Current Binary Version in Assertions

- Compute expected versions dynamically via `version.Number()` or `currentSkillVersion()` (as in `internal/cli/skill_test.go` and `docs_contract_test.go`).
- For simulated upgrade tests, use an unreachable sentinel such as `99.99.99` rather than the next real release number.
- After bumping a version, run the full `go test ./...` without filtering output.

### 4. In-Memory Doubles Hide Transport and OS Limits

Unit tests alone cannot prove the following behaviors; validate them against real targets when changing these areas:

- **ProxyJump `SetDeadline`**: `net.Pipe` implements `SetDeadline`, whereas real ProxyJump `tcpChan` connections reject it — verify tunneled timeout paths over a real jump host (see [connections.md](connections.md#ssh-channel-deadline-gotcha-2026-07-10)).
- **Hung SFTP/SSH reads**: in-memory stalled readers unblock on `Close()`, unlike real `pkg/sftp` (see [file-transfer.md](file-transfer.md#direct-path-known-limitation-on-hung-sftpssh-reads-2026-08-02)). Validate any hang-protection change only under these conditions: use a dedicated test host, confirm the SFTP transfer is actively in the copy phase, identify and verify the exact single `sftp-server` PID belonging to that transfer (never `pkill -f`, which matches its own shell wrapper), arrange `kill -CONT` **independently of the tested `sshq` session** (so session timeout or `SIGKILL` cannot prevent resume), and confirm the process resumed afterward.
- **In-memory SFTP server on Windows**: `pkg/sftp`'s request server cleans paths with host `filepath.Clean`, rewriting `C:` to `C:.` on Windows hosts. Drive-root in-memory tests therefore skip on Windows (`TestSFTPWindowsDriveRootContents` in `internal/transfer/sftp_test.go`); production clients use pure slash strings.
- **Windows stat errors under a regular file**: branch platform assertions when placing a path beneath a regular file (`ENOTDIR` on Linux vs `os.ErrNotExist` on Windows; see [remote-execution.md](remote-execution.md#profile-cache-freshness--cross-process-coherence)).
- **Raw Windows bytes & shell quoting in fixture scripts**: capture raw bytes from `internal/exec` rather than `jq -r`, and pipe directly or use `printf '%s'` rather than `zsh` `echo` (see [remote-execution.md](remote-execution.md#output-post-processing-order--powershell-clixml-2026-07-10)).

### 5. Cross-Compiling Test Binaries for a Windows Host

To run package tests on a Windows machine without installing Go there:

```bash
GOOS=windows GOARCH=amd64 go test -c -o /tmp/wt/transfer.test.exe ./internal/transfer/
sshq cp -r --mkdirs /tmp/wt win-1:sshq-wt/
sshq exec win-1 'cd sshq-wt/wt; .\transfer.test.exe' --timeout 180s
```

Caveats:
- Pass `--mkdirs` (or pre-create `sshq-wt`) so uploading to a clean host does not fail with `RemoteParentMissingError`.
- Do not pipe the test binary into `Select-Object -Last 20` without forwarding `$LASTEXITCODE` (e.g., via a `--script-file` script); a trailing PowerShell cmdlet masks a non-zero test exit code.
- Quote `-test.run` flags in PowerShell (`'-test.run=^TestX$'`) because PowerShell splits unquoted arguments at `.`.
- `internal/cli` contract/skill tests read repository files (`schemas/`, `skills/`, `testdata/`); standalone `.test.exe` binaries fail those checks unless run from a repo checkout or diffed against a baseline binary built from `HEAD`.

### 6. Sanitized Fixtures Only

Never put real hostnames, public IPs, personal usernames, private keys, or personal paths in tests, goldens, or examples. Use RFC 5737 documentation addresses (`192.0.2.x`), ephemeral generated keys, and generic aliases (`web-1`, `bastion`, `win-1`).

## Required Coverage Checklist

When modifying a subsystem, ensure tests cover the applicable scenarios (and verify platform-specific features on the target OS):
- **CLI & output contracts**: exit codes `0`/`1`/`2` with pretty/JSON parity, single error rendering, and `result_indeterminate` assertions verifying `action` does not advise blind retry (`TestExecLostResult`, `TestExecOutputLimit`, `TestExecDaemonLostResult`, `TestRecvExecFramesConnectionLostAfterCommandSentIsIndeterminate`, `TestExecClusterIPCDisconnect`).
- **Connections & auth**: unknown/matching/mismatched host keys; agent + file key + password fallback; ProxyJump chain and closer teardown; idle pool expiry and re-dial; unit and integration coverage of retry/no-retry decisions.
- **Execution**: Linux bash, OpenWrt/BusyBox (`linux` + `ash`), Windows PowerShell and `cmd` (including a real Windows host `doctor` scenario with `DefaultShell` unset); non-zero remote exit executes once; post-send disconnect and missing `exit-status` return `result_indeterminate` without re-execution or partial output (`TestExecLostResult`, `TestExecDaemonLostResult`, `TestExecClusterLostResult`); large output (`>10 MiB` per-stream buffered cap) drains to completion and returns `result_indeterminate` without silent truncation or stalling (`TestExecOutputLimit`); `<=10 MiB` output with control characters and multi-byte UTF-8 crosses daemon framing intact (`TestExecDaemonLargeOutput`); early script exit preserves real exit status (`TestExecScriptEarlyExit`); streaming write failure is not masked by non-zero exit (`TestExecStreamingWriteFailure`); NUL/binary/non-UTF-8 bytes; cancellation cleans up sessions.
- **Transfers**: SFTP and raw fallback; detected Windows + PowerShell/cmd blocks raw fallback; bounded memory on large files; partial failure temp cleanup; relay abort on either end; raw engine, real relay, and Windows destination resolution verified on **both** direct and daemon paths; paths with `C:\...`, `C:/...`, UNC, spaces, quotes, backslashes, colons, newlines, Unicode, shell metacharacters, leading `-`, and no reliance on MSYS argument conversion.
- **Cluster & IPC**: partial host failure (`exit_code: null` vs `0`), deterministic alias-sorted results on both direct and daemon paths, cancellation, concurrent frame serialization, IPC `DetectV1` (including invalid JSON), missing `action`, `MakeEnvelope` with `nil` payload, legacy `Frame` without `Payload`, `MakeResultFrame` round-trip, `--no-daemon` bypass, dispatch fallback on connect/send failure, and protocol version mismatch.
- **Fuzz targets**: config parsing, shell quoting, path normalization, and IPC/protocol decoding are target areas for Go fuzz tests (`Fuzz*`, none added yet).

## Definition of Done

A change is complete only when all of the following hold:

1. Behavior matches requirements without introducing undeclared external tool dependencies.
2. Happy paths, error paths, cancellation, and boundary inputs are tested.
3. No silent data loss, no silent re-execution of side-effecting operations, and no secret leaks.
4. `gofmt`, `go vet ./...`, `staticcheck ./...`, `go test -race ./...`, and `go build ./...` pass; any platform not verified directly is stated honestly (never inferred as passing).
5. Output formats, exit codes, and error codes conform to [cli-conventions.md](cli-conventions.md) and `schemas/envelope-v3.schema.json`.
6. User-facing docs, `--help`, generated `skills/sshq/references/` (`docs --verify`), and `CHANGELOG.md` are in sync with the change.
7. Any new dependency has been vetted for maintenance, license compatibility, cross-platform support, and necessity.
8. No real hosts, IPs, usernames, credentials, or local paths remain in diffs or fixtures.
