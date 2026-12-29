# tern-tasks

Background commands for coding agents in [Tern](https://stencil.so/tern), shown
as tabs of one pane beside the agent instead of a split per command.

An agent starts a command with `tern-tasks run`. The command runs detached, its
output goes to a log file, and a Tasks pane opens to the right of the agent's
pane, with one tab per task. Each agent pane gets its own Tasks pane. It closes
once the agent has removed its last task.

The pane is drawn natively through the
[Tern Surface Protocol](https://docs.stencil.so/tern/protocol/index.html), so
it needs no plugin and works the same in Tern on the desktop, on a phone, and
over a remote connection.

## Install

Go 1.26 or later:

```sh
go install github.com/reflog/tern-tasks@latest
```

`tern-tasks` must be on the `PATH` of the shells your agent runs commands in,
and `tern` must be on it too.

## Use

Run these in a Tern pane; tasks belong to the pane in `$TERN_PANE`.

| Command | Does |
| --- | --- |
| `tern-tasks run [--timeout 30m] NAME 'COMMAND'` | Starts `COMMAND` (a bash string) as task `NAME`, opens the Tasks pane if it isn't open, and prints the log path. With `--timeout` the task is stopped once it has run that long (SIGTERM, SIGKILL after 10 s); its status reads `timed out` and its exit status is the signal's (143, or 137 after SIGKILL) |
| `tern-tasks wait [--timeout 600s] NAME` | Waits for `NAME` to exit and exits with its status; 124 when the timeout passes first, 125 when the task was lost |
| `tern-tasks stop NAME` | Sends SIGTERM to the task's process group, then SIGKILL after 10 s |
| `tern-tasks rm [-f] NAME` | Deletes the task's files and its tab (`-f` stops it first) |
| `tern-tasks log NAME` | Prints the log path |
| `tern-tasks ls` | Lists the pane's tasks |

```sh
log=$(tern-tasks run --timeout 15m tests 'go test ./...')
tern-tasks wait --timeout 10m tests
tail -n 50 "$log"
tern-tasks rm tests
```

A task is *lost* when it has no exit status and the process that supervises it
is gone, for example after a reboot.

### The Tasks pane

The selected task's output fills the pane and stays at its newest line until
you scroll up. Under it are the tabs (● running, ✓ exited 0, ✗ failed,
? lost), the task's status and command, and the keys:

| Key | Does |
| --- | --- |
| ← → or 1–9 | Switch tabs |
| `x` | Stop the selected task, after a confirmation |
| `d` | Hide a finished task's tab; its files stay |
| `q` | Close the pane; tasks keep running, and the next `run` opens it again |

## Files

Each pane's tasks live in `${XDG_STATE_HOME:-~/.local/state}/tern-tasks/<pane>/`:
`NAME.log` (stdout and stderr), `NAME.rc` (exit status, written when the task
ends) and `NAME.json` (command, directory, start time, pids).

## Limits

- The pane shows output; you can't type into a task. Its stdin is `/dev/null`.
- A task's stdout is a file, not a terminal, so some programs buffer their
  output or turn colors off. Use `python3 -u`, `stdbuf -oL` or the program's
  own flag.
- macOS and Linux only.

## License

MIT
