# File Transfer

Use `sshq cp` to upload, download, and relay files between configured SSH hosts. This guide covers common transfer tasks and the runtime behavior behind them.

## Direction Inference

`sshq cp` decides the transfer direction from `alias:path` syntax.

Upload from local to remote:

```bash
sshq cp ./release.tar.gz web-1:/tmp/
```

Download from remote to local:

```bash
sshq cp web-1:/var/log/nginx/access.log ./logs/
```

Relay from one remote host to another:

```bash
sshq cp web-1:/var/backups/app.tar.gz backup-1:/srv/backups/
```

At least one side must be remote. Local-to-local copy returns an error:

```bash
sshq cp ./a.txt ./b.txt
```

Windows local drive paths are treated as local paths:

```bash
sshq cp C:/Users/alice/release.zip web-1:/tmp/
sshq cp C:\data\release.zip web-1:/tmp/
```

The parser treats `C:` as a drive prefix, so it remains local.

## Transfer One File

Upload to a remote directory:

```bash
sshq cp ./dist/app.tar.gz web-1:/tmp/
```

Download into a local directory:

```bash
sshq cp web-1:/var/log/app.log ./logs/
```

If the destination ends with `/` or is an existing directory, `sshq` writes inside it and keeps the source file name. Otherwise the destination is the file to write.

During transfer, progress is written to stderr and the final result is written to stdout. In JSON mode, the final result includes direction, size, duration, engine, file count, and the `remote` and `local` paths. For uploads and relays `remote` is where the copy landed; for downloads `local` is.

`sshq` writes to a temporary path first and renames it after the copy succeeds. This avoids leaving a partially written final file when a transfer is cancelled or fails.

## Create Missing Directories

Use `--mkdirs` to create remote parent directories that don't exist yet:

```bash
sshq cp --mkdirs ./release.tar.gz web-1:/srv/app/releases/v2.1.0/release.tar.gz
```

Without `--mkdirs`, copying to a path whose parent directory doesn't exist returns an error with the missing path and a suggested command:

```json
{
  "error": {
    "code": "transfer_failed",
    "hint": "remote destination parent directory does not exist: /srv/app/releases/v2.1.0",
    "action": "sshq cp --mkdirs ./release.tar.gz web-1:/srv/app/releases/v2.1.0/release.tar.gz"
  }
}
```

The `action` field contains the exact retry command with `--mkdirs` added.

## Copy Directories

Use `-r` or `--recursive` for directories. The destination follows the same rule as `cp -r` and `scp -r`:

- If the destination ends with `/` or is an existing directory, the source directory is created inside it under its own name.
- If the destination does not exist, it is created and becomes the copy.
- A source ending in `/.` copies only its contents.

```bash
sshq cp -r ./dist web-1:/srv/app/                    # creates /srv/app/dist/
sshq cp -r web-1:/var/log/myapp ./logs/              # creates ./logs/myapp/
sshq cp -r web-1:/srv/app/uploads backup-1:/srv/backups/   # creates /srv/backups/uploads/
sshq cp -r ./dist/. web-1:/srv/app/current           # copies what is inside ./dist
```

Prefer a destination that ends with `/`. It always means "put it inside", so running the same command again, for example after a timeout, gives the same tree. Without the slash, a command only does what you meant the first time: `sshq cp -r ./dist web-1:/srv/app/dist` creates `/srv/app/dist/` on the first run and `/srv/app/dist/dist/` on the second, because by then the destination exists.

If the directory named before the trailing `/` does not exist on the remote, the copy fails with the same `--mkdirs` suggestion as a single file. Missing local directories are created.

`-r` on a regular file copies it like a plain `cp`. A source ending in `..` is rejected before connecting, because the copy would land outside the destination you named.

Without `-r`, copying a directory returns an error:

```bash
sshq cp ./dist web-1:/srv/app/
```

> [!TIP]
> Recursive transfers report a total file count in the final result. `remote` (uploads and relays) or `local` (downloads) is the directory the copy landed in.

## Server-to-Server Relay

Use remote-to-remote syntax for server-to-server transfer:

```bash
sshq cp web-1:/data/export.tar.gz backup-1:/data/imports/
```

`sshq` connects to both hosts, opens a reader on the source, opens a writer on the destination, and streams bytes through the local `sshq` process. No local temporary file is created.

The local machine still needs network access and credentials for both hosts. If the destination ends with `/` or is an existing directory, the source file name is appended:

```text
/data/imports/export.tar.gz
```

## Transfer Engine

For each remote connection, `sshq` tries SFTP first. When SFTP is available, the engine name is `sftp`.

When SFTP is unavailable on POSIX-like hosts, `sshq` falls back to a raw byte stream over the remote shell. The raw engine uses simple commands such as `cat` plus temporary files, which helps minimal systems such as BusyBox or OpenWrt devices.

Run with verbose output to see the selected engine:

```bash
sshq -v cp ./config.tar openwrt-1:/tmp/
```

Example output:

```text
sftp unavailable, using raw stream
transfer engine: raw
```

For relay transfers, source and destination engines are selected independently. The result can show a mixed engine such as `sftp→raw`.

> [!WARNING]
> On Windows hosts that require stdin injection, raw stream fallback is unavailable. Enable SFTP on the Windows SSH server for file transfer.

## Path Policy

When capability policy is enabled, `cp` checks both local and remote paths against their respective whitelists:

```bash
sshq policy check prod --remote-path /var/log/app.log
```

- `local_path_whitelist`: restricts which local directories `cp` can read from or write to
- `remote_path_whitelist`: restricts which remote directories `cp` can access

A blocked path returns an error with a suggested `policy grant` command. See the [Security guide](security.md) for whitelist configuration.

## Progress Control

Progress is written to stderr so stdout remains clean for the final result. Suppress progress with the global `--no-progress` flag:

```bash
sshq --no-progress cp ./dist/app.tar.gz web-1:/tmp/
```

This is useful for agents or scripts that only need the final JSON result. `--no-progress` only suppresses progress snapshots; connection messages, fallback messages, and verbose diagnostics still use stderr.

## Transfer Timeouts

`cp` is the one command that ignores the global `--timeout` default of `30s`. Transfer time scales with file size and link speed, so a fixed deadline would not be a timeout at all — it would be a size limit. On a 1.4 MB/s link, a 30-second ceiling caps transfers at roughly 48 MB.

Pass `--timeout` explicitly when you want a ceiling:

```bash
sshq cp --timeout 10m ./backup.tar.gz web-1:/srv/backups/
```

An expired deadline returns `error.code: "timeout"`, and the partial temporary file is removed from the destination.

A wedged transfer is only partly covered. If the remote stops responding mid-copy, `--timeout` does not help: the deadline is checked between chunks, and a stuck read never reaches the next chunk. Through the daemon, the client gives up after 60 seconds without progress and returns `error.code: "result_indeterminate"`. The copy may still be running on the daemon side, so check the remote before retrying. On the direct path (`--no-daemon`, or no daemon running), `cp` waits indefinitely. Wrap the call in an external timeout when a hang would block a pipeline:

```bash
timeout 30m sshq cp ./backup.tar.gz web-1:/srv/backups/
```

## Binary Integrity

File transfers copy bytes and do not transcode file content. Text encoding conversion applies to command output, not to `cp` payloads.

Use checksums when you need proof of integrity.

Upload and verify:

```bash
sha256sum ./dist/app.tar.gz
sshq cp ./dist/app.tar.gz web-1:/tmp/
sshq web-1 "sha256sum /tmp/app.tar.gz"
```

Download and verify:

```bash
sshq web-1 "sha256sum /tmp/app.tar.gz"
sshq cp web-1:/tmp/app.tar.gz ./downloads/
sha256sum ./downloads/app.tar.gz
```

Relay and verify:

```bash
sshq web-1 "sha256sum /data/export.tar.gz"
sshq cp web-1:/data/export.tar.gz backup-1:/data/
sshq backup-1 "sha256sum /data/export.tar.gz"
```

The checksum strings should match.

## Common Patterns

Deploy an artifact:

```bash
sshq cp ./dist/app.tar.gz web-1:/tmp/
sshq web-1 "mkdir -p /srv/app/releases && tar -xzf /tmp/app.tar.gz -C /srv/app/releases"
```

Collect logs:

```bash
sshq cp -r web-1:/var/log/myapp ./logs/web-1/
```

Copy a backup to a backup host:

```bash
sshq cp web-1:/var/backups/app.sql.gz backup-1:/srv/backups/web-1/
```

Migrate uploaded data between hosts:

```bash
sshq cp -r web-1:/srv/app/uploads web-2:/srv/app/
```

Push a config bundle to a minimal router:

```bash
sshq cp ./router-config.tar.gz openwrt-1:/tmp/
```
