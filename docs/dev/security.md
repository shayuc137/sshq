# Security, Policy, Audit & Self-Update

Contracts for `internal/appconfig`, `internal/credential`, `internal/policy`, `internal/audit`, and `internal/updater`.

## Application Config (`internal/appconfig`)

`appconfig.DefaultPath()` (`internal/appconfig/load.go`) resolves to `<os.UserConfigDir()>/sshq/config.toml` (`~/.config/sshq/config.toml` on Linux, `~/Library/Application Support/sshq/config.toml` on macOS, `%APPDATA%\sshq\config.toml` on Windows).

- Parsed strictly with `github.com/pelletier/go-toml/v2` and `DisallowUnknownFields()`. Unknown keys fail validation immediately rather than silently disabling intended rules.
- Only `[policy]` and `[audit]` sections exist. A missing file produces an empty config (`Exists() == false`), leaving policy and audit disabled.
- `ReloadIfChanged()` reloads on `ModTime` change (and resets to empty if the file is deleted).
- **Fail-closed on corrupt config**: if `config.toml` exists and fails to parse, sensitive operations (`exec`, `script`, `cp`, `cluster exec`, `tunnel start`/`stop`) abort with `config_unavailable` on both direct and daemon paths.

## Credential Store (`internal/credential`)

`sshq` stores optional host passwords in an `age`-encrypted file (`filippo.io/age` + `filippo.io/age/agessh`) at `<os.UserConfigDir()>/sshq/credentials.age` (`credential.DefaultPath()`). OS keyrings (macOS Keychain, Windows Credential Manager, Linux Secret Service) are not used.

- **Encryption & decryption**:
  1. **SSH key mode (primary)**: `discoverSSHKeys()` scans `~/.ssh/id_ed25519` and `~/.ssh/id_rsa` for **unencrypted** private keys (`agessh.ParseIdentity`). Encrypted SSH private keys are skipped.
  2. **Passphrase fallback**: when no unencrypted SSH key recipients are available, encryption uses `age.NewScryptRecipient(passphrase)`. Decryption tries all discovered SSH identities plus scrypt if a passphrase callback is configured.
- **Passphrase acquisition**:
  - Management commands (`credential set/delete/list`) prompt on a TTY; `credential set` always requires a TTY for secret input.
  - Runtime commands check `SSHQ_CREDENTIAL_PASSPHRASE` first, then fall back to a TTY prompt.
  - The daemon calls `prewarmCredentialPassphrase` (`creds.List()`) at startup while TTY or `SSHQ_CREDENTIAL_PASSPHRASE` is available; `Store.getPassphrase()` caches the result via `sync.Once`.
- **Permissions & writes**:
  - Atomic temp + `Sync()` + `Rename()` + `syncDir()` (requests `0700` dir, `0600` file; no file locks).
  - Unix (`secure_unix.go`): `checkFilePermission` rejects any group/other permission bits (`perm&0077 != 0`) on every read; note `os.MkdirAll` does not tighten pre-existing directories.
  - Windows (`secure_windows.go`): permission checks and `syncDir` are no-ops, and rename/chmod semantics follow Go's Windows `os` rules.
- **Hard rules**: Never store passwords, private keys, or passphrases in `~/.ssh/config` comments, shell command history, debug/regular logs, error stacks, or JSON output. Never store an "encrypted" password alongside a fixed decryption key in the same directory and claim it is secure.

## Capability Policy (`internal/policy`)

Regex command blacklists are a safety belt against accidental commands, **not** a hard sandbox for untrusted arbitrary shell execution (e.g., `sh -c "$(echo ... | base64 -d)"` can evade command-name regexes). Whitelists (`command_whitelist`, path whitelists, forward whitelists) narrow the allowed surface, though broad regexes still require care against shell metacharacters.

### Rule Kinds & Evaluation

Supported `Kind` values (`internal/policy/policy.go`): `command`, `local-path`, `remote-path`, `local-forward`, `remote-forward`.

- **Commands (`internal/policy/command.go`)**: Go RE2 regular expressions matched against the full command string (`command_whitelist`, `command_blacklist`). When `command_whitelist` is non-empty and neither the whitelist nor an active temporary grant matches, evaluation returns denied immediately (`ReasonWhitelistMiss`). Otherwise `command_blacklist` runs afterward, guaranteeing **temporary grants never override blacklists**.
- **Local paths (`internal/policy/path.go`, `path_unix.go`, `path_windows.go`)**: empty `local_path_whitelist` allows all. Candidates expand `~`, resolve to absolute paths, walk up symlinks to the deepest existing ancestor (`evalSymlinksBestEffort`), and require a path-boundary prefix match (lowercased on Windows).
- **Remote paths (`internal/policy/path.go`)**: empty `remote_path_whitelist` allows all. Entries and candidates must be absolute (POSIX `/...`, Windows drive `C:/...`, or UNC `//server/share`); `\` is normalized to `/` and `/` never matches Windows drive or UNC paths. **Known limitation**: policy checks the requested path string only; remote symlinks and junctions are not resolved server-side.
- **Tunnel forwards (`internal/policy/forward.go`)**: `local_forward_whitelist` checks `remoteAddr` on `-L` tunnels; `remote_forward_whitelist` checks `localAddr` on `-R` tunnels. Entries use `host:port` where `host` is `*` or case-insensitive exact match, and `port` is `*`, `lo-hi`, or an integer in `0..65535`.

### Merging & Precedence (`internal/policy/merge.go`)

1. If `config.toml` does not exist, policy is disabled.
2. If `policy.default.enabled == false`, policy is disabled immediately **before** inspecting `policy.hosts.<alias>`.
3. Otherwise, a host entry with `enabled = false` disables policy for that alias.
4. `mode` defaults to `"append"` (deduplicated union of `default` and host rules); `"override"` replaces all six rule slices with the host's rules. Any other value fails closed with `ReasonConfigError`.

### Temporary Grants (`internal/policy/grant.go`, `internal/cli/policy.go`)

- `MaxGrantTTL = time.Hour`; `--ttl` is truncated to whole seconds and must be `1s <= ttl <= 1h` (zero seconds is rejected).
- Grants live in daemon memory only (`GrantManager`) and are reaped every `60s`.
- `sshq policy grant` must remain human-gated: the CLI opens the controlling terminal directly (`openControlTerminal()` → `/dev/tty` on Unix, `CONIN$` on Windows), verifies `term.IsTerminal`, and requires typing the exact `<alias>` to confirm (the daemon `policy-grant` IPC handler relies on the CLI prompt and local `0600` socket rather than checking a TTY itself).
- Direct-path commands honor active daemon grants by querying `policy-list` over IPC when `ipc.IsRunning()`.

### Enforcement Coverage & Validation

- Enforced on both direct and daemon paths for remote operations: `exec`, `exec --script-file` (checks full script content against `CheckCommand`), `cp` (upload, download, relay), `cluster exec` (pre-flight checks **all** aliases; if any alias is denied, zero hosts run and `policy_blocked` is returned), and `tunnel start`.
- `BlockedError.ToOutputError()` (`internal/policy/error.go`) emits `output.CodePolicyBlocked` (exit `2`). Path and forward `hint` strings redact known secret patterns in the input snippet and truncate the snippet to 120 runes before formatting into the hint template, whereas `action` embeds the full path/forward input (or `<command-regex>` placeholder on whitelist misses, or descriptive guidance on blacklist/config errors) — do not assume raw error objects are fully redacted for logging.
- `sshq policy check <alias>` validates a single candidate and exits `0` (allowed) or `1` (`output.BadNews()`, denied). `sshq policy validate` verifies regexes, path syntax, forward syntax, merge mode, `audit.max_size`, and — when the SSH config store loads cleanly — host alias existence.
- **Scope boundary**: local management and host-discovery commands (`ls`, `search`, `info`, `probe`, `doctor`, `trust`, `config`, `cache`, and daemon `profile`) are outside capability policy gating.

## Audit Logging (`internal/audit`)

- **Opt-in JSONL (`SchemaVersion = 1`)**: disabled unless `[audit] enabled = true`. Default path is `<os.UserConfigDir()>/sshq/audit.log` (`audit.go`); custom paths expand leading `~`.
- **Tracked operations**: `exec`, `cp`, `cluster-exec`, `tunnel-start`, `tunnel-stop`, recording `timestamp` (UTC `RFC3339Nano`), `alias`/`aliases`, `operation`, `summary`, `result` (`success`/`error`/`blocked`), `duration_ms`, `source` (`direct`/`daemon`), `exit_code` (`*int`, `null` when absent), and optional error/policy fields.
- **Redaction (`internal/audit/redact.go`)**: `RedactSummary` replaces control characters, collapses whitespace, scrubs `password|passwd|passphrase|token|secret|api[_-]?key` values (both `key=val` and `key val`), and truncates to `SummaryLimit = 200` runes. `--script-file` logs `ScriptSummary` (`script sha256=<hex> bytes=<len> first_line=<firstLine>`) instead of the full script body. Debug and default logs must also redact secrets and omit full command/file bodies.
- **Rotation (`internal/audit/rotate.go`)**: `DefaultMaxSize = 10 MB` (`10 * 1000 * 1000`, configurable via `max_size` parsed by `appconfig.ParseSize`). Rotates under mutex before writing when `size > 0 && size+entrySize > maxSize` to `<base>-YYYYMMDD-HHMMSS<ext>` (requests `0600` on Unix). `sshq audit` (`audit.Query`) scans current and rotated files, skipping corrupt lines.
- **Fail-closed behavior and failure timing**:
  - **Initialization**: CLI commands that initialize the audit logger (all except `update`, `skill*`, `daemon*`, and `audit*`, which skip CLI logger setup) and `daemon start` fail closed with `output.CodeAuditWriteFailed` before executing any operation if auditing is enabled and the logger cannot be opened.
  - **Daemon hot-reload**: when a `config.toml` change makes `reloadAppConfig` / `reconcileAudit` fail, `route` rejects **sensitive** requests (`isSensitiveAction`) with `output.CodeConfigUnavailable` and dispatches other requests to their handlers (`status` still works; `policy-list` checks the config itself and reports the same code). While auditing stays enabled and `auditLog == nil`, later requests that reach `sendAudit` fail with `output.CodeAuditWriteFailed`.
  - **Post-execution recording**: `exec`, `cp`, and `cluster-exec` write audit entries **after** the remote operation completes, so `audit_write_failed` means the audit record failed and the command could not report success — **not** that the remote operation did not run (verify remote state first). Only `handleTunnelStart` compensates by calling `dc.tunnels.Stop(t.ID)` if recording the start audit entry fails.

## Explicit Self-Update (`internal/updater`, `internal/cli/update.go`)

Updates are strictly user-triggered (`sshq update [--check] [--timeout duration]`). Never check for or download updates during normal commands, daemon startup, or background tasks.

```go
type Mode uint8
const (
    ModeCheck Mode = iota
    ModeApply
)
func New(currentVersion string) *Updater
func (u *Updater) Run(ctx context.Context, mode Mode) (Result, error)
```

### Security & Integrity Contracts

1. **Endpoint & redirect allowlist (`release.go`, `updater.go`)**: queries `https://api.github.com/repos/shayuc137/sshq/releases/latest`. Requires HTTPS and restricts requests, asset URLs (which must also end with the exact asset filename), and every HTTP redirect (`CheckRedirect`) to `api.github.com`, `github.com`, `release-assets.githubusercontent.com`, and `*.githubusercontent.com`.
2. **Semver & no downgrade**: compares semantic versions; if local `>=` latest, downloads nothing and exits `0`.
3. **Asset selection**: supports `linux`/`darwin`/`windows` × `amd64`/`arm64` (`.zip` on Windows, `.tar.gz` elsewhere). Prefers version-less `sshq_<os>_<arch><ext>` and falls back to `sshq_<version>_<os>_<arch><ext>` for older releases. Requires `checksums.txt` from the same release.
4. **Bounded downloads & checksum verification (`download.go`, `archive.go`)**: enforces size caps (`maxMetadataSize = 4 MiB`, `maxChecksumsSize = 1 MiB`, `maxArchiveSize = 256 MiB`, `maxBinarySize = 128 MiB`). Requires exactly one valid 64-hex SHA-256 entry matching the archive filename and verifies the digest before extracting.
5. **Strict archive extraction**: accepts only a unique regular file named `sshq` (or `sshq.exe` on Windows); rejects missing entries, duplicates, symlinks, and oversized files. Stages into `<os.UserCacheDir()>/sshq/update/<version>/.sshq-staged-*` (`0755`).
6. **Atomic swap & rollback (`replace.go`, `replace_unix.go`, `replace_windows.go`)**: resolves symlinks on `os.Executable()`, writes `.sshq-new-*` in the target directory, syncs, removes any stale `.<name>.old`, and renames `target → .old` then `.new → target` (the target path is briefly absent between the two renames). If the second rename fails, rolls back `.old → target`; if rollback also fails, preserves `.sshq-new-*` and returns `*RollbackError` with all three paths. On Windows, running executables cannot be deleted, so `.old` remains until the next update removes it.
7. **No implicit privilege escalation**: if creating `.sshq-new-*` or renaming `target → .old` fails with `os.ErrPermission`, retains the verified staged binary and returns `*PermissionError` with a manual recovery `Action` (`sudo install ...` on Unix; `Start-Process ... -Verb RunAs` on Windows reusing `powershell.EncodePayload`). Other failures may clean up the staged file. Never invokes `sudo` or UAC automatically.

### Post-Swap Skill Refresh & Cross-Version Parsing

After replacing the binary, `sshq update` executes `<targetPath> --json skill update` (`refreshSkillsWithNewBinary` in `internal/cli/update.go`). Because the child process outputs the **new binary's** envelope contract, keep the parser minimal (`{data, error.hint}`, ignoring unknown fields; `TestRefreshSkillsWithNewBinaryParsesChildEnvelope` checks that a success envelope parses without the old `ok` field), never roll back the binary on skill error, audit this path before any breaking envelope bump (e.g., `sshq/4`), and verify with `sshq skill status` rather than assuming installation failed if cross-version parsing errors.

Exit code note (`internal/cli/update.go`):
- `update --check` exits `0` whether current or an update is available (inspect `data.update_available`), and `2` on fetch/validation error.
- On binary success + skill refresh error (including JSON parse failure), `update` renders a single `updateResult` envelope containing `binary_updated: true` and `skill_error` and exits **`1`** (returns `&sshqexec.ExitError{Code: 2}` without `Passthrough`, which `ProcessExitCode()` maps to `1`).
