# File Transfer (`internal/transfer` & `cp`)

Contracts for `internal/transfer` and `internal/cli/cp.go`.

## Core Invariants

- **Data streams are strictly separated from CLI text/JSON output**: never load a whole file into memory, never embed file contents in JSON, never use base64 as a transfer mechanism, and never open ad-hoc HTTP servers or `nc` listeners as fallback.
- **Bounded streaming**: `copyWithProgress` (`internal/transfer/sftp.go`, shared by `sftp.go`, `raw.go`, and `relay.go`) streams in fixed `32 KiB` (`chunkSize`) buffers.
- **Progress isolation**: `ProgressTracker` (`internal/transfer/progress.go`) emits updates on `stderr` (or daemon `progress` frames), throttled to every `>= 10%` or `>= 5s` plus a deduplicated `100%` `Finish()` call.
- **Context cancellation & temp cleanup**: partial uploads/downloads write to `<target>.sshq.tmp` and attempt best-effort cleanup of the temp file on error or cancellation. Note that existing regular target files are overwritten on commit, and recursive `-r` / relay transfers commit file-by-file without rolling back already-completed files on mid-transfer failure.

## Engines, SFTP Fallback & Recursive Strategy

`transfer.NewEngine(sshClient, profile, opts)` (`internal/transfer/engine.go`) selects the transfer engine:

1. **SFTP (primary)**: attempts `sftp.NewClient(sshClient.Client)`.
2. **Raw SSH stream fallback**: engine selection evaluates fallback once during `NewEngine` when `sftp.NewClient` returns an error (never mid-file after partial writes, preventing spliced or corrupted data):
   - When the remote profile is detected as Windows + PowerShell/cmd (`isWindows(profile) && profile.NeedsStdinInjection()`), fallback is **refused** with an explicit error requiring `sftp-server`.
   - On POSIX/OpenWrt/BusyBox hosts (or unknown profiles), emits `"sftp unavailable, using raw stream"` via the info callback and uses `newRawEngine` (streams file bytes over SSH session stdin/stdout).
3. **Recursive transfers (`-r`)**: implemented **file-by-file** (no `tar` streaming).
   - Uploads walk local files (`filepath.Walk`), create directories (`MkdirAll` / `mkdir -p`), and call per-file `uploadFile`.
   - Downloads walk SFTP (`e.client.Walk`, creating empty directories) or list raw files (`find '<dir>' -type f` via `ListFiles`) and call per-file `downloadFile`.
4. **Server-to-server relay** (`internal/transfer/relay.go`): local process streams between `src.OpenRead` and `dst.OpenWrite` via `copyWithProgress` with bounded memory — no complete file lands on local disk. Recursive relays (`RunRelayRecursive`) enumerate `src.ListFiles` and call `relayFile` per file.

Note: `internal/transfer` does not currently implement end-to-end transfer checksum verification.

## Destination Resolution (2026-10-22)

All destination-path rules — single file and `-r`, upload, download, and relay, SFTP and raw — must flow through the single source of truth in `internal/transfer/dest.go`:

```go
func resolveTarget(dst, name string, trailingSep bool, kind PathKind, recursive bool,
    join func(...string) string) (string, error)
func copyName(base string) (string, error)   // "" = contents mode; ".." -> ErrParentSource
func relUnder(root, p string) (string, bool) // relative path under root; never slice p[len(root):]
func ValidateRecursiveSource(p string) error // called by CLI before dialing
func resolveLocalTarget(dst, name string, recursive bool) (string, error)
func normalizeRemotePath(p string, windows bool) string
```

`Engine` (`internal/transfer/engine.go`) exposes `Stat`, `ResolveDestination`, `PrepareRecursiveDestination`, and `ListFiles` so relay and single/recursive paths compose the same rules.

### Resolution Table

Let `name` be the source path's final element (ignoring trailing separators):

| Case | Resolved landing path |
|---|---|
| `dst` ends with a separator, or `dst` is an existing directory | `dst/name` |
| `dst` does not exist (and has no trailing separator) | `dst` (created as the copy itself) |
| `name` is `.` or source is a root (`src/.`, `/`, `C:/`, UNC share root) | Contents mode: `dst` itself |
| Recursive transfer and `dst` is an existing non-directory | `DestinationNotDirError` → `transfer_failed` |
| `name` is `..` (`..`, `../`, `foo/..`, `..\`) | `ErrParentSource` → `invalid_usage` (CLI rejects before dialing on `-r`; single-file paths use basename) |

Key contracts:
- **Intentional divergence from Unix `cp`**: trailing-slash `dst/` resolves to `dst/name` even when missing (guarded by `TestResolveTarget`; remote missing parent requires `--mkdirs`, local creates parents automatically), keeping retries idempotent:
  - `sshq cp -r ./app web-1:/srv/` → `/srv/app/` on every run.
  - `sshq cp -r ./app web-1:/srv/app2` (when `/srv/app2` does not exist) → `/srv/app2/` on the first run, then `/srv/app2/app/` on a second run (same as Unix `cp`). Docs therefore recommend the trailing-slash form (`dst/`).
- **Single-file source with `-r`**: behaves identically to omitting `-r`.
- **Path-containment rule**: for valid names validated through `copyName`, `resolveTarget` produces only `dst` or `dst/name` and must never escape `dst` syntactically so path-string policy checks stay aligned with resolved targets (subject to remote symlink limits in [security.md](security.md#rule-kinds--evaluation)).
- **Resolve once at the root & compute relative paths via `relUnder`**: recursive loops call exact-path `uploadFile` / `downloadFile` / `relayFile` internally; never slice `p[len(root):]`, which breaks on trailing `/` and BusyBox `//` (guarded by `TestRelUnder`).
- **Windows remote paths**: normalize backslashes via `normalizeRemotePath(p, windows)` before testing for a trailing separator.
- **Result reporting**: `Result.Remote` and `Result.Local` (`omitempty`) record the landing paths (`Local` is populated on both uploads and downloads; Pretty downloads display `Local`). Note: `contract_test.go`'s hand-crafted `cp` golden omits `Local`, so it does not exercise `Local` serialization against `schemas/envelope-v3.schema.json`.
- **Self-check invariant**: `rg -n 'HasSuffix\(.*"/"\)' internal/transfer` must match **only** `hasRemoteTrailingSeparator` in `internal/transfer/dest.go`.

### Error Matrix

| Condition | Sentinel / Error | CLI `error.code` & action |
|---|---|---|
| Recursive source (`-r`) ends in `..` | `ErrParentSource` | `invalid_usage`; suggest directory name or `<dir>/.` |
| Remote parent missing without `--mkdirs` | `*RemoteParentMissingError` | `transfer_failed`; suggests `sshq cp --mkdirs ...` (note: `--mkdirs` cannot fix a parent that already exists as a non-directory) |
| Non-dir target (recursive, or single file with trailing `/`) | `*DestinationNotDirError` | `transfer_failed`; empty `action` (caller decides whether to remove or rename) |
| Exact file target is an existing directory | `ErrDestinationIsDir` | `transfer_failed` |
| Recursive source missing | wrapped `os.ErrNotExist` | `transfer_failed` |

## Atomic Commit & Directory Overwrite Guard (2026-10-22)

Both engines write `<dst>.sshq.tmp` and rename on commit, and must reject an existing directory target before replacing it:
- **SFTP (`atomicRename` in `internal/transfer/sftp.go`)**: tries `PosixRename` first; on fallback, return `ErrDestinationIsDir` when `Stat` identifies a directory, before `Remove(dst)` + `Rename(src, dst)`, because `Remove` can delete an empty directory (guarded by `TestSFTPRecursiveDoesNotResolveEachFile/upload_onto_empty_directory`; note the two-step fallback can replace existing regular files and fail between `Remove` and `Rename`).
- **Raw (`remoteRename` in `internal/transfer/raw.go`)**: raw `mv -f tmp dst` moves the temp file *inside* an existing directory and exits `0`, and SFTP unit tests do not cover this path. Always guard with `if [ -d '%[2]s' ]; then exit 3; fi; mv -f '%[1]s' '%[2]s'` and map exit `3` (`rawDestIsDirExit`) to `ErrDestinationIsDir`.

## Timeout and Hang Protection

`cp` does **not** inherit root's `30s` `--timeout` default (`internal/cli/cp.go` checks `cmd.Flags().Changed("timeout")`). A fixed wall-clock default caps transferable file size regardless of link health; dial/connect steps still apply a `30s` connect timeout (`cfg.Timeout = 30 * time.Second`).

### Daemon Path: Client Silence Deadline (Since `cc3130c`)

`recvTransferFrames` (`internal/cli/cp.go`) sets a per-frame `SetReadDeadline` on the IPC Unix socket before each `ipc.Recv` using `frameStallTimeout = 60 * time.Second` (reset on every received frame, clamped to `timeout + daemonDeadlineGrace (5s)` when a positive `--timeout` is set, so the daemon's more accurate timeout frame arrives first; per-frame reset and quiet-timeout behavior are tested by `TestRecvTransferFramesKeepsWaitingWhileFramesArrive` and `TestRecvTransferFramesGivesUpWhenDaemonGoesQuiet`). This lets long healthy transfers succeed while bounding stalled ones (note a slow pre-first-frame setup exceeding `60s` can also trigger it), and returns `result_indeterminate` rather than `timeout` because daemon-side transfer and temp-file cleanup are no longer guaranteed once the CLI stops reading.

### Direct Path: Known Limitation on Hung SFTP/SSH Reads (2026-08-02)

On the direct (`--no-daemon`, or when no daemon is running) path, a frozen remote `sftp-server` or wedged SSH channel can still hang indefinitely — even with `--timeout`:

1. `copyWithProgress` checks `ctx.Err()` at the top of the `32 KiB` chunk loop, while blocking occurs inside `src.Read(buf)`. Because SSH channels do not support read deadlines, `src.Read` never returns on its own, so `--timeout` can only interrupt transfers that are still making progress.
2. Closing `*sftp.File` waits for a reply from the frozen server (deadlocking a synchronous watchdog), and closing `*sftp.Client` does not unblock an already-blocked `Read`.
3. Only closing the underlying SSH connection unblocks `Read`; in a shared daemon pool that would disrupt concurrent operations on the same host, so no transport-level eviction watchdog is implemented yet.

**Testing blind spot**: In-memory stalled readers unblock immediately on `Close()`, which does **not** hold for real `pkg/sftp`. Any future hang-protection mechanism must be verified against a real frozen `sftp-server` (see [testing.md](testing.md#4-in-memory-doubles-hide-transport-and-os-limits)).
