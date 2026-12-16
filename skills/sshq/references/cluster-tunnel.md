# Cluster & Tunnel

Documentation version: `sshq v0.5.0`.

Commands for concurrent multi-host operations and port forwarding.

Auto-generated from `sshq docs --skill`. Do not edit manually.

## sshq cluster

```
sshq cluster
```

Concurrent operations across multiple hosts

### sshq cluster exec

```
sshq cluster exec <command> [flags]
```

Execute a command on multiple hosts concurrently

**Flags:**

```
      --all               target all configured hosts
      --concurrency int   max concurrent connections (default 10)
      --env string        filter hosts by environment
      --hosts string      comma-separated host aliases
      --no-daemon         skip daemon, connect directly
      --tag string        filter hosts by tag
```

## sshq tunnel

```
sshq tunnel
```

Manage SSH port forwarding

### sshq tunnel start

```
sshq tunnel start <alias> [flags]
```

Start an SSH tunnel for port forwarding.

Examples:
  sshq tunnel start web-1 -L 8080:localhost:80    local forward
  sshq tunnel start web-1 -R 9090:localhost:3000  remote forward

**Flags:**

```
  -L, --L string   local forward: <local_port>:<remote_host>:<remote_port>
  -R, --R string   remote forward: <remote_port>:<local_host>:<local_port>
```

### sshq tunnel stop

```
sshq tunnel stop <id>
```

Stop a tunnel

### sshq tunnel list

```
sshq tunnel list
```

List active tunnels

**Global flags:**

```
      --config string      SSH config file path
      --json               output in JSON format
      --no-progress        disable progress output
      --pretty             human-readable output
      --raw                exec only: mirror remote stdout/stderr and exit code exactly, no envelope
      --timeout duration   operation timeout (default 30s)
  -v, --verbose            verbose output
```

---

## Agent notes

### cluster output contract

JSON mode returns `data: {results: [{alias, stdout, stderr, exit_code, error}], summary: {total, success, failed}}`. Cluster envelopes have no top-level `exit_code`; read `summary` for the aggregate result and each `results[].exit_code` for an individual remote command. The process exits 1 when any host fails.

### cluster policy pre-flight

After selector resolution, sshq checks policy for all targets before execution. If any host is blocked, no hosts execute. A pre-flight block is a `policy_blocked` error envelope with process exit 2, not a partial-failure data result.

### tunnel output contract

tunnel start returns `{id, direction, local_addr, remote_addr}`. tunnel list returns an array of `{id, direction, alias, local_addr, remote_addr, active_connections}`.

### tunnel forward whitelist

When capability policy is enabled:
- `-L` checks `local_forward_whitelist` against the remote target (`remote_host:remote_port`)
- `-R` checks `remote_forward_whitelist` against the local target (`local_host:local_port`)

Matching supports exact (`host:port`), port wildcard (`host:*`), port range (`host:8000-9000`), and host wildcard (`*:port`).

### Daemon vs foreground

With daemon running, tunnels are background and managed via `tunnel list` / `tunnel stop`. Without daemon, tunnel runs in foreground until Ctrl+C.
