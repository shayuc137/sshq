# Remote Execution

Use `sshq` to run commands on configured SSH hosts. This guide covers the common execution tasks and the flags that change runtime behavior.

## Basic Exec

The canonical form is:

```bash
sshq exec web-1 "hostname"
```

The shortcut form runs the same `exec` implementation:

```bash
sshq web-1 "hostname"
```

Use the shortcut for simple commands. Use `sshq exec` when you need command-specific flags such as `--script-file`, `--shell`, or `--no-daemon`. In a terminal, remote stdout is written to local stdout and remote stderr is written to local stderr. When an agent calls `sshq` through a pipe, stdout contains a JSON envelope.

## Quote Commands

Always quote the remote command:

```bash
sshq web-1 "uname -a"
sshq web-1 "systemctl status nginx"
```

Quoting keeps remote flags, pipes, redirects, variables, and chaining operators inside the remote command string. This avoids local shell parsing and avoids Cobra treating remote flags as `sshq` flags.

Use single quotes when the remote command contains `$` that must expand on the remote host:

```bash
sshq web-1 'echo "$SHELL"'
```

## Chain Multiple Commands

Run several commands in one SSH round trip by chaining them inside one quoted command string:

```bash
sshq web-1 "cd /srv/app && git pull --ff-only && systemctl restart app"
sshq web-1 "date; uptime; df -h /"
```

Use `&&` for fail-fast chains. Use `;` when later commands should still run after an earlier command exits non-zero. The exit code is the remote shell's exit code for the full command string.

> [!TIP]
> Put complex multi-line logic into `--script-file` once quoting starts to obscure the command.

## Override the Shell

`sshq` detects the remote shell profile and uses it by default. Override it when you need a specific shell syntax:

```bash
sshq exec --shell bash web-1 "set -euo pipefail; echo ok"
sshq exec --shell sh web-1 "echo ok"
```

On Windows, use `--shell powershell` for PowerShell syntax:

```bash
sshq exec --shell powershell win-1 "Get-Service | Where-Object Status -eq 'Running' | Select-Object -First 5"
```

Use `--shell cmd` for one-line `cmd.exe` commands:

```bash
sshq exec --shell cmd win-1 "dir C:\Windows"
```

> [!WARNING]
> `cmd` cannot run `--script-file` through stdin injection. Use `--shell powershell` for Windows scripts.

## Run a Script File

Use `--script-file` when a command is too long or too hard to quote:

```bash
sshq exec --script-file ./scripts/diagnostics.sh web-1
sshq exec --shell powershell --script-file ./scripts/diagnostics.ps1 win-1
```

`sshq` reads the local file and sends it to the remote interpreter. The script does not need to exist on the remote host, and it does not need executable permissions.

For POSIX shells (`bash`, `ash`, `sh`, `zsh`), `sshq` pipes the script through stdin to the corresponding interpreter (e.g. `bash -s`).

For PowerShell, `sshq` uses a two-tier approach for reliable execution:

- Scripts up to 8 KiB are base64-encoded as UTF-16LE and run through `powershell -EncodedCommand`. This handles multi-line blocks, here-strings, and CJK characters without quoting issues.
- Scripts larger than 8 KiB are uploaded as a UTF-8-with-BOM temporary `.ps1` file, executed with `powershell -File`, then cleaned up automatically.

Both paths use `-NoLogo -NoProfile -NonInteractive -ExecutionPolicy Bypass`, so scripts run in a clean environment regardless of the remote user's PowerShell profile.

Run a local health-check script:

```bash
sshq exec --script-file ./scripts/health-check.sh web-1
```

## Policy and Audit

When capability policy is enabled, sshq checks the command against whitelist/blacklist rules before execution. A blocked command returns an error with the matched pattern and a suggested `policy grant` command:

```bash
sshq policy check prod --command "journalctl -u app -n 100"
```

Audit logging (when enabled) records each execution with timestamp, alias, command summary (truncated to 200 characters), result, and duration. Script-file operations record a SHA-256 hash and byte count instead of the full script content. See the [Security guide](security.md) for configuration.

## Control Timeouts

`--timeout` is a global flag. The default timeout is `30s`. For remote execution, it covers connection setup, shell detection, and command or script execution.

```bash
sshq --timeout 10s web-1 "uptime"
sshq --timeout 2m exec --script-file ./scripts/slow-maintenance.sh web-1
sshq --timeout 15m web-1 "apt-get update && apt-get install -y jq"
```

When the deadline expires, `sshq` stops waiting, closes its session, and returns `error.code: "timeout"`. **The remote command is not killed** — it keeps running to completion on the host. Before re-running anything with side effects, check what actually happened:

```bash
sshq web-1 "pgrep -af maintenance.sh"
```

A cleanup or migration script that timed out is usually still working, and a second run can collide with the first.

`cp` is the one command that does not inherit this default — see the [File transfer guide](file-transfer.md#transfer-timeouts).

## Output Limits

`sshq` buffers up to **10 MiB per output stream** (10 MiB for stdout and 10 MiB for stderr separately).

If either stream exceeds 10 MiB, `sshq` keeps draining the stream so the remote command can finish on its own (still bounded by `--timeout`), then returns `error.code: "result_indeterminate"` (process exit `2`). The error message includes the remote exit code and states that the output exceeded the 10 MiB per-stream limit and was not returned. Do not blindly rerun a command with side effects — rerunning executes it again.

To retrieve large output, redirect it to a remote file first and download it with `sshq cp`:

```bash
sshq exec web-1 "journalctl -u app --since '24 hours ago' > /tmp/app.log"
sshq cp web-1:/tmp/app.log ./app.log
```

The same 10 MiB per-stream limit applies to direct execution, daemon mode, `--script-file`, and `cluster exec` (in `cluster exec`, the affected host reports `exit_code: null` with an `error` while other hosts still finish normally).

## Disconnects and Lost Results

`sshq` returns a normal result (`data` and `exit_code`) only when it receives a remote exit status and complete output.

If the SSH connection drops mid-command, the remote closes the session without sending an exit status, or the local daemon connection drops after the command is sent, `sshq` returns `error.code: "result_indeterminate"` (process exit `2`). Partial output received before the disconnect is not returned; the error reports only how many stdout and stderr bytes arrived before the failure.

Commands that take the SSH connection down with them, such as `reboot` or `shutdown`, may also return `result_indeterminate`. It depends on whether the remote sends an exit status before the connection drops:

```bash
sshq exec web-1 "reboot"
```

After a disconnect or a command like `reboot`, verify the host state before retrying or taking the next step (for example with `sshq probe web-1` or `sshq exec web-1 "uptime"`).

## Windows Encoding

Windows hosts can emit text in a local code page such as `GBK`. During profile detection, `sshq` checks the Windows code page with `chcp`.

For known non-UTF-8 encodings, command stdout and stderr are transcoded to UTF-8 before rendering:

```bash
sshq exec --shell powershell win-1 "Get-ChildItem C:\"
```

Known mappings include `936` to `gbk`, `950` to `big5`, `932` to `shift-jis`, and `949` to `euc-kr`. Code page `65001` is already UTF-8 and is passed through.

## Direct vs Daemon

If the daemon is already running, `sshq` can dispatch execution through it and reuse pooled SSH connections. If the daemon is unavailable or the request cannot be sent, `sshq` falls back to a direct connection. If the daemon connection drops after the command has been sent, `sshq` returns `result_indeterminate` rather than re-running the command directly.

Start and inspect the daemon manually:

```bash
sshq daemon start
sshq daemon status
```

Use `--no-daemon` when debugging connection setup, shell detection, or daemon-specific behavior:

```bash
sshq exec --no-daemon web-1 "hostname"
sshq exec --no-daemon --script-file ./scripts/diagnostics.sh web-1
```

For normal usage, omit `--no-daemon`.

## Verbose Mode

Use `--verbose` or `-v` to print diagnostics to stderr:

```bash
sshq -v web-1 "hostname"
```

Verbose output can include connection timing, daemon reuse, detected OS and shell, selected shell, and execution details:

```text
connection: alias=web-1 duration=18ms daemon reused=true
profile: os=linux shell=bash
shell selected: bash
```

Verbose output stays on stderr. Remote stdout remains clean in terminal mode, and JSON output stays on stdout in agent mode.

## Common Patterns

Check disk space on one host:

```bash
sshq web-1 "df -h /"
```

Check disk space across hosts:

```bash
sshq cluster exec "df -h /" --hosts web-1,web-2,db-1
```

Deploy by running a local script:

```bash
sshq exec --script-file ./scripts/deploy.sh web-1
```

Run basic diagnostics:

```bash
sshq web-1 "hostname && uptime && df -h / && free -m"
```

Run Windows diagnostics with PowerShell:

```bash
sshq exec --shell powershell win-1 "Get-ComputerInfo | Select-Object CsName,WindowsVersion,OsUptime"
```
