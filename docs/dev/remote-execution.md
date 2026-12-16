# Remote Execution, Shells, Encoding & Profile Cache

Contracts for `internal/exec`, `internal/remote`, and `internal/powershell`.

## OS × Shell Model & Profile Detection

Remote OS and shell are modeled as separate dimensions (`internal/remote/profile.go`), never collapsed into one string:
- `Profile.OS` values: `linux`, `darwin`, `freebsd`, `windows`, `unknown`.
- Typical combinations: `linux` + `bash` / `sh` / `zsh`, `linux` + `ash` (OpenWrt/BusyBox, where `uname` reports `Linux`), `windows` + `powershell` / `cmd`.

`remote.Detect` (`internal/remote/detect.go`) runs a low-risk POSIX probe first (`OS`, `SHELL`, `HOME`); only if that fails does it run the Windows probe. If detection fails, `remote.GetProfile` returns `unknown` OS with default `sh` and an error — never guess an OS from a single error string. Explicit `--shell` overrides shell selection on both direct and daemon paths.

### Windows OpenSSH Default Shell Detection

`internal/powershell/command.go` is the **single owner** of UTF-16LE `-EncodedCommand` generation (`Prefix`, `EncodedCommand`, `EncodePayload`), reused by `internal/exec`, `internal/remote`, and `internal/updater/replace_windows.go`. Because an unset `HKLM:\SOFTWARE\OpenSSH\DefaultShell` hands raw SSH commands to `cmd.exe`, `windowsProbeCommand()` (`internal/remote/detect.go`) must invoke PowerShell explicitly via `powershell.EncodedCommand([]byte(detectWindowsScript))` (guarded by `TestWindowsProbeUsesExplicitPowerShellInterpreter`; also keep a real Windows `doctor` check with `DefaultShell` unset per [testing.md](testing.md#required-coverage-checklist)).

- Use `EncodedCommand` for full remote commands that must run under either `cmd.exe` or PowerShell; use `EncodePayload` when a PowerShell launcher only needs the Base64 argument (e.g., Windows updater recovery action).
- `EncodePayload` prepends `$ProgressPreference='SilentlyContinue'; ` on the **same line** to preserve error line numbers while suppressing PowerShell 5.1 CLIXML progress noise.
- The Windows probe captures `OS`, `SHELL`, `HOME`, `TEMP`, `POWERSHELL`, `PWSH` (optional — empty `PwshPath` is valid), and `chcp`; non-zero exits preserve SSH exit status and combined output for `doctor`.

### Stale Profile Detection

`remote.SuspectStaleProfile(p, stdout, stderr)` (`internal/remote/stale.go`) inspects failing (`ExitCode != 0`) outputs when `--shell` was not overridden (e.g., `'powershell' is not recognized` on a cached PowerShell profile, `#< clixml` on a cached `cmd` profile, or `is not recognized as an internal or external command` on a cached POSIX profile).

When triggered, `invalidateSuspectedStaleProfile` (`internal/cli/exec.go`) invalidates the cached entry and appends a stderr hint — it **never** automatically re-executes the command (see [connections.md](connections.md#no-silent-retries)).

## Output Post-Processing Order & PowerShell CLIXML (2026-07-10)

**Symptom**: Non-interactive PowerShell 5.1 commands serialize non-stdout streams into stderr as `#< CLIXML <Objs...>`, and `encoding/xml` silently fails to parse it when the raw bytes are in a legacy Windows code page (such as GBK).

**Fixed post-processing pipeline** (`normalizeRemoteResult` in `internal/cli/exec.go`):

1. **Code page transcoding**: `remote.NeedsTranscoding(profile)` → `remote.DecodeString(s, profile.Encoding)` (`internal/remote/encoding.go`).
   - Code page mapping (`internal/remote/detect.go`): `65001` → `""` (UTF-8, no transcoding), `936` → `gbk`, `950` → `big5`, `932` → `shift-jis`, `949` → `euc-kr`. `EncodingByName` supports `gbk`, `gb18030`, `big5`, `shift-jis`, `euc-kr`; `DecodeString` returns the original string unchanged when the encoding is unknown or the decoder returns an error (invalid byte sequences in a recognized legacy code page may still decode to `U+FFFD` without returning an error).
2. **CLIXML decoding**: `exec.DecodeCLIXMLStderr(result.Stderr)` (`internal/exec/clixml.go`) strips `#< CLIXML` wrappers, keeps `Error` and `Warning` `<S>` entries, decodes `_xHHHH_` escapes, and drops progress entries. Because Go's `encoding/xml` requires UTF-8, this step **must** run after code page transcoding.
3. **Diagnostic hint**: `appendPowerShellVariableHint(result.Stderr, shell, result.ExitCode)` suggests `--script-file` on likely local `$variable` stripping.

Every remote execution result path must call `normalizeRemoteResult` (currently 6 call sites: `execDirect`, `execScriptDirect`, `handleExec`, `handleScript`, `clusterExecDirectCLI`, `handleClusterExec`).

**Testing pitfalls**:
- Capturing test samples through `jq -r` hides encoding bugs because CLI output has already been transcoded to UTF-8; capture raw bytes directly from the `internal/exec` layer.
- `zsh`'s `echo "$json"` expands `\r\n` escape sequences and corrupts JSON; pipe directly or use `printf '%s'` in test scripts.

## Command & Script Execution (`internal/exec`)

- **Streaming vs buffered**:
  - `exec.Run(ctx, client, command, stdout, stderr)` streams directly without a buffer cap.
  - `exec.RunBuffered` and `exec.RunScriptBuffered` wrap stdout and stderr in `limitedWriter` capped at `exec.MaxBufferedBytes` (`10 MiB` per stream, `internal/exec/exec.go`). Silent truncation is prohibited by contract; note a current caveat when changing this code: `RunBuffered` / `RunScriptBuffered` fold non-`*ssh.ExitError` wait errors (including buffer-limit hits and missing exit status) into `Result{ExitCode: 1}, nil`, and on the daemon path a single JSON frame carrying ~`10 MiB` of output can exceed `ipc.MaxMessageSize` (`10 MiB` encoded frame) and surface as `result_indeterminate`.
- **Cancellation**: On `ctx.Done()`, `Run` / `RunScript` sends `ssh.SIGKILL` to the remote session and closes it.
- **Shell wrapping** (`internal/exec/script.go`):
  - `RunBufferedWithShell`: `powershell` → `powershell.EncodedCommand([]byte(command))`; `cmd` → `"cmd /C " + command`; POSIX shells → command verbatim.
  - `RunScript` / `RunScriptBuffered` (`--script-file`):
    - **POSIX (`bash`/`ash`/`zsh`/`sh`)**: invokes `<shell> -s` (`InterpreterCmd`) and streams the script over `session.StdinPipe()`.
    - **PowerShell (`RunScriptBuffered`)**: scripts `<= 8 KiB` (`powerShellInlineLimit`) run inline via `powershell.EncodedCommand(script)`; scripts `> 8 KiB` write UTF-8 BOM + script to a temporary `.ps1`, upload via `transfer.NewEngine` into `<TempDir>/sshq-script-<16hex>.ps1` (fallback `<HomeDir>/AppData/Local/Temp`), run `powershell.Prefix -File "<path>"`, and clean up the remote temp file in `defer` using `context.WithoutCancel(ctx)` with a `10s` timeout. (`RunScript` streaming uses inline `-EncodedCommand` only.)
    - **`cmd`**: script injection returns an error directing the caller to PowerShell (`--shell powershell`).
- **Quoting discipline**: Never build one universal quoting function for POSIX, PowerShell, and `cmd`. Keep quoting shell-specific (e.g., `powerShellQuote` in `internal/exec/script.go`, `shellEscape` in `internal/transfer/raw.go`) and test empty strings, spaces, quotes, backslashes, newlines, Unicode, and metacharacters.
- **Remote paths**: Never run host-OS `filepath.Clean` or `filepath.Join` on remote paths; use remote-profile slash/Windows helpers (see [file-transfer.md](file-transfer.md#destination-resolution-2026-10-22)).
- **Current scope**: `sshq exec` does not expose `--stdin` or PTY allocation (`RequestPty` is not used anywhere in `internal/`).

## Profile Cache Freshness & Cross-Process Coherence

`internal/remote/cache.go` persists probed profiles with `DefaultTTL = 24 * time.Hour` at `SSHQ_PROFILE_CACHE` (`CachePathEnv`), defaulting to `~/.config/sshq/cache/profiles.json` (`os.UserHomeDir()`), keyed by `net.JoinHostPort(host, port)`.

Because both the CLI and the daemon read and write this file, `remote.Cache` intentionally omits cross-process file locks: `maybeReload()` merges sequential updates across processes (guarded by `TestCacheGetReloadsAfterAnotherInstancePut`, `TestCacheInterleavedPutsPreserveBothEntries`, and `TestCachePutDoesNotReviveInvalidatedEntry`), while `c.mu` only serializes in-process access, so concurrent cross-process `saveLocked()` writes can still drop another process's update or revive a recently invalidated entry.

1. **Stat before read/write (`maybeReload`)**: compares both `ModTime` and `Size` against the last observed file metadata; reloads only when changed.
2. **Write-through updates**: `Put` and `Invalidate` lock `c.mu`, call `maybeReload()`, apply their single-entry change, and atomically replace via temp file + `Sync()` + `Chmod(0644)` + `os.Rename` (`Clear` replaces the entire map with an empty JSON object (`{}`); `os.MkdirAll` creates missing parent directories with `0755`, subject to platform chmod/rename semantics).
3. **Stat the temp file before rename (`saveLocked`)**: record `fileMtime` and `fileSize` from `os.Stat(tmpPath)` **before** `os.Rename(tmpPath, c.path)`. `rename` preserves the file's mtime; stating the destination path after rename could record a concurrent writer's metadata and mask its update.
4. **Missing file vs never written**: `maybeReload` clears in-memory state on `os.IsNotExist` only when `!c.fileMtime.IsZero()`, preserving in-memory fallback when the cache file was never written (guarded by `TestCacheUnwritableDirKeepsMemoryAndWarnsOnce`; note Windows maps a path under a regular file to `os.ErrNotExist` rather than `ENOTDIR`, handled in `TestCacheStatFailureFallsBackToMemory`).
