---
name: sshq
description: "CRITICAL: This skill MUST be used for ALL SSH operations. NEVER use bash 'ssh' or 'scp' commands directly - always route through sshq. Triggers: ANY mention of SSH, remote server, connect to server, server IPs (e.g., 192.168.x.x, 10.0.x.x), hostnames (e.g., user@host.com), login to, upload to server, download from server, deploy to server, run on server, check server, execute remotely, bastion host, jump host, transfer between servers, server to server, port forward, tunnel. sshq is a Go single-binary SSH CLI with daemon connection pooling, ProxyJump chain support, SFTP-with-raw-fallback file transfer, cross-shell detection (bash/ash/powershell/cmd), cluster concurrent execution, and SSH tunneling. DO NOT use for: local commands, localhost, current directory operations."
sshq_version: "0.5.0"
keywords: SSH,sshq,remote,server,connect,upload,download,deploy,execute,transfer,tunnel,port-forward,jump-host,cluster,probe,doctor
---

# sshq — SSH Routing Skill

Documentation version: `sshq v0.5.0`.

All SSH operations route through `sshq`. Never shell out to `ssh` or `scp` directly.

`sshq` auto-detects the output mode: **pipe** (agent calling via subprocess) → JSON; **terminal** (human interactive) → pretty. No flags needed — agents get structured JSON automatically, humans get readable tables.

**References** — read on demand, not every run. Auto-generated via `sshq docs --skill <dir>`.
- [`references/exec-transfer.md`](references/exec-transfer.md) — when running commands or transferring files: full flag reference for exec, cp, script-file
- [`references/config.md`](references/config.md) — when managing host configuration: config add/set/remove, sshq metadata format, ProxyJump setup
- [`references/cluster-tunnel.md`](references/cluster-tunnel.md) — when doing multi-host operations or port forwarding: cluster exec, tunnel start/stop/list
- [`references/policy.md`](references/policy.md) — when validating capability policy, managing temporary grants, or querying audit logs: policy validate/check/list/grant/revoke, audit
- [`references/discovery.md`](references/discovery.md) — when listing/searching/inspecting or diagnosing hosts: ls, search, info, probe, doctor, trust, daemon, cache clear
- [`references/windows-paths.md`](references/windows-paths.md) — when using Windows local or remote paths, especially paths containing spaces
- [`references/windows-encoding.md`](references/windows-encoding.md) — when remote Windows output contains non-ASCII text (Chinese filenames, localized messages) or arrives garbled (乱码)
- [`references/windows-background.md`](references/windows-background.md) — when starting, querying, or cleaning up durable Windows background tasks
- [`references/remote-windows-support.md`](references/remote-windows-support.md) — when establishing temporary WireGuard + OpenSSH support access to Windows

## Environment checks

Before first use, verify sshq is working:

```bash
sshq version              # confirm sshq is installed
sshq ls                   # confirm hosts are configured
sshq doctor <alias>       # diagnose the complete SSH connection path
```

If `sshq version` fails: sshq is not installed or not on PATH — ask the user to install it.
If `sshq ls` returns empty: no hosts configured — ask the user to run `sshq config add`.
If `sshq doctor` fails a check: read `failed_check`, then run `next_action` when present.

## Safety confirmations

These operations require user confirmation before execution. Do not run them autonomously:

- `sshq trust --replace <alias>` — overwrites a known host key (possible MITM)
- `sshq credential set <alias>` — requires TTY for password input
- `sshq credential delete <alias>` — deletes stored password
- `sshq policy grant <alias> ...` — requires TTY; agent cannot self-grant
- `sshq policy revoke --alias <alias>` — revokes all temporary grants
- `sshq config remove <alias>` — deletes host from SSH config
- `sshq tunnel start ... -R ...` — remote forward exposes local services
- Destructive remote commands: `rm`, `shutdown`, `reboot`, `mkfs`, `dd`, `systemctl stop`, `kill`, firewall changes
- Cluster write operations: any cluster exec that modifies state on multiple hosts

When a command is blocked by policy, relay the error and suggested `sshq policy grant` command to the user — do not attempt to bypass.

## Routing table

| Intent | Command |
|--------|---------|
| Run a command | `sshq exec <alias> "<cmd>"` |
| Upload file | `sshq cp ./local <alias>:/remote` |
| Download file | `sshq cp <alias>:/remote ./local` |
| Server-to-server | `sshq cp <src>:/path <dst>:/path` |
| List hosts | `sshq ls` |
| Search hosts | `sshq search <pattern>` |
| Host details | `sshq info <alias>` |
| TCP check | `sshq probe <alias>` |
| Diagnose host | `sshq doctor <alias>` |
| Cluster exec | `sshq cluster exec "<cmd>" --tag <t>` |
| Port forward | `sshq tunnel start <alias> -L 8080:localhost:80` |
| Config add | `sshq config add <alias> --hostname <ip> --user <u>` |
| Config edit | `sshq config set <alias> <key> <value>` |
| Config delete | `sshq config remove <alias>` |
| Password credential | `sshq credential set <alias>` |
| Validate capability policy | `sshq policy validate` |
| Check command policy | `sshq policy check <alias> --command "<cmd>"` |
| Check path policy | `sshq policy check <alias> --remote-path <path>` |
| Check forward policy | `sshq policy check <alias> --local-forward <host:port>` |
| Temporary policy grant | `sshq policy grant <alias> "<pattern>" --ttl 15m` |
| Query audit log | `sshq audit --last 50` |
| Trust host key | `sshq trust <alias>` |
| Install skill | `sshq skill install` |
| Update sshq and skills | `sshq update` |
| Update installed skills | `sshq skill update` |
| Skill status | `sshq skill status` |

## exec

```bash
sshq exec <alias> "<command>"
```

Always quote the command string — bare flags like `-a` are otherwise consumed by sshq's own parser.

Merge independent queries into one call to cut round-trips:

```bash
sshq exec web-1 "hostname && uptime && df -h"
sshq exec <alias> --script-file <path> --shell bash --no-daemon
```

Human convenience — agents use `sshq exec`: people may run `sshq <alias> "<cmd>"`. Cobra resolves a colliding built-in subcommand before an alias, so agents always use the canonical form.

Flags: `--timeout <dur>` (default 30s), `--no-daemon`, `--script-file <path>`, `--shell <bash|ash|powershell|cmd>`, `--raw` (see output modes — mirrors remote stdout and exit code exactly).

The 30-second default is a local deadline, not a remote kill. When it expires sshq stops waiting and returns `code: "timeout"`, but **the remote command keeps running**. Check remote state before re-running anything with side effects — a cleanup or migration script that timed out is probably still working.

Operational commands routinely need longer: `docker compose pull`, `du -sh` over a large tree, backups, builds. Pass `--timeout` explicitly for those instead of finding the ceiling by hitting it.

For complex Windows commands, prefer `--script-file <path> --shell powershell`. sshq runs PowerShell scripts up to 8 KiB with `-EncodedCommand` using a UTF-16LE payload; larger scripts automatically upload a UTF-8-with-BOM temporary `.ps1`, run it with `-File`, and remove it. Bash, ash, sh, and zsh scripts continue to execute through stdin.

Buffered stdout and stderr are capped at **10 MiB per stream**. If either stream exceeds 10 MiB, sshq keeps draining until the command exits (bounded by `--timeout`), omits the oversized output, and returns `error.code: "result_indeterminate"` (exit `2`) with the remote exit code in `error.hint`. Do not blindly rerun side-effecting commands — redirect large output to a remote file and fetch it with `sshq cp`:

```bash
sshq exec web-1 "journalctl -u app > /tmp/app.log"
sshq cp web-1:/tmp/app.log ./app.log
```

Mid-command disconnects, sessions closed without an exit status (possible with commands such as `reboot`), and post-dispatch daemon disconnects also return `result_indeterminate` with received byte counts instead of partial output.

## cp

Direction is inferred from the `alias:path` syntax:

```bash
sshq cp ./app.tar.gz web-1:/tmp/              # upload
sshq cp web-1:/var/log/app.log ./             # download
sshq cp web-1:/data/dump.sql web-2:/backup/   # server-to-server relay
sshq cp -r ./app web-1:/srv/                  # directory: creates /srv/app/
```

Flags: `-r` (recursive), `--mkdirs`, `--no-progress`, `--no-daemon`.

Directories follow `cp -r`/`scp -r`. A destination ending in `/` means "put it inside", so `./app` lands at `/srv/app/`, and running the command again gives the same tree. Prefer that form whenever you might retry. To copy only a directory's contents, write the source as `./app/.`.

`cp` is the one command that ignores the 30-second `--timeout` default: transfer time scales with file size, so a fixed deadline would just cap how large a file can be copied. Pass `--timeout` explicitly if you want a ceiling.

A wedged transfer is only partly bounded. If the remote stops responding mid-copy, `--timeout` will not rescue it: the deadline is checked between chunks, and a stuck read never reaches the next chunk. Through the daemon, `cp` gives up after 60 seconds without progress and returns `result_indeterminate`; the copy may still be running, so check the remote before retrying. With `--no-daemon` or no daemon running it waits indefinitely, so wrap the call in your own timeout if a hang would block you.

Transfer engine: tries SFTP first, falls back to raw SSH byte stream when the remote lacks sftp-server (e.g. OpenWrt BusyBox). Server-to-server relay streams through the local host without writing a temp file.

## cluster

Run a command across multiple hosts concurrently. Hosts are selected by explicit aliases, tag, environment, or `--all`:

```bash
sshq cluster exec "hostname" --hosts web-1,web-2
sshq cluster exec "uptime" --tag web
sshq cluster exec "df -h" --env production
sshq cluster exec "systemctl status nginx" --all
```

After selector resolution, sshq runs a policy pre-flight check on all targets. If any host is blocked, no hosts execute. Once pre-flight passes, runtime failures are per-host — surviving hosts complete independently.

JSON output keeps each host's remote exit status separate from connection or execution failures. A host that never produced a remote exit status has `exit_code: null` and a non-empty `error`:

```json
{"protocol":"sshq/3","data":{"results":[{"alias":"web-1","stdout":"web-1","exit_code":0},{"alias":"web-2","exit_code":null,"error":"network error connecting to 192.0.2.20:22"}],"summary":{"total":2,"success":1,"failed":1}}}
```

Flags: `--hosts <a,b>`, `--tag <t>`, `--env <e>`, `--all`, `--concurrency <n>` (default 10), `--no-daemon`.

## tunnel

```bash
sshq tunnel start web-1 -L 8080:localhost:80      # local forward
sshq tunnel start web-1 -R 9090:localhost:3000    # remote forward
sshq tunnel list                                  # show active tunnels
sshq tunnel stop <tunnel-id>                      # stop a tunnel
```

Tunnels survive transient errors with exponential backoff. Cancel stops the tunnel cleanly.

## config

Hosts live in `~/.ssh/config`. sshq metadata (tags, env, description) is stored as `# sshq:` namespaced comments — standard SSH tools ignore them.

```bash
sshq config add myhost --hostname 10.0.0.1 --user root --identity ~/.ssh/id_ed25519
sshq doctor myhost
sshq config set myhost tags prod,web
sshq config set myhost description "production web server"
sshq config set myhost env production
sshq config remove myhost
```

ProxyJump is configured through standard SSH config and resolved automatically — just use the target alias.
Run `sshq doctor <alias>` after `config add` or connection-related `config set` changes to verify the resolved settings and connection path.

## credential

Password credentials are encrypted with age using your SSH public key and stored in the OS config directory (`~/.config/sshq/` on Linux). They are only used as the final fallback after agent and key authentication — no action needed from the agent once stored.

```bash
sshq credential set myhost       # interactive, requires TTY
sshq credential list
sshq credential delete myhost
```

`credential list` only shows aliases. There is no command that prints stored passwords.

For passphrase-mode credential stores (no SSH key), set `SSHQ_CREDENTIAL_PASSPHRASE` in the environment before running commands or starting the daemon.

## daemon

The daemon manages a connection pool for faster repeat operations. It starts automatically on first use and idles out after inactivity, so agents never need to start it themselves.

```bash
sshq daemon status    # pool stats
sshq daemon stop      # shutdown
```

`sshq daemon start` runs the daemon **in the foreground** and does not return until it shuts down. Never call it from an agent expecting it to exit.

## policy

Capability policy is read from `config.toml` in sshq's OS config directory (`~/.config/sshq/config.toml` on Linux). It controls command whitelists/blacklists and path whitelists per host, with global defaults and per-host override/append. Daemon requests are rechecked server-side.

```bash
sshq policy validate                                          # check config syntax
sshq policy check prod --command "journalctl -u app -n 100"   # test if a command would be allowed
sshq policy list prod                                          # show effective policy + active grants
sshq policy grant prod "^journalctl(\\s|$)" --ttl 15m         # temporary whitelist (TTY required)
sshq policy revoke --alias prod                                # revoke all grants for a host
```

Temporary grants live only in daemon memory, require a controlling TTY, expire by TTL, and never override command blacklists.

**When a command is blocked:** sshq returns a structured error with the matched pattern and a suggested `policy grant` command. The agent cannot run `policy grant` itself (requires TTY) — relay the error and grant command to the user.

**Cluster pre-flight:** `cluster exec` checks policy for all target hosts before executing. If any host is blocked, no hosts execute.

## audit

Audit logging is controlled by `[audit]` in `config.toml` and is disabled by default. When enabled, sshq writes JSONL metadata for exec, cp, tunnel, cluster, and policy-blocked operations without storing stdout/stderr, passwords, or full script contents.

```bash
sshq audit --last 50
sshq audit --alias prod --operation exec
```

Use `--verbose` while querying to warn about skipped corrupt JSONL lines.

## output modes

sshq auto-detects: pipe → JSON, terminal → pretty. Override with flags:

| Flag | Format | Use case |
|------|--------|----------|
| _(pipe default)_ | structured JSON `{data: ...}` or `{error: {code, hint, action}}` | agent — zero flags needed |
| _(terminal default)_ | aligned pretty tables | human interactive use |
| `--json` | force JSON | override terminal to JSON |
| `--pretty` | force pretty | override pipe to pretty |
| `--raw` | exec only: mirror remote stdout/stderr byte-for-byte, no envelope | piping remote output into a file or another tool: `sshq exec web-1 "cat nginx.conf" --raw > nginx.conf` |
| `--verbose` | extra debug info to stderr | connection timing, shell detection, engine choice |
| `--no-progress` | suppress transfer progress | cleaner agent output during cp |

> [!WARNING]
> `--raw` changes process exit code semantics: it mirrors the remote command's exit code verbatim (like plain `ssh`) instead of the tri-state `0/1/2`. All other modes keep the tri-state contract. `--raw` cannot be combined with `--json` or `--pretty`, and only `exec` accepts it.

## error handling

Parse stdout JSON first. The envelope shape carries the sshq-level outcome: `data` means sshq completed the operation; `error` means sshq could not complete it. Use stderr only as diagnostics.

```json
{"protocol":"sshq/3","exit_code":0,"data":{"stdout":"web-1\n","stderr":"","alias":"web-1","duration_ms":42}}
{"protocol":"sshq/3","exit_code":3,"data":{"stdout":"","stderr":"command failed\n","alias":"web-1","duration_ms":42}}
{"protocol":"sshq/3","error":{"code":"auth_failed","hint":"authentication failed for deploy@web-1:22","action":"check credentials and key file"}}
```

Only a single remote command result carries top-level `exit_code`, and only when sshq received both the remote exit status and complete output (within the 10 MiB per-stream limit); `0` means remote success and any non-zero value is the exact remote failure code. Other completed commands return `data` without top-level `exit_code`. Error envelopes contain neither `data` nor `exit_code`.

Every JSON envelope carries `protocol: "sshq/3"`. The machine-readable contract is [`schemas/envelope-v3.schema.json`](https://github.com/shayuc137/sshq/blob/main/schemas/envelope-v3.schema.json).

Process exit status is always tri-state: `0` = completed with a successful result, `1` = completed with an unsuccessful result, `2` = sshq could not complete the operation. For exec, process status `1` still requires reading top-level `exit_code` for the exact remote code.

### Error code quick reference

| `code` | Meaning | Suggested action |
|--------|---------|------------------|
| `invalid_usage` | Invalid argument or flag usage | Fix the command line and retry |
| `host_not_found` | Alias is absent from SSH config | Run `sshq ls` and choose a valid alias |
| `config_unavailable` | SSH config is missing, unreadable, or cannot be saved | Check `~/.ssh/config` and its permissions |
| `network_error` | Dial, DNS, or port connectivity failed | Fix connectivity, then retry |
| `timeout` | The local execution deadline expired; the remote command may still be running | Follow `error.action`: increase `--timeout`, run the command in the background, or redirect output to a remote file if it passed 10 MiB |
| `auth_failed` | Authentication was rejected | Check credentials and key files |
| `host_key_unknown` | The host key has not been trusted yet | Ask the user, then run `sshq trust <alias>` |
| `host_key_mismatch` | The stored host key changed | Verify the change, then run `sshq trust <alias> --replace` |
| `policy_blocked` | Capability policy denied the operation | Run `sshq policy check`; ask the user to grant access if appropriate |
| `credential_error` | The credential store is locked, missing an entry, or damaged | Run `sshq credential set` or check the passphrase |
| `result_indeterminate` | The operation may have run, but its result was lost (disconnect, no exit status, daemon disconnect) or `exec` output exceeded 10 MiB per stream (exit code is in `error.hint`, output omitted) | Do not retry blindly; verify remote state first. For large output, redirect to a remote file and fetch with `sshq cp` |
| `transfer_failed` | The transfer stopped with a known incomplete result | Follow `error.hint`, then retry |
| `daemon_error` | The daemon returned an invalid response or protocol error | Run `sshq daemon status`, or retry with `--no-daemon` |
| `audit_write_failed` | Fail-closed audit logging could not write | Fix the `[audit]` path or permissions |
| `internal_error` | An unclassified internal failure occurred | Follow `error.hint`; report an issue when needed |

Common recovery patterns:

| Error | Recovery |
|-------|----------|
| host not found | `sshq search <keyword>` to find the right alias |
| connection refused / timeout | `sshq probe <alias>` to verify network |
| host key unknown | `sshq trust <alias>` (ask user first) |
| command blocked by policy | relay `error.action` to user — it contains the exact `policy grant` command |
| credential decrypt failure | ask user to re-run `sshq credential set <alias>` |
| path outside whitelist | relay `error.action` to user for path grant |
| forward target blocked | relay `error.action` to user for forward grant |
