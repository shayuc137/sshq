# Changelog

## Unreleased

### Lost or oversized results are no longer reported as exit code 1

`sshq exec`, `--script-file` and `cluster exec` now report a remote exit code only when the remote sent one and the output is complete. Otherwise they return `error.code: "result_indeterminate"` (process exit `2`), or `exit_code: null` with an `error` for that host in `cluster exec`.

- **Connection lost mid-command, or no exit status**: used to be exit code `1` with partial output. The error now gives only the number of bytes received. Commands that take the connection down with them, such as `reboot`, may hit this.
- **Output over 10 MiB per stream**: used to be silently cut, reported as exit code `1`, or stuck until the timeout. The command now runs to completion within `--timeout`, and the error gives its real exit code. Redirect large output to a remote file and fetch it with `sshq cp`. If the timeout hits after the limit, the error says so instead of only suggesting a longer timeout.
- **Commands the server refuses to start**: used to be exit code `1`. The error now says the command did not start.
- **Large or escape-heavy output through the daemon**: output within the limit no longer fails with `daemon connection lost`.
- **Scripts that exit before they are fully sent**: now keep their real exit code.
- **Lost daemon replies**: the suggested action is now to check remote state. It used to say `retry or use --no-daemon`, which could run the command twice.

**After upgrading, restart a running daemon** (`sshq daemon stop`, then `sshq daemon start`). An old daemon keeps the old behaviour.

SSH devices that never send an exit status, such as some network equipment, now get `result_indeterminate` for every command. Please open an issue if you need them supported.

## v0.5.0 (2026-10-23)

### BREAKING: `cp -r` destination follows cp/scp

`cp -r ./keepwarm host:mods/` used to pour the contents of `keepwarm` straight into `mods/`, whatever `mods` was. It now behaves like `cp -r` and `scp -r`:

- If the destination ends in `/` or is an existing directory, the source lands inside it. The example above now creates `mods/keepwarm/`.
- If the destination does not exist, it is created and becomes the copy: `host:mods/kw` gives `mods/kw/`.
- A source ending in `/.` copies only its contents. Write `./keepwarm/.` to get the old behavior back.
- An existing destination that is not a directory is an error. A source ending in `..` is rejected before connecting, because the copy would land outside the destination you named.

One deliberate departure from GNU cp: a destination written as `dst/` always means "inside `dst`". If `dst` is missing on the remote side, the copy fails unless you pass `--mkdirs`. That keeps the `dst/` form safe to retry, since a second run produces the same tree. `cp -r src newname` does not have that property: the second run nests a copy at `newname/src`.

Upload, download and relay all changed. Downloads were the riskier direction: `sshq cp -r host:/x/dir ./` used to spread the remote files across the current directory.

### cp destination fixes

- Single-file and recursive copies resolve the destination through one shared rule. Before this, the raw engine ignored an existing remote directory unless the path ended in `/`, relay checked for a trailing `/` before converting Windows backslashes, and downloading to a missing `dir/` wrote to a broken path.
- `cp -r` on a regular file copies it as a plain file, as cp and scp do.
- A file no longer replaces a directory of the same name at the destination. SFTP used to delete that directory when it was empty, and the raw engine reported success while the file sat inside it as `<name>.sshq.tmp`. Both now fail with `cannot overwrite a directory with a file`, as cp does.
- A trailing `/` on the source no longer garbles relay paths (`/a/` to `/b` used to write `/bx`) or raw-engine downloads.
- Relay accepts a Windows host as the source. Source files used to be listed with `find`, which Windows does not have; each engine now lists its own side.
- The JSON result has a new `local` field. For downloads it is where the files actually landed, and pretty output shows it as well. For uploads it is the local source.

### SSH authentication

- Key files are tried again when an SSH agent is running. x/crypto/ssh only uses the first public-key auth method it is given, so the agent shadowed `IdentityFile` and the default keys, and a host that accepts only a file key failed to authenticate. The agent, explicit identities and default keys now share one public-key method, password stays the last fallback, and the agent socket is released after each connection attempt.

### Profile cache

- When the profile cache directory cannot be created (for example a read-only `~/.config/sshq`), detected shell profiles now stay cached in memory for the life of the process instead of being dropped on every lookup, and the warning prints once instead of on every save.

### cp daemon path

- `cp` through the daemon no longer hangs forever when the daemon stops responding. The client gives up after 60 seconds without a frame and returns `result_indeterminate` — the transfer may still be running on the daemon side, so the hint does not claim the remote temporary file was cleaned up. An explicit `--timeout` also bounds the client, with a small grace period so the daemon's own, more precise `timeout` report wins the race.
- `cp -v` through the daemon prints the `transfer engine` line once. The client used to repeat the line the daemon had already sent.

## v0.4.1 (2026-08-02)

### Transfer timeout semantics

- `cp` no longer inherits the root 30-second deadline. Transfer time scales with file size, so a fixed wall clock was the wrong unit — it capped uploads at whatever fit in 30 seconds. Pass `--timeout` explicitly to set a ceiling.
- Explicit `cp --timeout` now applies on the daemon path, which previously dropped it: the payload carried no timeout field, so the deadline a caller asked for was silently ignored on the default path.
- cp deadline failures return the `timeout` error code with an actionable hint, in both direct and daemon modes. They previously returned `transfer_failed`, whose advice is to retry — which could only fail the same way.

### exec --raw

- New `--raw` flag for `exec`: mirrors remote stdout/stderr byte-for-byte with no envelope, and the process exit code mirrors the remote exit code verbatim (the one deliberate exception to the tri-state `0/1/2` contract). Mutually exclusive with `--json`/`--pretty`; other commands reject it. Fixes the surprise where `sshq exec web "cat conf" > conf` saved an envelope instead of the file.

### Skill docs

- Generated command references now include the root global flags once per file, including the 30-second `--timeout` default and the exec-only `--raw` constraint.
- Error codes now have one authoritative set, with contract tests keeping the JSON schema and `SKILL.md` table synchronized. The exec/cp flag tables are checked against Cobra, and the cp quick reference now includes `--mkdirs`.
- New `references/windows-encoding.md`: base64 recipes for round-tripping non-ASCII (e.g. Chinese) text with Windows hosts whose sshd chain performs lossy code-page conversion.

### JSON envelope contract

- Every data and error envelope now carries `protocol: "sshq/3"`.
- Execution deadlines now return the machine-readable `timeout` code and advise increasing `--timeout` or running the command in the background.
- Cluster hosts that never produced a remote exit status now return `exit_code: null` instead of the misleading zero value.

## v0.4.0 (2026-07-11)

### BREAKING: envelope schema v3

JSON envelopes and process exit codes are redesigned around one rule: the output explains itself. Anything consuming the v2 envelope must update.

- Success output is `{"data": ...}`; remote command execution adds a top-level `exit_code`. The `ok` and `schema_version` fields are gone — the presence of an `error` object is the failure signal.
- Errors are `{"error": {"code", "hint", "action"}}` with 14 machine-readable codes. `code` tells an agent what to do next; `result_indeterminate` marks operations that may have already executed and must never be blindly retried.
- Process exit codes are tri-state: `0` done with a good answer, `1` done with a bad answer (remote command failed, probe unreachable, doctor found problems, policy check denied), `2` sshq itself failed. Remote exit code passthrough is removed — remote exit 1 was indistinguishable from sshq's own errors; the exact remote code lives in the envelope.
- exec data: `host` is renamed to `alias` (the value always was the alias); the duplicated `exit_code` inside `data` is removed.
- cluster: top-level `exit_code` is removed; read `summary` and per-host `results`.
- `update --check` now exits `0` when an update is available — that is the answer the caller asked for, not a failure. (This reverses the v0.3.1 exit-1 behavior.)
- `trust --all` reports per-host results in `data.results`; list commands render empty results as `[]`, never `null`.

### Daemon freshness

- The daemon hot-reloads `~/.ssh/config` per request, and the shell profile cache is shared between CLI and daemon through the file (write-through with mtime detection): `config add`/`set` and cache changes apply without restarting the daemon.
- Stale shell profiles self-heal: a strong shell-mismatch signal invalidates the cached entry and appends a retry hint. Commands are never re-executed automatically.
- `sshq doctor`'s shell check bypasses the cache and repairs it with what it actually finds.
- New command: `sshq cache clear [alias]`.

### Documentation

- README rewritten in both languages: problem/answer intro, a Trust & privacy section, and sudo-free installation to `~/.local/bin`.
- Every JSON example across the skill package and guides shows the v3 envelope; the skill includes an `error.code` quick-reference table for agents.

### CI

- GitHub Actions bumped to Node 24 native majors (checkout v7, setup-go v6, goreleaser-action v7).

## v0.3.1 (2026-07-10)

### Self-update

- Added `sshq update` to explicitly update the release binary and every installed AI skill.
- Added `sshq update --check` with stable process exits: `0` when current, `1` when an update is available, and `2` on operational failure.
- Release downloads require the matching `checksums.txt` entry and SHA-256 verification before archive extraction or binary replacement.
- Binary replacement uses a same-directory staged file, backup, atomic rename, and rollback; permission failures preserve the verified binary and print an English recovery action.
- GoReleaser now publishes stable asset aliases such as `sshq_linux_amd64.tar.gz` alongside versioned archives.

### Windows reliability

- Fixed Windows profile detection when OpenSSH uses its default `cmd.exe` shell by invoking PowerShell explicitly with a shared UTF-16LE encoded payload.
- Added real Windows updater coverage for replacing a running executable and cleaning the retained `.old` file on the next update.

### Documentation

- README and getting-started installation links now use permanent `releases/latest/download` asset names.
- Skill routing and generated command references document the new update workflow and exit-code contract.

## v0.3.0 (2026-07-10)

### Agent and connection ergonomics

- Added `sshq doctor` for one-command checks of configuration, identity, ProxyJump, TCP, host key, authentication, and remote shell detection.
- Unified probe, trust, and exec connection paths so ProxyJump behavior is consistent.
- Added top-level remote `exit_code` to the schema-v2 JSON envelope while retaining the field inside `data` for compatibility.
- Made shortcut execution share the canonical exec flags and added command-tree documentation contract tests.

### Windows support

- Stabilized PowerShell `--script-file` with UTF-16LE `-EncodedCommand` for small scripts and upload-run cleanup for larger scripts.
- Added PowerShell 7 path detection, `cp --mkdirs`, Windows cluster output encoding fixes, and Windows support recipes.

### Skill maintenance

- Added `sshq skill update` and outdated-skill reminders.
- Added automatic VCS version discovery and a `--version` flag.

## v0.2.0 (2026-07-02)

### Security layer

- **Encrypted credential store**: passwords encrypted with age using SSH public key, stored in OS config directory. `sshq credential set/list/delete`. No command prints stored passwords.
- **Capability policy**: command whitelist/blacklist, local/remote path whitelist, per-host override/append mode, all configured in `config.toml`. `sshq policy validate/check/list/grant/revoke`.
- **Tunnel forward whitelist**: `local_forward_whitelist` / `remote_forward_whitelist` restrict which targets tunnels can reach. Matching supports exact, port wildcard, port range, and host wildcard.
- **Temporary grants**: `sshq policy grant` with TTL, requires controlling terminal (agents cannot self-grant), never overrides blacklists.
- **Audit logging**: JSONL metadata for exec, cp, tunnel, cluster, and policy-blocked operations. SHA-256 hash for script-file. Rotation at configurable max size. `sshq audit` query CLI. Fail-closed when log is unwritable.

### New commands

- `sshq docs --verify <dir>`: detect drift between cobra command tree and generated skill reference docs. Exit 0 when consistent, exit 1 with diff summary.
- `sshq policy check --local-forward/--remote-forward`: test tunnel forward policy decisions.

### CLI improvements

- `sshq skill install` simplified: `--target`/`--scope` replaced with `--codex`/`--project` boolean flags.
- Connecting status moved to verbose output — stderr is silent by default for direct connections.

### Documentation

- README rewritten with problem-driven intro, TTY before/after demo, security model section, and platform-specific install instructions (no Go required).
- All 8 bilingual guides updated with policy/audit coverage.
- SKILL.md restructured: environment checks, safety confirmations, expanded routing table, JSON-first error handling.
- Reference generator enhanced with output fields, exit behavior, agent handling notes, and security annotations per command group.
- Bilingual (English + Chinese) guides fixed: broken links, stale titles, over-backticked terms.

## v0.1.0 (2026-06-28)

Initial release.

- exec with TTY auto-detect (pipe → JSON, terminal → pretty), stdout purity guarantee
- cp with SFTP + raw byte stream fallback, server-to-server relay
- daemon connection pool with graceful degradation
- cross-shell detection (bash/ash/powershell/cmd) and automatic command wrapping
- cluster concurrent execution with tag/env/hosts filtering
- local/remote SSH tunnels with exponential backoff reconnect
- ProxyJump multi-hop chain support
- config CRUD with lossless SSH config preservation
- sshq metadata (tags, env, description) as namespaced comments
- `sshq skill install` for Claude Code and Codex
- `sshq docs --skill` auto-generates scenario-grouped reference docs
- goreleaser + GitHub Actions for Linux/macOS/Windows amd64+arm64 releases
