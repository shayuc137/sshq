# 文件传输

使用 `sshq cp` 上传、下载文件，或者在两台远端主机之间中继传输。本指南按常见传输任务说明 `cp` 的用法和运行行为。

## 方向推断

`sshq cp` 通过 `alias:path` 语法判断传输方向。

从本地上传到远端：

```bash
sshq cp ./release.tar.gz web-1:/tmp/
```

从远端下载到本地：

```bash
sshq cp web-1:/var/log/nginx/access.log ./logs/
```

从一台远端主机中继到另一台远端主机：

```bash
sshq cp web-1:/var/backups/app.tar.gz backup-1:/srv/backups/
```

至少有一端需要是远端。本地到本地复制会返回错误：

```bash
sshq cp ./a.txt ./b.txt
```

`Windows` 本地盘符路径会被当成本地路径：

```bash
sshq cp C:/Users/alice/release.zip web-1:/tmp/
sshq cp C:\data\release.zip web-1:/tmp/
```

解析器会把 `C:` 当作盘符前缀，因此它会保持为本地路径。

## 传输单个文件

上传到远端目录：

```bash
sshq cp ./dist/app.tar.gz web-1:/tmp/
```

下载到本地目录：

```bash
sshq cp web-1:/var/log/app.log ./logs/
```

目标路径以 `/` 结尾，或者是一个已有目录时，`sshq` 会写到这个目录里，并保留源文件名。其他情况下，目标路径就是要写入的文件。

传输期间，进度会写到标准错误，最终结果会写到标准输出。在 `JSON` 模式下，最终结果包含方向、大小、耗时、传输引擎、文件数量，以及 `remote` 和 `local` 两个路径。上传和中继看 `remote`，下载看 `local`，这两个字段就是文件实际落地的位置。

`sshq` 会先写入临时路径，复制成功后再重命名。传输被取消或失败时，最终文件路径不会留下半写入内容。

## 自动创建目录

使用 `--mkdirs` 可以自动创建远端不存在的父目录：

```bash
sshq cp --mkdirs ./release.tar.gz web-1:/srv/app/releases/v2.1.0/release.tar.gz
```

省略 `--mkdirs` 时，如果目标路径的父目录不存在，会返回错误并附带建议命令：

```json
{
  "error": {
    "code": "transfer_failed",
    "hint": "remote destination parent directory does not exist: /srv/app/releases/v2.1.0",
    "action": "sshq cp --mkdirs ./release.tar.gz web-1:/srv/app/releases/v2.1.0/release.tar.gz"
  }
}
```

`action` 字段包含加上 `--mkdirs` 后的完整重试命令。

## 复制目录

目录传输使用 `-r` 或 `--recursive`。目标路径的处理规则和 `cp -r`、`scp -r` 一致：

- 目标以 `/` 结尾，或者是一个已有目录：在它里面创建一个与源目录同名的目录
- 目标不存在：创建这个目录，作为源目录的副本
- 源路径以 `/.` 结尾：只复制目录里的内容

```bash
sshq cp -r ./dist web-1:/srv/app/                    # 创建 /srv/app/dist/
sshq cp -r web-1:/var/log/myapp ./logs/              # 创建 ./logs/myapp/
sshq cp -r web-1:/srv/app/uploads backup-1:/srv/backups/   # 创建 /srv/backups/uploads/
sshq cp -r ./dist/. web-1:/srv/app/current           # 复制 ./dist 里面的内容
```

推荐让目标路径以 `/` 结尾。这种写法的意思始终是"放进去"，同一条命令重跑（比如超时之后重试）得到的目录树完全一样。不带斜杠的写法只有第一次能得到预期结果：`sshq cp -r ./dist web-1:/srv/app/dist` 第一次会创建 `/srv/app/dist/`，第二次因为目标已经存在，会变成 `/srv/app/dist/dist/`。

如果 `/` 前面那个目录在远端还不存在，复制会失败，并和单文件一样给出加 `--mkdirs` 的建议命令。本地缺少的目录会自动创建。

对普通文件使用 `-r`，效果和不带 `-r` 一样。源路径以 `..` 结尾会在连接前被拒绝，因为那样复制出来的东西会落在你指定的目标之外。

复制目录时省略 `-r` 会返回错误：

```bash
sshq cp ./dist web-1:/srv/app/
```

> [!TIP]
> 递归传输会在最终结果里报告总文件数。`remote`（上传和中继）或 `local`（下载）是这次复制落地的目录。

## 服务器之间中继

远端到远端语法用于服务器之间传输：

```bash
sshq cp web-1:/data/export.tar.gz backup-1:/data/imports/
```

`sshq` 会连接两台主机，在源主机打开读取器，在目标主机打开写入器，并让字节流经过本地 `sshq` 进程。本地不会创建临时文件。

本机仍然需要能访问两台主机，并拥有两边凭据。目标路径以 `/` 结尾或者是已有目录时，会追加源文件名：

```text
/data/imports/export.tar.gz
```

## 传输引擎

每个远端连接都会先尝试 `SFTP`。`SFTP` 可用时，引擎名是 `sftp`。

在 `POSIX` 类主机上，如果 `SFTP` 不可用，`sshq` 会回退到基于远端 `shell` 的原始字节流。`raw` 引擎使用 `cat` 和临时文件这类简单命令，适合 `BusyBox` 或 `OpenWrt` 这类精简系统。

打开详细输出可以查看选择的引擎：

```bash
sshq -v cp ./config.tar openwrt-1:/tmp/
```

示例输出：

```text
sftp unavailable, using raw stream
transfer engine: raw
```

中继传输中，源端和目标端会分别选择引擎。结果里可能出现 `sftp→raw` 这类混合引擎。

> [!WARNING]
> 对需要 `stdin` 注入的 `Windows` 主机，`raw` 回退不可用。文件传输需要在 `Windows` 的 `OpenSSH` 服务端启用 `SFTP`。

## 路径策略

启用能力策略后，`cp` 会分别检查本地和远端路径是否在白名单范围内：

```bash
sshq policy check prod --remote-path /var/log/app.log
```

- `local_path_whitelist`：限制 `cp` 可以读写的本地目录
- `remote_path_whitelist`：限制 `cp` 可以访问的远端目录

被拦截时返回错误，附带建议的 `policy grant` 命令。白名单配置详见[安全指南](security.md)。

## 控制进度

进度写到标准错误，因此标准输出可以保持为最终结果。使用全局参数 `--no-progress` 关闭进度：

```bash
sshq --no-progress cp ./dist/app.tar.gz web-1:/tmp/
```

这适合只需要最终 `JSON` 结果的 `agent` 或脚本。`--no-progress` 只关闭进度快照；连接消息、回退消息和详细诊断仍然使用标准错误。

## 传输超时

`cp` 是唯一忽略全局 `--timeout` 默认值 `30s` 的命令。传输时长由文件大小和链路速度决定，固定的截止时间起不到超时的作用，只会变成体积上限——在 1.4 MB/s 的链路上，30 秒的上限把传输卡在约 48 MB。

需要上限时显式传入：

```bash
sshq cp --timeout 10m ./backup.tar.gz web-1:/srv/backups/
```

超时返回 `error.code: "timeout"`，目标端的部分临时文件会被清理。

传输卡死只有部分保护。远端在传输途中停止响应时，`--timeout` 帮不上忙：截止时间在数据块之间检查，而卡住的读取永远到不了下一个数据块。走 daemon 时，客户端连续 60 秒收不到任何进展就会放弃，返回 `error.code: "result_indeterminate"`。这时 daemon 那边的传输可能还在跑，重试前先检查远端的状态。走直连（`--no-daemon`，或者 daemon 没有运行）时，`cp` 会一直等下去。挂起会阻塞流水线时，在外层套一层超时：

```bash
timeout 30m sshq cp ./backup.tar.gz web-1:/srv/backups/
```

## 二进制完整性

文件传输复制字节内容，不会对文件内容做编码转换。文本编码转换只适用于命令输出，不适用于 `cp` 传输内容。

需要证明完整性时，使用校验和。

上传并校验：

```bash
sha256sum ./dist/app.tar.gz
sshq cp ./dist/app.tar.gz web-1:/tmp/
sshq web-1 "sha256sum /tmp/app.tar.gz"
```

下载并校验：

```bash
sshq web-1 "sha256sum /tmp/app.tar.gz"
sshq cp web-1:/tmp/app.tar.gz ./downloads/
sha256sum ./downloads/app.tar.gz
```

中继后校验：

```bash
sshq web-1 "sha256sum /data/export.tar.gz"
sshq cp web-1:/data/export.tar.gz backup-1:/data/
sshq backup-1 "sha256sum /data/export.tar.gz"
```

校验和字符串应保持一致。

## 常见模式

部署构建产物：

```bash
sshq cp ./dist/app.tar.gz web-1:/tmp/
sshq web-1 "mkdir -p /srv/app/releases && tar -xzf /tmp/app.tar.gz -C /srv/app/releases"
```

收集日志：

```bash
sshq cp -r web-1:/var/log/myapp ./logs/web-1/
```

把备份复制到备份主机：

```bash
sshq cp web-1:/var/backups/app.sql.gz backup-1:/srv/backups/web-1/
```

在主机之间迁移上传数据：

```bash
sshq cp -r web-1:/srv/app/uploads web-2:/srv/app/
```

把配置包推送到精简路由器：

```bash
sshq cp ./router-config.tar.gz openwrt-1:/tmp/
```
