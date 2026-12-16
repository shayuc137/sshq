# Design Decisions & Architecture

Why `sshq` is built the way it is, its priority order when trade-offs conflict, and implementation patterns that are explicitly off-limits.

## Goals & Non-Goals

`sshq` is an open-source, cross-platform SSH management CLI designed for AI agents on Linux, macOS, and Windows.

**Goals**:
- Fast, scriptable SSH command execution and connection pooling via a single native Go binary.
- Reliable file upload, download, and server-to-server relay across Linux, OpenWrt/BusyBox, and Windows (PowerShell and `cmd`).
- Cluster execution, TCP probing, host key management, and local/remote SSH tunnels.
- Predictable, agent-friendly output without breaking standard Unix pipe semantics.
- Secure defaults that never fabricate security guarantees or hide data loss behind a "success" status.

**Non-Goals**:
- A general-purpose web ops dashboard or fleet management server.
- A replacement for Ansible, Terraform, or Kubernetes.
- A plugin framework or abstraction showcase.
- Claiming that regex blacklists make executing arbitrary untrusted shell commands safe.
- Hidden telemetry or automatic background self-updates.

## Core Technical Decisions

| Decision | Choice & rationale |
|---|---|
| **Language & packaging** | Single native Go binary (`github.com/shayuc137/sshq`, MIT license) hosting both CLI and user-level daemon. Zero Python/Node.js runtime dependencies. |
| **SSH & SFTP stack** | Pure Go libraries (`golang.org/x/crypto/ssh`, `github.com/pkg/sftp`). Core functionality never shells out to system `ssh`, `scp`, `sftp`, `nc`, `tar`, or local PowerShell. |
| **Platform support** | Linux, macOS, and Windows (`amd64` and `arm64`) are first-class targets. "Works on Linux" is not done; platform differences are isolated behind build tags rather than scattered `runtime.GOOS` checks. |
| **Distribution** | Version-less precompiled release archives via GitHub Releases (`sshq_<os>_<arch>.<ext>` + `checksums.txt`) so `latest/download` URLs stay permanent, complemented by `go install`. |
| **Host inventory** | `~/.ssh/config` is the primary source of truth. Non-sensitive metadata uses `# sshq:key=value` comments; secrets are never stored in SSH config. |
| **Credential storage** | `age`-encrypted `credentials.age` (SSH key recipients with scrypt passphrase fallback) rather than plaintext or trivially reversible obfuscation. |
| **Transfer fallback** | SFTP first; automatic raw SSH channel byte-stream fallback on hosts lacking `sftp-server` (refused when the remote host is detected as Windows + PowerShell/cmd, where SFTP is required). |
| **Dependencies** | Minimal dependency tree (Cobra for CLI, no Viper). Vet maintenance, license, cross-platform behavior, and necessity before adding any dependency; never upgrade production dependencies as a side effect of an unrelated change. |

## Decision Priority Order

When requirements conflict, resolve them in this order:

1. Data integrity and security
2. Correct, non-misleading behavior
3. Consistency across Windows, macOS, and Linux
4. SSH / OpenSSH compatibility
5. Testability and maintainability
6. Agent ergonomics and stable output contracts
7. Performance and resource usage
8. Code brevity or cleverness

## Package Boundaries & Engineering Constraints

`CONTRIBUTING.md` lists the repository directory layout. The load-bearing architectural boundaries across packages are:

- **`cmd/sshq/`** holds entry-point wiring and top-level error/exit-code mapping only — no business logic.
- **`internal/cli/`** is a thin orchestration and Cobra layer; it does not manipulate raw SSH sessions directly.
- **`internal/output/`** is decoupled from SSH data streams; domain packages do not check `--json` flags.
- **`internal/transfer/`** never transfers files by capturing CLI JSON or encoding payloads as base64.
- **`internal/sshclient/` → `internal/hostkey/`** is a strict one-way dependency: `hostkey` performs zero network dialing; all TCP connections enter through `sshclient.DialTCP`.
- **`internal/powershell/`** is the single owner of UTF-16LE `-EncodedCommand` generation across `exec`, `remote`, and `updater`.
- **Concrete types first**: introduce interfaces only when multiple implementations or test doubles genuinely require them.
- **No global mutable state** for connections, config, or output mode; construct fresh state per invocation/test.
- **Explicit lifecycle & errors**: every blocking network/IPC call accepts `context.Context` or an explicit timeout; every goroutine has a bounded exit path; wrap errors for `errors.Is`/`errors.As` rather than branching on error strings; never use `panic` for user input or runtime failures.

## Performance & Resource Principles

Optimize based on measurements, separating local CLI/IPC overhead, SSH handshake time, and remote execution time:
- Focus on connection reuse (`internal/pool`) rather than micro-optimizing string formatting.
- Keep command streaming and file transfers in bounded memory (`32 KiB` transfer chunks, `10 MiB` buffered exec cap).
- Reap idle pooled connections (`30m` TTL) and bound cluster concurrency (default `10`).
- Never trade away host key verification, error propagation, or data integrity for a few milliseconds.
- Require benchmark or profile evidence before adding caches, object pools, or zero-copy complexity.

## Explicitly Prohibited Patterns

Unless reversed by a documented design decision, do **not**:

- Add a Python runtime or wrapper, or shell out to `ssh`/`scp`/`sftp` for core operations.
- Transfer files via base64 inside JSON, or fall back to temporary HTTP servers / `nc`.
- Buffer unbounded command output or whole files in memory before writing.
- Silently truncate output or silently re-execute a remote command after a failure or disconnect.
- Default to `ssh.InsecureIgnoreHostKey` or auto-overwrite changed host keys.
- Concatenate unescaped paths into remote shell commands, or share one quoting function across POSIX, PowerShell, and `cmd`.
- Claim regex blacklists provide a hard security boundary, or let any remote operation bypass the shared policy/audit layer.
- Hardcode test fixture assertions to pass, swallow errors, or drop assertions.
- Add unauthenticated network APIs, bind `0.0.0.0` by default, open wildcard CORS (`*`), or add hidden telemetry, auto-updates, privilege escalation, hidden installs, shell profile edits, or unrequested SSH config rewrites.
- Break public CLI flags, JSON envelope fields, or exit codes without tests and migration notes.

## Open-Source & Attribution Hygiene

- Check license compatibility and attribution obligations before adapting upstream code, preserve required copyright/license/attribution notices, never copy license-incompatible source code or test data, and clearly distinguish design inspiration from copied implementation.
- Never document unimplemented or untested features as shipped in `README*`, user guides, or `skills/sshq/`.
- Never commit real hostnames, public IP addresses, usernames, personal paths, or credentials in code, tests, or docs.
