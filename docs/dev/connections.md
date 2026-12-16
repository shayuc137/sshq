# Connections, Auth, Host Keys & SSH Config

Contracts for `internal/sshclient`, `internal/hostkey`, `internal/config`, and `internal/probe`.

## Single TCP Dial Entry Point (`DialTCP`)

Every command that accepts an SSH alias (`exec`, `cp`, `probe`, `trust`, `doctor`, `cluster`, `tunnel`) must establish TCP connectivity through `sshclient.DialTCP` (`internal/sshclient/sshclient.go`):

```go
func DialTCP(ctx context.Context, cfg ConnConfig) (net.Conn, io.Closer, error)
func Dial(ctx context.Context, cfg ConnConfig) (*Client, error)
```

- **Direct and ProxyJump share one entry point**: `DialTCP` dials directly when `cfg.ProxyJump == ""`, or recursively calls `Dial(ctx, proxyCfg)` and `proxyClient.DialContext(ctx, "tcp", targetAddr)` when `ProxyJump` is set.
- **Cascading closer contract**: `DialTCP` returns an idempotent `dialCloser` (`sync.Once`) that closes both the returned `net.Conn` and every upstream jump-host `*Client`. Callers must always `defer closer.Close()`.
- **`*sshclient.Client` lifecycle**: `Dial` calls `DialTCP` + SSH handshake, closing `closer` on handshake failure and storing it in `Client.proxy` on success. `(*Client).Close()` closes the target `*ssh.Client` and cascade-closes the entire ProxyJump chain.
- **Consumers**:
  - `internal/probe`: zero `net.Dial*` calls; CLI injects `sshclient.DialTCP` into `probe.Target.Dialer` (`internal/cli/probe.go`).
  - `trust` and `doctor`: dial via `sshclient.DialTCP` and pass the connection to `hostkey.FetchConn(conn, addr, timeout)` (`internal/cli/trust.go`, `internal/cli/doctor_checks.go`).
  - **One-way dependency**: `sshclient → hostkey` is irreversible. `internal/hostkey` must have zero dialing capability — never reintroduce a `hostkey.Fetch(addr)` helper.
- **No bare `net.Dial*` to SSH targets**: bypassing `DialTCP` breaks ProxyJump parity across commands (see [agent-ergonomics.md](agent-ergonomics.md#r1-every-command-accepting-an-alias-shares-one-connection-resolution-path)).

### ProxyJump Chain Assembly

Build `ConnConfig` through `hostToConnConfigWithCredentials` (`internal/cli/context.go`) — raw `ProxyJump` strings lack `IdentityFile` and `DialTCP` checks `cfg.ProxyJump != ""` before consulting `cfg.ProxyConfig` (`TestProbeTargetForHostPaths/via_proxy` and `TestTrustHostUsesDirectAndProxyPaths/target` check that both fields are set, without dialing; `resolveProxyChainGuardedWithCredentials` stops expansion on cycles or missing aliases while `doctor` explicitly rejects unresolved hops):

```go
cfg, err := hostToConnConfigWithCredentials(host, store, creds)
```

### SSH Channel Deadline Gotcha (2026-07-10)

**Symptom**: Calling `conn.SetDeadline` on a connection returned by `DialTCP` through a ProxyJump fails with `ssh: tcpChan: deadline not supported`, while direct TCP connections succeed.

**Cause**: `proxyClient.DialContext` returns a `net.Conn` backed by `golang.org/x/crypto/ssh`'s `tcpChan`, which intentionally rejects deadlines.

**Rule**: Any code path that may receive a tunneled `net.Conn` must enforce timeouts using `time.AfterFunc(timeout, func() { conn.Close() })` with `defer guard.Stop()` (as in `hostkey.FetchConn`), never `SetDeadline`. (Note: `sshclient.handshake` still calls `conn.SetDeadline` ignoring errors, so tunneled handshakes are not currently bounded by it.)

**Testing blind spot**: `net.Pipe` supports `SetDeadline`, so unit tests will not catch this bug. Verify tunneled timeout paths against a real ProxyJump host (see [testing.md](testing.md#4-in-memory-doubles-hide-transport-and-os-limits)).

## Public Key Authentication Merging

Because `golang.org/x/crypto/ssh` tries each auth method name (`"publickey"`) only once, `authMethods` (`internal/sshclient/sshclient.go`) merges all signers — `SSH_AUTH_SOCK` agent signers (`agentSigners`, timeout `cfg.Timeout` or `10s`), explicit `cfg.IdentityFile` (`keySigner`), and default keys `~/.ssh/id_ed25519` / `~/.ssh/id_rsa` (deduplicated against `IdentityFile` by literal path string) — into a single `ssh.PublicKeys(signers...)` method, appending `ssh.Password` separately and releasing the agent socket via `defer cleanup()` on every path. Agent signers use that socket during the handshake, so it must stay open until the handshake ends. An empty, missing, broken or stalled agent must not prevent file keys from being tried (guarded by `TestAuthMethodsPublicKeyFallback/wrong-agent-key` and `internal/sshclient/auth_test.go`).

## Error Categorization

Connect-phase transport, auth, and host-key errors in `sshclient.DialTCP` and `handshake` must be wrapped through `categorizeError` into `*sshclient.ConnError` with `ConnErrorKind` (`ErrNetwork`, `ErrAuth`, `ErrHostKeyMismatch`, `ErrHostKeyUnknown`, `ErrGeneric`). `connErrorToOutput` (`internal/cli/context.go`) maps these directly to `output.Code*` (see [cli-conventions.md](cli-conventions.md#error-classification--error-codes)).

## Host Key Verification (`internal/hostkey`)

- **Strict by default**: `sshclient.hostKeyCallback` enforces `known_hosts` verification and fails closed if `known_hosts` is missing. Never default to `ssh.InsecureIgnoreHostKey`.
- **Path resolution**: `hostkey.Path()` honors `SSHQ_KNOWN_HOSTS` (`KnownHostsPathEnv`, expanding `~`), defaulting to `~/.ssh/known_hosts`.
- **Explicit trust changes**: Unknown keys (`Status` `Unknown`) require explicit `sshq trust <alias>`; changed keys (`Mismatch`) are high-priority errors that require out-of-band verification and `sshq trust <alias> --replace`, never silent overwrite.
- **`FetchConn` & `Remove`**: `hostkey.FetchConn` captures the remote public key over an existing `net.Conn` using the `time.AfterFunc` guard. `hostkey.Add` writes `0600` (`0700` dir). `hostkey.Remove` matches non-hashed lines (skips `|`-prefixed hashed entries).

## No Silent Retries

Remote commands can mutate state and are not idempotent by default. Hard rules:

- **Never automatically re-execute a remote command** after it may have been sent to the remote host, and never retry on a non-zero remote exit code.
- **Connection replacement is only allowed before submission**:
  - `pool.Pool.GetWithStatus` evicts an unhealthy cached transport (`keepalive@openssh.com` failure) and dials fresh once before any session starts.
  - `daemonDispatch` falls back to direct execution only if `ipc.Connect()` or `ipc.Send()` fails before the daemon receives the request.
- Once a command is in flight, a lost connection or daemon disconnect must return `result_indeterminate` (never silently re-run).
- Suspected stale shell profiles (`remote.SuspectStaleProfile`) invalidate the cache and print a stderr hint instead of auto-retrying the command.

## OpenSSH Config & Metadata (`internal/config`)

`~/.ssh/config` is the primary host inventory (`LoadDefault`: `--config` flag → `SSHQ_CONFIG` env → `~/.ssh/config` for CLI and daemon startup; daemon requests resolve against the daemon's startup file).

### Read Model vs Edit Model

- **Resolved read model** (`internal/config/config.go`): parsed via `github.com/kevinburke/ssh_config` (`ssh_config.Decode`). `extractHosts` enumerates explicit non-wildcard `Host` aliases declared in the **main** config file (`*`/`?` skipped; hosts declared only inside `Include`d files are not enumerated), while `ssh_config` resolves `HostName`, `User`, `Port` (default `"22"`), `IdentityFile`, and `ProxyJump` across `Include`d files in OpenSSH first-match-wins order (never assume "last directive wins"), defaulting `HostName` to the alias. Tests may cross-check compatibility with `ssh -G` where OpenSSH is installed, but runtime parsing must not depend on `ssh`.
- **Line-level editing** (`internal/config/writer.go`): `Add`, `Set`, and `Remove` edit the raw file bytes directly (`buildHostBlock`, `removeHostBlock`, `setSSHValue`, `setMetadataValue`) rather than re-serializing from the AST, preserving unrelated hosts and unknown directives. Editing is **not** fully lossless: `Remove` drops adjacent comment/blank lines above the host, and `Set` can scan across blank lines when locating metadata even though `parseMetadataBlocks` stops at blank lines. Every mutation re-validates via `ssh_config.DecodeBytes(raw)` so a parse failure never overwrites the file.
- **Atomic `Save()`** (`internal/config/writer.go`): attempts a best-effort backup copy to `<path>.bak` (`0600`), writes `.sshq-config-*.tmp` in the same directory, calls `tmp.Sync()`, requests `0600`, and atomically renames over the target (subject to platform rename/chmod semantics).

### `# sshq:` Metadata & Filtering

- `parseMetadataBlocks` (`internal/config/metadata.go`) reads contiguous `#` comment lines immediately above a single-alias, non-wildcard `Host <alias>` block (a blank line breaks attachment).
- Primary syntax is `# sshq:key=value`; legacy `# key: value` is read as fallback.
- **No secrets in SSH config**: the `password` metadata key is explicitly stripped on read (`metadata.go`). Store passwords in `credentials.age` (see [security.md](security.md#credential-store-internalcredential)).
- `env` is canonicalized to `environment` on read and rewritten to `# sshq:environment=` on `Set`. Empty value in `Set` deletes the metadata line.
- `Store.Filter(config.Filter{Tag, Env, All})` (`internal/config/filter.go`): when `All: true`, returns all hosts immediately regardless of `Tag`/`Env`; otherwise `Tag` matches comma-separated items in `Metadata["tags"]`, `Env` matches `Metadata["environment"]`, and specifying both applies AND semantics. `Store.Search` searches alias, hostname, and `Metadata["description"]`.
