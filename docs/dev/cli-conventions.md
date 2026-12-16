# CLI Conventions & Output Protocol

Contracts for `internal/cli`, `internal/output`, and `schemas/envelope-v3.schema.json`. Every command, flag, output field, and error code must conform to this document.

## Output Protocol: `output.Writer`

All user-facing output flows through `output.Writer` (`internal/output/output.go`). Commands pass structured data or events; `Writer` handles formatting.

```go
package output

type Writer struct { /* out, err io.Writer; mode Mode; progress, verbose bool */ }

func New(out, err io.Writer, opts ...Option) *Writer

func WithJSON() Option       // force JSON envelope mode
func WithPretty() Option     // force human-readable mode
func WithNoProgress() Option // suppress progress output
func WithVerbose() Option    // enable verbose diagnostics

func (w *Writer) Render(data any)             // JSON: envelope; Pretty: data.(Renderable).Pretty()
func (w *Writer) Exec(r *ExecResult)          // JSON: envelope; Pretty: raw remote stdout/stderr
func (w *Writer) Progress(info ProgressInfo)  // stderr, gated by --no-progress
func (w *Writer) Info(msg string)             // stderr always
func (w *Writer) Verbose(msg string)          // stderr, only when --verbose
func (w *Writer) Error(e *CmdError)           // JSON: error envelope to stdout; Pretty: stderr
func (w *Writer) Success(msg string)          // JSON: {"message": msg} envelope; Pretty: stdout

func Errorf(hint, action string) *CmdError    // defaults to CodeInternalError; chain .WithCode(...)
func BadNews() error                          // exits 1 after data was already rendered
```

### Mode Resolution

Priority order (`resolveMode` in `internal/output/output.go`):

1. Explicit flag: `--json` (`WithJSON`) or `--pretty` (`WithPretty`)
2. Environment variable: `SSHQ_OUTPUT=json` (case-insensitive) forces JSON
3. TTY detection on `stdout`: terminal → `ModePretty`; pipe/non-TTY → `ModeJSON`

Callers should not branch on output mode for formatting; let `Writer` handle it.

`--raw` (root persistent flag, allowed only on `sshq exec` and the root shortcut `sshq <alias> ...`) is not a third `Writer` mode:
- `PersistentPreRunE` (`internal/cli/root.go`) rejects `--raw` combined with `--json` or `--pretty`, and rejects `--raw` on non-exec commands, returning `invalid_usage`.
- In `PersistentPreRunE`, `--raw` maps to `WithPretty()` so stdout carries no envelope or extra sshq messages and `--raw` passes through the remote exit code. Note that `exec` still buffers and runs `normalizeRemoteResult` before handing strings to `Writer.Exec` (and direct `--script-file` may emit `w.Info` on stderr), so `Writer.Exec` prints post-processed strings rather than unbuffered raw bytes.
- `cmd/sshq/main.go` must also treat a changed `--raw` flag as `WithPretty()` when constructing the fallback error writer; otherwise a failure path leaks a JSON error envelope onto stdout after promising envelope-free stdout (caught 2026-07-27).

### `Renderable` & Map Ordering

Structured return types implement:

```go
type Renderable interface {
    Pretty() string
}
```

JSON mode serializes values via `json.Marshal` using struct tags. Because Go map iteration order is randomized, `Pretty()` implementations must sort map keys (for example, host metadata) before rendering.

### stdout Purity

For `exec`, `stdout` must contain only the remote command's stdout (in pretty/raw mode) or the JSON envelope (in JSON mode) — never sshq prompts, banners, or progress lines. Informational messages, connection notices, progress, and verbose diagnostics always go to `stderr`. Never emit default banners or ANSI escape sequences that corrupt pipes.

## JSON Envelope Contract (`sshq/3`)

Every JSON response carries `"protocol": "sshq/3"` (`output.ProtocolVersion`). `schemas/envelope-v3.schema.json` (JSON Schema draft 2020-12) is the machine-readable source of truth and is validated in `internal/cli/contract_test.go`.

Three envelope shapes exist; `data` and `error` are mutually exclusive:

```json
// Completed non-exec command
{"protocol": "sshq/3", "data": {"...": "..."}}

// Completed single remote command (exec, root shortcut, --script-file)
{"protocol": "sshq/3", "exit_code": 3, "data": {"stdout": "", "stderr": "...", "alias": "web-1", "duration_ms": 42}}

// sshq could not complete the operation
{"protocol": "sshq/3", "error": {"code": "network_error", "hint": "...", "action": "...", "details": {}}}
```

Invariants:
- Empty slices must encode as `[]`, never `null` (`writeEnvelope` normalizes top-level nil slices; nested slice fields must be initialized non-nil).
- Top-level `exit_code` appears **only** on single remote command executions (`output.ExitCoder`, implemented by `output.ExecResult`). Do not duplicate `exit_code` inside `data`, and always name the target host field `alias`.
- `cluster exec` is an aggregate result: top-level `exit_code` is forbidden. Each host entry in `data.results[]` uses `*int` (`json:"exit_code"`, **no `omitempty`**) so hosts that never returned an exit code serialize `nil` explicitly as `null` rather than omitting the field, while a real `0` stays `0` (guarded by `TestClusterHostFailureExitCodeSerializesNull` and `TestContractGoldenOutputs/cluster-exec`).
- Error envelopes contain only `protocol` and `error` (never `data` or top-level `exit_code`). `error.code`, `error.hint`, and `error.action` are required; `error.details` is optional.
- Public commands, flags, exit codes, and JSON fields/types are versioned public APIs. Prefer additive, backward-compatible changes; renaming or removing fields, flags, or changing field types is a breaking change requiring a protocol/SemVer bump, migration notes, and a `CHANGELOG.md` entry.
- Top-level `exit_code` appears only when `sshq` received a remote exit status and complete output; lost exit status, mid-run disconnects, or buffered output exceeding `exec.MaxBufferedBytes` (`10 MiB` per stream) surface as a `result_indeterminate` error envelope (exit `2`) with no `data` or partial output (guarded by `TestExecLostResult`, `TestExecOutputLimit`, `TestExecDaemonLostResult`, and `TestExecClusterLostResult`; see [remote-execution.md](remote-execution.md#command--script-execution-internalexec)).

## Process Exit Status

All commands use grep-style three-state exit codes, identical in pretty and JSON modes (`cmd/sshq/main.go`):

| Exit code | Meaning | Envelope |
|---:|---|---|
| `0` | Operation completed with a successful outcome | `data` (and top-level `exit_code: 0` for `exec`) |
| `1` | Operation completed with a non-zero / negative outcome (non-zero remote exit, unreachable `probe`, failing `doctor` check, denied `policy check`, partial `cluster` failure, etc.) | `data` |
| `2` | `sshq` could not complete the operation | `error` |

Rules:
- Never write an error into JSON and exit `0`.
- For single remote commands in normal pretty or JSON mode, non-zero remote exit codes normalize to process exit `1`; the exact remote code is carried in JSON top-level `exit_code`.
- `sshq update --check` returning an available update is a successful query: it renders `data` with `update_available: true` and exits `0` (exits `2` only when the check itself fails).
- When a command completes with a negative outcome, render `data` first and return `output.BadNews()` (exit `1`). `*output.CmdError` always renders an error envelope and exits `2`. Do not repurpose `exec.ExitError` for unrelated local status codes.
- **Sole exception to three-state exits**: `exec --raw` sets `exec.ExitError.Passthrough = true` (`internal/cli/exec.go`), causing `ProcessExitCode()` (`internal/exec/exec.go`) to return the remote exit code verbatim for drop-in `ssh` compatibility in shell scripts.

## Text Error Format

In pretty mode, `Writer.Error` writes to `stderr`:

```text
Error: <hint>
  -> <action>
```

When `action` is empty, only the first line is printed.

## Error Classification & Error Codes

Errors must be classified at the innermost layer that produces them (`sshclient.categorizeError`, `policy.BlockedError`, `transfer.*` sentinels) so the daemon and `--no-daemon` paths share identical codes (`TestContractIPCAndDirectErrorCodesMatch` checks an injected `sshclient.ErrNetwork` case across `connErrorToOutput` and `handleExec`; verify parity for new error paths as well).

CLI boundaries select the classifier that matches the operation phase (`internal/cli/context.go`, `internal/cli/cp.go`); never mix them:

| Classifier | Phase | Fallback semantics |
|---|---|---|
| `connErrorToOutput(err, alias)` | Connect (dial, handshake, auth, host key) | Unwrapped `DeadlineExceeded` → `timeout`; `net.Error` → `network_error`; otherwise `internal_error` |
| `runErrorToOutput(err)` | Post-connect execution (`exec`, `--script-file`, post-send IPC disconnect) | `DeadlineExceeded` → `timeout`; `*exec.OutputLimitError` → `result_indeterminate` (advises verifying remote state first and redirecting large output to a remote file + `sshq cp`); **everything else → `result_indeterminate`** because the remote command may already have been delivered |
| `cpErrorToOutput(ctx, err, parsed, recursive)` | Transfer (`cp`, relay) | Checks `transfer.ErrParentSource` → `invalid_usage`, `*transfer.DestinationNotDirError` → `transfer_failed`, `DeadlineExceeded` → `timeout`, other `ctx.Err()` → `transfer_failed`, `*transfer.RemoteParentMissingError` → `transfer_failed` with `--mkdirs` action, fallback → `transfer_failed` |

For why `cpErrorToOutput` uses `transfer_failed`/`timeout` on the direct path while daemon transfer stalls return `result_indeterminate`, see [file-transfer.md](file-transfer.md#timeout-and-hang-protection).

Always route post-connect execution errors — including post-send `exec` and `cluster exec` IPC disconnects — through `runErrorToOutput` (direct and daemon) rather than falling back to `internal_error` or advising blind retry, because the remote command may already have been delivered (guarded by `TestRunErrorToOutput/connection_lost_mid-run`, `TestRecvExecFramesConnectionLostAfterCommandSentIsIndeterminate`, and `TestExecClusterIPCDisconnect`).

### Error Code Registry (`output.AllCodes()`)

`output.AllCodes()` (`internal/output/output.go`) is the single source of truth for the 15 allowed lowercase `snake_case` `error.code` values. Both `schemas/envelope-v3.schema.json` and `skills/sshq/SKILL.md` are tested against it in `internal/cli/docs_contract_test.go`.

| Code | Meaning | Expected next step |
|---|---|---|
| `invalid_usage` | Invalid arguments or flag combination | Fix CLI invocation and retry |
| `host_not_found` | Alias missing from SSH config | Run `sshq ls` to verify aliases |
| `config_unavailable` | SSH config missing/unreadable/failed to save, or `config.toml` unreadable/invalid (an absent optional `config.toml` is valid) | Fix config file and retry |
| `network_error` | Dial, DNS, or TCP connectivity failure | Fix network path and retry |
| `timeout` | Local `--timeout` budget expired (remote command may still be running) | Increase `--timeout` or check remote state before retrying side effects |
| `auth_failed` | SSH authentication rejected | Check keys, agent, or credentials |
| `host_key_unknown` | Remote host key not in `known_hosts` | Run `sshq trust <alias>` |
| `host_key_mismatch` | Remote host key differs from `known_hosts` | Verify out-of-band, then `sshq trust <alias> --replace` |
| `policy_blocked` | Blocked by capability policy | Run `sshq policy check`; human grants if appropriate |
| `credential_error` | Credential store locked, missing entry, or corrupt | Run `sshq credential set` or provide passphrase |
| `result_indeterminate` | Operation may have executed, but the outcome was lost (disconnect, missing exit status, or `exec` output over the `10 MiB` per-stream cap) | **Do not retry blindly**; verify remote state first (`action` must not advise blind retry) |
| `transfer_failed` | File transfer did not complete as requested | Fix issue from `hint` and retry |
| `daemon_error` | Invalid daemon response or IPC protocol error | Check `sshq daemon status` or pass `--no-daemon` |
| `audit_write_failed` | Fail-closed audit log could not be initialized or written | Fix `[audit]` path or permissions |
| `internal_error` | Unclassified internal error | Treat as a classification bug if expected |

Boundary rule:
- Any **expected** failure returning `internal_error` is a missing-classification bug (locked by `TestContractFailureMatrix` in `internal/cli/contract_test.go`; add a row when introducing a new expected failure path).
- `timeout` vs `result_indeterminate` splits by what the caller should do next: local deadline hit → `timeout` (adjust budget / check state); connection lost, missing exit status, or oversized buffered output → `result_indeterminate` (never blindly retry). Oversized output intentionally reuses `result_indeterminate` rather than introducing a new error code so agents treating other `error` envelopes as "never reached remote, safe to retry" do not re-execute a completed command.

## Persistent Flags Across Direct and Daemon Paths

Root persistent flags (`internal/cli/root.go`): `--json`, `--pretty`, `--raw`, `--no-progress`, `--config`, `--verbose`/`-v`, `--timeout` (default `30s`). (`--no-daemon` is registered locally on `root`, `exec`, `cp`, and `cluster exec` rather than persistently.)

Because the daemon runs in a separate process, **root persistent flags do not automatically take effect on the daemon path** — every persistent flag that affects remote execution must be explicitly serialized into the corresponding IPC payload (for `cp`, guarded by `TestTransferPayloadsCarryTimeout` and `TestTransferPayloadCarriesMkdirs`) and consumed by the daemon handler (not covered by those tests). Note that `--config` is **not** forwarded over IPC; the daemon resolves aliases from its startup config file (see [ipc-protocol.md](ipc-protocol.md#state-freshness-no-stale-in-memory-snapshots-2026-07-11)).

Rules for flag forwarding and durations:
1. **Round up sub-second timeouts to whole seconds** when serializing into integer-second IPC fields: `int((timeout + time.Second - 1) / time.Second)`. Truncating `--timeout 500ms` to `0` drops the requested limit (`cp` rounds up; `exec`/`script`/`cluster-exec` currently truncate to `0`, which causes the daemon to fall back to its `30s` default).
2. **Use `cmd.Flags().Changed(name)`** to test whether the user passed a flag; never compare the flag value against its default, because explicitly passing the default value can have distinct semantics.
3. **`--timeout` should keep one meaning (overall deadline)** rather than changing semantics per command, with one intentional default difference: `cp` **does not inherit root's 30s default** (`internal/cli/cp.go` applies an overall deadline only when `cmd.Flags().Changed("timeout")`), because a fixed wall-clock default caps transferable file size regardless of link health. Current exceptions to note: `cluster exec` budgets `--timeout` per host, and `tunnel start` uses a fixed `30s` dial timeout. See [file-transfer.md](file-transfer.md#timeout-and-hang-protection) for daemon stall handling.

## Cobra Command Construction

Commands in `internal/cli/` follow ten structural rules:

1. **Constructor functions only** (`func newExecCommand() *cobra.Command`) — never package globals initialized in `init()`.
2. **Return errors from `RunE`** — never call `os.Exit` inside command handlers.
3. **Keep handlers thin** — parse args, validate, delegate to `internal/*` services, render via `output.Writer`.
4. **Propagate context** via `ExecuteContext` and `cmd.Context()`.
5. **Use `cmd.OutOrStdout()` / `cmd.ErrOrStderr()`** — never write directly to `os.Stdout` / `os.Stderr`.
6. **Set `SilenceUsage: true` and `SilenceErrors: true`** on the root command so `cmd/sshq/main.go` renders errors once.
7. **Build a fresh `NewRootCommand()`** per test so command state never leaks across tests.
8. **Do not introduce Viper.**
9. **Shell completion callbacks must not open network connections.**
10. **Do not upgrade Cobra or other production dependencies** as a side effect of unrelated changes.

Context-based writer setup (`internal/cli/root.go`):

```go
// PersistentPreRunE
w := output.New(cmd.OutOrStdout(), cmd.ErrOrStderr(), opts...)
cmd.SetContext(withWriter(cmd.Context(), w))

// Subcommand RunE
w := writerFrom(cmd.Context())
w.Render(config.HostList(hosts))
```

## Command Documentation Sync

Any change that adds/removes a Cobra command or subcommand, changes `Use`/`Short`/`Long`/`Example` or flags, changes `# sshq:` metadata format, or adds a policy `Kind` requires syncing documentation.

### 1. Regenerate Skill References

```bash
go run ./cmd/sshq docs --skill skills/sshq/references/
```

`internal/cli/docs.go` (`skillGroups`) generates five command-reference files (`exec-transfer.md`, `config.md`, `cluster-tunnel.md`, `policy.md`, `discovery.md`) plus four recipe files (`windows-paths.md`, `windows-encoding.md`, `windows-background.md`, `remote-windows-support.md`). `TestEveryTopLevelCommandIsGrouped` fails if a new non-hidden top-level command is left unassigned.

### 2. Verify Drift — and Know Its Blind Spot

```bash
go run ./cmd/sshq docs --verify skills/sshq/references/
```

`docs --verify` diffs freshly generated output against committed files in `skills/sshq/references/` (exits `0` if identical, `1` with diff summary on drift).

**Structural blind spot**: because `docs --verify` compares the generator against its own saved output, anything the generator omits passes silently — so coverage assertions in `internal/cli/docs_contract_test.go` must pull expected flags and codes from the Cobra tree or code constants rather than the generator (guarded for root persistent flags by `TestDocsIncludeRootPersistentFlags`):

| Assertion | Ground truth source |
|---|---|
| Generated refs include all root persistent flags and `--timeout` default | `NewRootCommand().PersistentFlags()` |
| `skills/sshq/SKILL.md` error code table | `output.AllCodes()` |
| `schemas/envelope-v3.schema.json` `error.code` enum | `output.AllCodes()` |
| `SKILL.md` `exec`/`cp` `Flags:` lines | Command `NonInheritedFlags()` |
| Documented `sshq ...` commands in `SKILL.md` and `references/*.md` | Cobra command tree (`TestSkillDocumentedCommandsMatchCobraTree`, checking `Find`/`ParseFlags`/`Args` on `bash` code fences) |

Self-check when adding a doc contract test: temporarily comment out the corresponding output block in the generator and confirm the test fails.

### 3. Build Order for Embedded Skills (`go:embed`)

`skills/sshq/embed.go` embeds `SKILL.md` and `references/*.md` at compile time, and `sshq skill install` / `skill update` writes the embedded copy — not the working tree files. After changing the docs generator, run the steps in order:

```text
edit generator -> go build -> docs --skill -> go build (re-embeds updated files) -> skill install
```

Skipping the second build leaves `skill status` reporting a matching version (it compares version strings, not file contents) while installing stale content. Because `skill install` targets one location at a time (`--project` / `--codex`) while `skill update` updates all existing installations, verify every installed target directory with `diff -r --exclude=embed.go skills/sshq/ <installed-skill-dir>`.

### 4. Manual Sync When Behavior Changes Without Flag Changes

`docs --verify` and `docs_contract_test.go` only catch command/flag/code-table drift. When behavior changes (destination rules, timeout semantics, error codes, output fields) without changing flags — or when adding/removing a top-level command — manually check and update:

- `docs/en/guide/*.md` and `docs/zh-CN/guide/*.md` (keep bilingual guides aligned)
- `skills/sshq/SKILL.md` (routing table on top-level command add/remove; canonical form only, see [agent-ergonomics.md](agent-ergonomics.md#r5-skill-docs-teach-only-the-canonical-form))
- Hand-written contract tables inside `internal/cli/docs.go`
- `CHANGELOG.md` (`Unreleased`)

Search `docs/`, `skills/`, and `README*.md` for affected commands and old-behavior keywords to confirm every example still holds under the new semantics.
