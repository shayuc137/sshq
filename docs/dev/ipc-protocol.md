# IPC Protocol, Daemon, Pool & Tunnels

Contracts for `internal/ipc`, `internal/pool`, `internal/tunnel`, and daemon handlers in `internal/cli/daemon*.go`.

## Wire Format & Transport

`internal/ipc/ipc.go` frames every message with a 4-byte big-endian `uint32` length prefix followed by a JSON body:

```go
const MaxMessageSize = 10 * 1024 * 1024 // 10 MiB, enforced in Recv

func Send(conn net.Conn, msg any) error
func Recv(conn net.Conn) (json.RawMessage, error)
func Connect() (net.Conn, error)
func IsRunning() bool
func SocketPath() string
func PIDPath() string
```

Transport details:
- The daemon listens on a local Unix domain socket (`"unix"`) on all platforms (`internal/cli/daemon.go`), requesting mode `0600` on the socket and PID file (subject to platform `Chmod` limits; `os.MkdirAll` does not tighten pre-existing directories). It never binds a network port.
- `SocketPath()` resolves to `$HOME/.config/sshq/daemon.sock` (requests `0700` when creating the directory; fallback `/tmp/sshq-daemon.sock` if `os.UserHomeDir()` fails). `PIDPath()` resolves to `$HOME/.config/sshq/daemon.pid`.
  > Note: `SocketPath()` and `remote.NewCache()` currently use `os.UserHomeDir()` + `.config/sshq`, whereas `appconfig`, `credential`, and `audit` use `os.UserConfigDir()` + `sshq`. On macOS and Windows these resolve to different directories.

## Protocol v3 Envelopes & Frames

`internal/ipc/types.go` defines `ProtocolVersion = 3` (and `ProtocolVersionV1 = 1` for deprecation detection):

```go
type Envelope struct {
    Action  string          `json:"action"`
    Version int             `json:"v"`
    Payload json.RawMessage `json:"payload,omitempty"`
}

type Frame struct {
    Type    string          `json:"type"`
    Data    string          `json:"data,omitempty"`    // stdout, stderr, verbose
    Code    any             `json:"code,omitempty"`    // int for exit, string for error
    Hint    string          `json:"hint,omitempty"`    // error
    Action  string          `json:"action,omitempty"`  // error recovery action
    Payload json.RawMessage `json:"payload,omitempty"` // progress, result, cluster
}
```

Helper functions (`internal/ipc/ipc.go`, `internal/ipc/types.go`):

```go
func MakeEnvelope(action string, payload any) (Envelope, error)
func MakeResultFrame(result any) (Frame, error)
func ParseEnvelope(raw json.RawMessage) (Envelope, error)
func DetectV1(raw json.RawMessage) bool
func SendError(conn net.Conn, code, hint, action string) error
func (f Frame) ExitCode() int      // handles int and JSON float64
func (f Frame) ErrorCode() string  // returns string code or ""
```

Keep each action's request data in its own `*Payload` struct inside `Envelope.Payload` instead of adding optional fields to a single monolithic `Request` struct.

### Version Validation & Error Matrix

Checked in `daemonContext.handleConn` and `route` (`internal/cli/daemon.go`):

| Condition | Daemon response |
|---|---|
| v1 request (valid JSON with `protocol_version > 0`, detected by `DetectV1`) | `error` frame (`daemon_error`) telling the caller to upgrade the CLI |
| Invalid outer envelope / empty `action` | `error` frame (`daemon_error`) |
| `env.Version != ipc.ProtocolVersion` | `error` frame (`daemon_error`) instructing a daemon restart |
| Invalid `config.toml` or audit hot-reload error on a sensitive action (`isSensitiveAction`) | `error` frame (`config_unavailable`) — fail-closed |
| Unknown `action` | `error` frame (`invalid_usage`) |
| Malformed action payload (`invalid <action> payload: ...`) | `error` frame (`invalid_usage`) |
| Host alias missing / SSH connect failure | Top-level `error` frame with `output.Code*` (except `cluster-exec`, which reports per-host failures via `cluster` frames) |

### Actions → Payloads & Frames

All 14 actions routed in `daemonContext.route` (`internal/cli/daemon.go`):

| Action | Payload type | Response frames | Notes |
|---|---|---|---|
| `exec` | `ExecPayload` | `verbose`, `stdout`, `stderr`, `exit` (or `error`) | `Timeout` in whole seconds; `0` defaults to `30s` |
| `script` | `ScriptPayload` | `verbose`, `stdout`, `stderr`, `exit` (or `error`) | `Timeout` in whole seconds; `0` defaults to `30s` |
| `transfer` | `TransferPayload` | `verbose`, `stderr`, `progress`, `result` (or `error`) | `Timeout <= 0` means no overall deadline; dial sets `cfg.Timeout = 30s` (probe/SFTP setup has no shared deadline) |
| `relay` | `RelayPayload` | `verbose`, `stderr`, `progress`, `result` (or `error`) | `Timeout <= 0` means no overall deadline; dial sets `cfg.Timeout = 30s` |
| `profile` | `ProfilePayload` | `verbose`, `result` (`ProfileResult`) | Not policy-gated |
| `cluster-exec` | `ClusterExecPayload` | `verbose`, `cluster`, `result` (`ClusterSummary`) | Per-host `Timeout` (`0` defaults to `30s`); default concurrency `10` |
| `tunnel-start` | `TunnelStartPayload` | `verbose`, `result` (`TunnelStartResult`) | Fixed `30s` dial timeout; stops tunnel if audit write fails |
| `tunnel-stop` | `TunnelStopPayload` | `result` (`{"stopped": id}`) | |
| `tunnel-list` | *(nil)* | `result` (`[]tunnel.TunnelInfo`) | |
| `policy-grant` | `PolicyGrantPayload` | `result` (`PolicyGrantResult`) | `TTLSeconds` (`<= 3600`) |
| `policy-revoke` | `PolicyRevokePayload` | `result` (`PolicyRevokeResult`) | |
| `policy-list` | `PolicyListPayload` | `result` (`PolicyListResult`) | Also queried by direct CLI to honor active grants |
| `status` | *(nil)* | Raw `StatusResponse` (not wrapped in `Frame`) | Returns uptime and active pool connections |
| `shutdown` | *(nil)* | *(none)* | Initiates graceful daemon shutdown |

### Frame Types

| Frame `type` | Meaning | Terminal? |
|---|---|---|
| `stdout` | Remote command standard output (`Data`) | No |
| `stderr` | Remote command stderr or transfer info (`Data`) | No |
| `verbose` | Daemon-side `--verbose` diagnostics (`Data`, `daemonVerboseFrame` in `internal/cli/verbose.go`) | No |
| `progress` | Transfer progress (`Payload` = `transfer.ProgressInfo`) | No |
| `cluster` | Per-host event (`Payload` = `ClusterFrame` with inner `type`: `stdout`/`stderr`/`exit`/`error`) | No |
| `exit` | Remote command exit code (`Code` as int) | Yes |
| `result` | Structured action result (`Payload`) | Yes |
| `error` | Operation failure (`Code` as string, `Hint`, `Action`) | Yes |

CLI receive loops stop upon receiving any terminal frame.

### Output Frame Chunking & Stream Integrity

`sendExecResultFrames` (`internal/cli/daemon.go`) and `handleClusterExec` (`internal/cli/daemon_cluster.go`) split `stdout` and `stderr` with `execOutputChunks` (`chunkSize = 1 << 20`, 1 MiB) before sending `stdout`/`stderr` or `cluster` frames:

- **Headroom for JSON expansion**: JSON escaping can expand each byte up to 6 bytes (`\u00xx` for control characters). A single `10 MiB` output string can exceed `ipc.MaxMessageSize` (`10 MiB` encoded frame) and fail `ipc.Recv`; `1 MiB` raw chunks stay well under `MaxMessageSize` even under worst-case escaping plus frame/cluster metadata.
- **UTF-8 rune boundaries**: `execOutputChunks` ranges over the Go `string` so cuts happen only on UTF-8 rune boundaries and multi-byte characters (e.g., CJK) are never split across frames (guarded by `TestExecDaemonLargeOutput`). Clients already concatenate multiple `stdout`/`stderr` frames.
- **Stop on write failure**: If `ipc.Send` fails mid-stream in `sendExecResultFrames` or `sendClusterFrame`, transmission stops immediately (`sendClusterFrame` also closes `conn`) so a later `exit` or `result` frame never certifies a partial stream (guarded by `TestExecDaemonWriteFailure`).
- **Cluster trailing-newline parity**: `handleClusterExec` sends raw normalized output chunks without pre-trimming; `recvClusterFrames` trims at most one trailing newline after reassembly, matching direct `cluster exec` (guarded by `TestExecDaemonLargeOutput/cluster`).

## Daemon Architecture

Runtime state lives in `daemonContext` (`internal/cli/daemon.go`), which holds the SSH config snapshot, `credential.Store`, `appconfig.Config`, `policy.Checker`, `policy.GrantManager`, `audit.Logger`, `*pool.Pool`, `*remote.Cache`, and `*tunnel.Registry`.

Handlers are split by domain across `internal/cli/`:

| File | Responsibility |
|---|---|
| `daemon.go` | `daemon start/stop/status`, `runDaemon`, `handleConn`, `route`, config/audit reload, `handleExec`, `handleStatus`, `shutdown` |
| `daemon_handlers.go` | Shared helpers (`resolveHost`, `getClientWithStatus`, `getProfile`), `handleScript`, `handleTransfer`, `handleRelay`, `handleProfile` |
| `daemon_cluster.go` | `handleClusterExec`, `sendClusterFrame`, `sendAuditLocked` |
| `daemon_tunnel.go` | `handleTunnelStart`, `handleTunnelStop`, `handleTunnelList` |
| `daemon_policy.go` | Daemon policy checks (`checkDaemon*`), `handlePolicyGrant`, `handlePolicyRevoke`, `handlePolicyList` |
| `daemon_audit.go` | Audit helpers (`sendAudit`, `sendAuditError`, summary formatting) |
| `daemon_dispatch.go` | Shared CLI→daemon `daemonDispatch` helper |

Shared handler helpers (`internal/cli/daemon_handlers.go`):

```go
func (dc *daemonContext) resolveHost(conn net.Conn, alias string, auditErr auditErrFn) (*sshclient.ConnConfig, bool)
func (dc *daemonContext) getClientWithStatus(ctx context.Context, conn net.Conn, alias string, cfg *sshclient.ConnConfig, auditErr auditErrFn) (*sshclient.Client, bool, bool)
func (dc *daemonContext) getProfile(ctx context.Context, client *sshclient.Client, hostName, port string) *remote.Profile
```

Sensitive actions (`isSensitiveAction`: `exec`, `script`, `transfer`, `relay`, `cluster-exec`, `tunnel-start`, `tunnel-stop`) fail closed if `reloadAppConfig()` returns an error (`config_unavailable`, including audit hot-reload failures) or if subsequent audit recording fails when auditing is enabled (`audit_write_failed`; see [security.md](security.md#audit-logging-internalaudit)).

### State Freshness: No Stale In-Memory Snapshots (2026-07-11)

**Past failure**: Snapshotting `~/.ssh/config` at daemon startup left `sshq config add/set` edits invisible until daemon restart.

**Established pattern**: Before adding long-lived state to `daemonContext`, check whether it can be cheaply reloaded from disk on demand:
1. **`reloadSSHConfig`** (`internal/cli/daemon.go`): called on every routed request (`route()` — unit tests invoke the helper directly, so keep the call wired into `route()`). Stats the daemon's **startup** SSH config path (`ModTime` and `Size` under `storeMu`); reloads and swaps the immutable `*config.Store` only when changed (keeping the previous snapshot on read/parse failure). Records the pre-load stat so a concurrent write during load is observed on the next request.
   > **Trap**: IPC payloads do not carry the CLI's `--config` flag. If the caller passes `--config` pointing to a different file where the same alias resolves to another host, the daemon still resolves against its startup config unless `--no-daemon` is used.
2. **`reloadAppConfig`** (`internal/cli/daemon.go`): called on every routed request via `appconfig.ReloadIfChanged()`, refreshing `dc.checker` and reconciling `dc.auditLog` (`reconcileAudit`).
3. **`remote.Cache`**: reloads on mtime+size change before reads/writes to merge sequential cross-process updates (guarded by `TestCacheGetReloadsAfterAnotherInstancePut`, `TestCacheInterleavedPutsPreserveBothEntries`, and `TestCachePutDoesNotReviveInvalidatedEntry`); see [remote-execution.md](remote-execution.md#profile-cache-freshness--cross-process-coherence) for concurrency limits and edge cases.

### Cluster Handler Gotchas

1. **Do not call `resolveHost` or `getClientWithStatus` from `handleClusterExec`**: both send a terminal top-level `error` frame via `ipc.SendError`, which aborts the entire cluster stream. Instead, snapshot the store once, call `store.Get` / `dc.pool.GetWithStatus` per host, and emit per-host `ClusterFrame{Alias, Type: "error", Hint}` so other hosts continue.
2. **Serialize all socket writes with one mutex**: worker goroutines share `conn`. Protect `sendClusterFrame`, `sendDaemonVerboseLocked`, `sendAuditLocked`, and the final `result` frame with the same `sync.Mutex`.

## CLI Daemon Dispatch & Fallback

`exec`, `cp`, `cluster exec`, and `tunnel start` dispatch to the daemon through `daemonDispatch` (`internal/cli/daemon_dispatch.go`) when `ipc.IsRunning()` (with `!noDaemon` on `exec`, `cp`, and `cluster exec`; `tunnel start` has no `--no-daemon` flag):

```go
func daemonDispatch(envelope ipc.Envelope, recvFn daemonRecvFunc, fallback daemonFallbackFunc) error {
    conn, err := ipc.Connect()
    if err != nil {
        return fallback("daemon unreachable")
    }
    defer conn.Close()

    if err := ipc.Send(conn, envelope); err != nil {
        return fallback("daemon send failed")
    }

    return recvFn(conn)
}
```

(`probe --refresh-profile` manages its own IPC request, logging via `w.Info` and returning `nil` on connect/send error; `policy` and `daemon` subcommands connect directly.)

Invariants:
- Fallback to direct execution is allowed **only** when `ipc.Connect()` or `ipc.Send()` fails (before the daemon receives the request). Once inside `recvFn`, a lost IPC connection must return `result_indeterminate` — never re-execute directly, and on `exec`/`script`/`cluster-exec` never advise blind retry (guarded by `TestRecvExecFramesConnectionLostAfterCommandSentIsIndeterminate` and `TestExecClusterIPCDisconnect`).
- When `daemonDispatch` triggers `fallback`, callers emit a notice via `w.Info(...)`. When the daemon is not running (`!ipc.IsRunning()`), CLI commands go directly without printing a fallback warning.
- `--no-daemon` bypasses daemon dispatch for the remote operation itself (note that direct-path policy checks still query `policy-list` over IPC when `ipc.IsRunning()` to honor active temporary grants); always keep the direct path working.
- Because commands fall back silently when no daemon is running, any test verifying daemon behavior must collect proof of daemon presence (see [testing.md](testing.md#2-verify-daemon-presence-in-manual-and-integration-tests-2026-07-11)).

## Connection Pool (`internal/pool`)

The pool reuses SSH transports (`*sshclient.Client`) across operations; each command opens a fresh SSH session/channel and never reuses a closed session.

- **Pool key** (`pool.Key(cfg)` in `internal/pool/pool.go`): combines `Host`, `Port`, `User`, `IdentityFile`, plus `:password-sha256=<hex>` when `Password != ""` and `:proxy=<ProxyJump>` when `ProxyJump != ""`. (`Alias`, `Timeout`, and `ProxyConfig` are excluded.)
- **Health checks**: on-demand inside `GetWithStatus`, sending `keepalive@openssh.com` with `wantReply=true` (no background keepalive ticker). Unhealthy entries are evicted and re-dialed once.
- **Idle expiration**: daemon initializes `pool.New(30 * time.Minute)` (`defaultIdleTimeout`) and runs `Reap()` every `60s` (`reapInterval`). There is no hard cap on distinct pool keys.
- **Locking discipline**: `p.mu` protects only the map and metadata updates — **never hold `p.mu` during `HealthFunc`, `DialFunc`, or `Close()`**. On concurrent cache misses for the same key, both goroutines dial off-lock; the second checks the map under lock, reuses the winner's client, and closes its redundant client off-lock.
- **Lifecycle ownership**: the pool owns stored `*sshclient.Client` values (whose `Close()` cascade-closes any ProxyJump chain; see [connections.md](connections.md#single-tcp-dial-entry-point-dialtcp)). Daemon handlers must not close pooled clients.

## Tunnel Registry & Forwarding (`internal/tunnel`)

`internal/tunnel/tunnel.go` implements local (`-L`, `StartLocal`) and remote (`-R`, `StartRemote`) TCP forwarding. Dynamic SOCKS forwarding (`-D`) is not implemented.

`tunnel.Registry` tracks active daemon tunnels:

```go
func NewRegistry() *Registry
func (r *Registry) Add(t *Tunnel)        // assigns sequential ID "tun-N"
func (r *Registry) Remove(id string) (*Tunnel, bool)
func (r *Registry) Get(id string) (*Tunnel, bool)
func (r *Registry) List() []TunnelInfo
func (r *Registry) Stop(id string) error // removes, cancels ctx, closes listener
func (r *Registry) StopAll()             // snapshots IDs and stops each
```

Accept-loop backoff (`acceptLoop` in `internal/tunnel/tunnel.go`):
- Retries transient `ln.Accept()` errors with exponential backoff (`100ms` base, `5s` cap, `±25%` jitter, `10` consecutive failures max; resets on any successful accept). Exits cleanly without retry on context cancellation or `net.ErrClosed`.
- Note: `acceptLoop` does not re-dial the SSH client or re-bind a dead listener; reaching `maxFails` cancels the tunnel context and exits the loop.
- Bidirectional TCP forwarding uses half-close (`CloseWrite`) when the underlying connection is `*net.TCPConn`.

### Daemon Shutdown Order (`internal/cli/daemon.go`)

On `shutdown` (or signal), the daemon stops in strict order:
1. Close listener via `stopCh`
2. `dc.tunnels.StopAll()` (before tearing down SSH transports)
3. `dc.pool.CloseAll()`
4. Deferred cleanup: close `auditLog` → remove socket file → remove PID file

## Adding a New Daemon Action Checklist

1. Define `<Action>Payload` (and result struct if needed) in `internal/ipc/types.go`.
2. Implement `(dc *daemonContext) handle<Action>(conn, raw)` in the matching `internal/cli/daemon_*.go` file; reuse `resolveHost` / `getClientWithStatus` / `getProfile` unless per-item isolation requires custom error framing (like `cluster-exec`).
3. Register the action in `daemonContext.route()` (`internal/cli/daemon.go`), and add it to `isSensitiveAction()` plus policy/audit checks if it performs remote operations.
4. Wire CLI dispatch through `daemonDispatch` while preserving `--no-daemon` and direct fallback.
5. Add unit tests covering envelope/payload round-trip, missing `action`, `DetectV1` (including invalid JSON), `MakeEnvelope` with `nil` payload, `MakeResultFrame` decoding, `--no-daemon` bypass, dispatch fallback on connect/send failure, and error code parity with the direct path.
6. Update the action and frame tables in this document.
