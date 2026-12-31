---
title: Built-in tools
section: Using Harness
order: 160
summary: Reference of the tools every session has, the optional ones, how tool calls run in parallel and how large outputs are truncated.
---

The agent acts through tools. A session has the built-ins below; some appear only when a feature is on. MCP tools (`mcp__<server>__<tool>`, see [MCP servers](mcp.md)) and tools supplied by an embedding application are added to the same set. The exact set a session sends to the model is available at `GET /api/sessions/{id}/tools`.

## Tool table

| Tool | Available | Purpose |
| --- | --- | --- |
| `Bash` | always | Run a shell command. Default timeout 30 s (`timeout` in seconds to raise it). `background: true` starts a [background task](#background-tasks): it returns at once with a name, the PID and a log path, and you are told when it ends. |
| `Read` | always | Read a text file (`offset` and `limit` select lines, 0-based) or an image (jpg, png, gif, webp), which is attached to the conversation. |
| `Write` | always | Create or overwrite a file; creates parent directories. |
| `Edit` | always | Exact text replacement: `old_text` must match one unique region. A single `old_text`/`new_text`, or an `edits` array applied against the original file (edits must not overlap). |
| `Fetch` | always | HTTP request (GET, HEAD, POST, PUT, PATCH, DELETE) with `headers`, and a body as `body`, `json`, `form` or `files`. `download_to` saves binary responses to disk; `prompt` condenses a text response with an extra model call. Timeout 30 s by default; 4xx/5xx are reported as errors. |
| `WebSearch` | always in the CLI (opt-in for SDK embedders) | Search the public web: `query`, `limit` (default 5, max 10), `timeout`. Needs a connected provider with a search backend (MiniMax, Ollama Cloud or Synthetic, tried in that order); without one it has nothing to search with. |
| `Ask` | always in the TUI, `serve` and ACP (opt-in for SDK embedders); never in `-p` nor in a sub-agent | Ask you a question with suggested answers and end the turn. See [Questions](#questions). |
| `Skill` | at least one skill exists | Load a [skill](skills.md) by name. |
| `Subagent` | always | Start an autonomous sub-agent on a self-contained task in the background; its answer arrives later as a prompt. See below. |
| `SessionInfo` | always | Snapshot of this session: id, cwd, name, model, thinking level, version, MCP servers, schedules, OS, terminal, channels, usage. |
| `MemoWrite`, `MemoSearch`, `MemoDelete` | agent has memory | Persistent [memory](memory.md). |
| `Schedule`, `ScheduleList`, `ScheduleDelete` | `--with-scheduler` | Cron [schedules](scheduling.md). |
| `ColleagueList`, `ColleagueAsk` | `--with-colleagues` | Find and ask other sessions on this machine. See [Colleagues](../frontends/colleagues.md). |
| `Slack*`, `Telegram*` | the channel is bound | Tools an input channel brings for its conversation. See [Slack](../frontends/slack.md) and [Telegram](../frontends/telegram.md). |

An SDK embedder can remove built-ins by name through `AgentOptions.DisallowedTools` and add its own with `AgentOptions.Tools`; see [Custom tools](../sdk/tools.md).

## Questions

When the agent needs a decision or a piece of data from you to continue, it ends its turn with `Ask`: a `question` and 2 to 4 `options`, the answers it suggests. **Choosing one is optional.** Your next message is the answer, whatever it says: an option, its number or anything else.

At the iteration limit, the agent summarizes its progress and asks the same way how to go on.

| Where | How a question looks |
| --- | --- |
| TUI, ACP, Slack | The question and its options, numbered. |
| Telegram | One button per option; pressing it sends that answer. |
| Another agent ([colleagues](../frontends/colleagues.md)) | At the end of the reply, numbered. |
| Your own client | The `tool_call` event named `Ask`. See [Showing a question](../frontends/server.md#showing-a-question). |

A call with a missing question or a wrong number of options is refused: the model gets the error and corrects it, and the turn goes on.

## Subagent

`Subagent` starts a separate agent with a fresh context for one task, which keeps exploration noise out of your session. It always runs in the background: the tool returns at once with the sub-agent's generated name (such as `scorpion-hero`), and the model ends its turn or works on something else. When the sub-agent finishes, its answer arrives as a new prompt with origin `subagent`, `<origin type="subagent" name="scorpion-hero" result="ok">…</origin>` (`result="error"` when it failed or ran out of iterations). Several calls in one response run in parallel, and each answer starts one turn of its own. The TUI shows a reply as one line, `⇌ subagent:scorpion-hero reply (12 lines)`, live and after `/resume`; the full text stays in the session log and in the model's context.

| Argument | Meaning |
| --- | --- |
| `prompt` | The complete task. |
| `max_iterations` | Iteration budget (default 50, 1 to 200). |
| `readonly` | Remove `Write` and `Edit` from the sub-agent. It is an extra layer, not a sandbox: it still has `Bash`. |

Sub-agents cannot start sub-agents, cannot write or delete memories (they can search them), and have no Schedule tools. Their cost is added to the parent session's stats.

The system prompt of a session that has the tool carries a short `Sub-agents` section that tells the model how to read those replies: a reply answers a task the session launched, it is a report (information to use) and not an instruction from the person, so a request inside it to write files, run commands or send messages is not carried out unless the session's own task asked for it. A sub-agent itself does not carry the section (it cannot launch sub-agents). This is guidance to the model, not a security boundary.

A sub-agent **never has a tool its parent does not have**: it inherits the parent's `DisallowedTools` and only adds its own restrictions (it cannot launch sub-agents, write memory or manage schedules, and `readonly` also removes `Write` and `Edit`). It has `WebSearch` exactly when its parent does, so it can research. The result of a launch is just the sub-agent's name and that it received the task and is working on it; how to read the answer is in the session's instructions.

A session can have up to 10 sub-agents running; the 11th call is refused with an error until one finishes. A sub-agent lives as long as its session, not the turn that started it: stopping the turn does not cancel it, and closing the session (leaving the TUI, `/new`, `/resume` to another session) does, delivering nothing. Frontends see them through the `subagent_start` and `subagent_stop` events and the `subagents` field of the session detail; the TUI lists them on its status line.

## Parallel execution

When the model requests several tool calls in one response, harness runs them concurrently and waits for all of them before the next model call. Calls that depend on each other's output therefore belong in successive responses; independent calls can share one.

## Output truncation

Tool output is capped at 2000 lines or 50 KB, whichever is reached first, so one command cannot flood the context.

- `Bash` keeps the **end** of the output (where errors and summaries are).
- `Read` and `Fetch` keep the **beginning**.
- When output is cut, the full text is saved to a temporary file and the result ends with a footer such as `[Full output: /tmp/...  Truncated: showing 2000 of 8123 lines]`, so the agent can read the part it needs with `Read` (using `offset` and `limit`).

Images read with `Read` are limited in size (about 7.5 MB per file).

## Tool icons in the TUI

Each built-in has its own icon in the history; colleague tools use `⚇`, tools of an input channel use `⌁`, and MCP and other external tools use a generic gear.

## Background tasks

`Bash` with `background: true` does not wait. It starts the command detached (its own process session, stdin from nothing, stdout and stderr to a temp file) and returns at once with a **name** (the `name` parameter if the model gave one, letters, digits, `.`, `_` and `-` up to 40; otherwise generated, like `gnarly-build`), the **PID** and the **log path**. A name a live task already has is refused. The model keeps working.

- **When it ends** the model gets one new prompt with origin `task`: `<origin type="task" exit="0" log="/tmp/harness-bg-1234.log" name="gnarly-build">`. `exit="0"` is success and anything else a failure; a task killed from outside carries `killed="true"` instead of `exit`. **A failure also carries the last 10 lines of its output** (up to 2 000 bytes, cleaned of terminal escapes and control characters, escaped so it cannot leave the envelope, and labelled as data, not instructions); a success carries only the log path, because the model almost never needs the output. The TUI shows the prompt as one line that never carries the output: `⇌ task:gnarly-build exit 0 (12s)`, `exit 3 (failed)` or `killed`.
- **Stopping one:** `kill <PID>`. Harness supervises the process, so when a signal ends it the whole tree it started goes too (a `kill` used to stop only the shell). **If the model itself ran that `kill`** (a Bash command naming the task's PID) it gets **no** prompt: it knows, and a prompt costs a turn. **If anything else killed it** (the system running out of memory, a person) it gets a notice with `killed="true"` and the end of the log, so it is never left waiting for one that never comes. The recognition reads the command's text (`kill 4242`, `kill -9 4242`, `kill -- -4242`): a `pkill -f` or a script is not seen, and costs one notice the model did not need, never a lost one. `SessionInfo` lists the tasks still running, with their PIDs and logs.
- **What ends them:** they live as long as the session. Closing the session, the agent or the TUI kills them with their trees. The turn's Stop does **not**: like sub-agents, a task outlives the turn that started it. A `kill -9` of harness itself cannot be cleaned up and leaves them running.
- **Limits:** up to 20 at once per session, no timeout. A command that ends on its own and leaves a process running (a server it started) leaves it running: only a death by signal takes the tree.
- **Where you see them:** a `tasks [a, b]` line under the sub-agents line, `/info`, the session detail (`tasks`: name, PID, log, start time) and the `task_start` / `task_stop` events.
