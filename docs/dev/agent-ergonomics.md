# Agent Ergonomics

`sshq` is built for AI agents as primary callers. Human CLIs optimize for keystrokes and muscle memory; agent CLIs optimize for avoiding wrong world models and wasted round-trips. Review every new command, flag, output field, and error message against these metrics and rules before implementation.

For wire formatting, envelope fields, and exit codes, see [cli-conventions.md](cli-conventions.md).

## Evaluation Metrics

| Metric | Definition | Why it matters for agents |
|---|---|---|
| **Misjudgment rate** | Probability that output leads the agent to a false conclusion | Highest cost: a wrong conclusion cascades into bad follow-up actions |
| **First-try accuracy** | Probability an agent guesses the right invocation without reading docs | Familiar Unix syntax (`cp` ≈ `scp`, `exec` ≈ `ssh`) reduces trial-and-error |
| **Round-trips per task** | Tool calls needed to finish a typical task (e.g., diagnosing a new host) | Every call adds latency, tokens, and failure surface; workflows taking >3 calls are candidates for an aggregate command like `doctor` |
| **Token signal-to-noise** | Share of `stdout`/`stderr` that carries actionable information | Agents ingest all output into context; status noise burns budget and attention |

Priority when metrics conflict: **Misjudgment rate > First-try accuracy > Round-trips per task > Token signal-to-noise**. Prefer one extra round-trip over output that misleads the caller.

## Hard Rules

### R1: Every Command Accepting an Alias Shares One Connection Resolution Path

All commands that accept an SSH alias (`exec`, `probe`, `trust`, `cp`, `doctor`, `cluster`, `tunnel`) must share the same SSH config resolution, ProxyJump expansion, and dialing path (`sshclient.DialTCP`). No command may call bare `net.Dial*` to reach an SSH target. See [connections.md](connections.md#single-tcp-dial-entry-point-dialtcp).

**Why**: Reachability for an alias must stay consistent across commands (except explicit direct mode), otherwise the tool gives the agent contradictory facts about the network (guarded for `probe` and `trust` by `TestProbeTargetForHostPaths/via_proxy` and `TestTrustHostUsesDirectAndProxyPaths/target`).

### R2: Every `error.action` Must Be Executable in the Current State

A command suggested in `error.action` must succeed under the same environment, network path, and preconditions where the error occurred. If executability cannot be guaranteed, downgrade the guidance to descriptive text in `hint` and leave `action` empty rather than suggesting a command that will fail.

**Why**: Agents execute `action` commands verbatim. An action that fails puts the agent into a retry loop and is worse than no action at all.

**Requirement**: `error.action` must only suggest a runnable command when the caller's code path shares preconditions (connection path, permissions, state) with the suggested command. Keep in mind that some policy and disconnect error paths still emit placeholders or generic retry hints — do not copy those patterns into new commands.

### R3: Envelope Shape Separates Tool Failure from Remote Exit Status

In the `sshq/3` envelope ([cli-conventions.md](cli-conventions.md#json-envelope-contract-sshq3)):
- `{"protocol": "sshq/3", "data": ..., "exit_code": N}` means `sshq` completed the remote invocation, received `exit_code`, and captured complete output (non-zero is a legitimate outcome for commands like `grep` or `test -f`). Lost exit status, disconnects, or buffered output exceeding `10 MiB` per stream return an `error` envelope (`result_indeterminate`, exit `2`) instead (see [cli-conventions.md](cli-conventions.md#json-envelope-contract-sshq3)).
- `{"protocol": "sshq/3", "error": {"code": ..., "hint": ..., "action": ...}}` means `sshq` itself failed to complete the operation (process exit `2`).

**Why**: Conflating "tool/transport failed" with "remote command returned non-zero" sends agents down the wrong debugging path.

**Requirement**: Skill documentation must explicitly remind agents to check top-level `exit_code` whenever a `data` envelope is returned for `exec`. Breaking changes to envelope semantics require bumping `output.ProtocolVersion` and updating `schemas/envelope-v3.schema.json`.

### R4: Complex Payloads Belong in Files, Not Quoted CLI Arguments

Anything involving nested quotes, shell variables (`$PSVersionTable`, `$env:*`), or multi-line scripts should go through `--script-file` rather than shell-escaped command-line arguments.

**Why**: Nested quoting is a top source of agent syntax errors, and the local shell silently expands `$` variables before `sshq` ever runs, sending a truncated command to the remote host without raising a local error (silent misjudgment).

```bash
# Wrong: local shell expands $PSVersionTable before sshq sees it
sshq exec win-1 "powershell -Command \"$PSVersionTable.PSVersion\""

# Correct: pass a script file so the CLI only carries a path
sshq exec win-1 --script-file ./diag.ps1 --shell powershell
```

To catch this mistake at runtime, `appendPowerShellVariableHint` (`internal/cli/exec.go`) appends a hint suggesting `--script-file` when a failing PowerShell command reports parser or unset-variable errors.

### R5: Skill Docs Teach Only the Canonical Form

Generated and hand-written files under `skills/sshq/` must show exactly one canonical form per operation (`sshq exec <alias> ...`, always with the subcommand). Do not document the human shorthand (`sshq <alias> "<cmd>"`) in skill docs.

**Why**: Typing subcommands is free for an agent, while offering two forms causes random switching and exposes edge cases such as alias collisions with subcommands and flag placement gaps (root/exec flag parity is locked by `TestRootShortcutAndExecExposeSameExecFlags`, while skill docs stay canonical-only).

**Requirement**: Every line starting with `sshq` inside `skills/sshq/` `bash` code fences is validated against Cobra command/flag/argument parsing by `TestSkillDocumentedCommandsMatchCobraTree` (`internal/cli/docs_contract_test.go`); keep examples executable end-to-end as well, since that test checks CLI parsing rather than runtime execution.

### R6: `stderr` Is Part of the Agent's Context

Outside `--verbose` mode, `stderr` should carry only errors, warnings, and opt-out progress (`--no-progress`). Routine connection diagnostics and status chatter belong behind `--verbose`.

**Why**: Humans skim past status banners; agents pay context tokens for every line of `stderr`. `stdout` purity ([cli-conventions.md](cli-conventions.md#stdout-purity)) protects parsing, while this rule protects signal-to-noise.

## New Command Checklist

Before adding or modifying a command, verify:

- [ ] Syntax aligns with existing Unix/SSH intuition where a precedent exists (e.g., `cp` mirrors `scp` addressing)
- [ ] All alias-accepting paths reuse `sshclient.DialTCP` and unified config/credential resolution (R1)
- [ ] Every `error.action` is runnable in the exact state that produced the error, or downgraded to `hint` (R2)
- [ ] JSON output follows the `sshq/3` envelope contract without misleading fields (R3)
- [ ] Complex inputs have a file channel (R4)
- [ ] `skills/sshq/` teaches only the canonical form and passes `docs_contract_test.go` (R5)
- [ ] Non-verbose `stderr` contains no routine chatter (R6)
- [ ] Common troubleshooting flows do not require unnecessary extra round-trips
