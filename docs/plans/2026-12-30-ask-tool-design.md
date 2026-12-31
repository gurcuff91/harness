# `Ask`: a question with suggested answers

Status: approved by the owner (2026-12-30).

## What it is

The model writes its normal message and, when it needs a decision or a piece of data from the person to continue, calls `Ask(question, options)`. The question is shown under the message with 2 to 4 suggested answers. **Choosing one is optional: any text is an answer.** The answer is an ordinary prompt.

The tool does nothing inside. It delivers the question and **ends the turn**, with no further model call.

## Why a tool and not a tag in the text

Measured with a prototype on v0.147.5, counting well-formed questions:

| | tag `<ask>` | tool `Ask` |
|---|---|---|
| MiniMax-M2.7 | 8/21 | 22/23 |
| claude-haiku-5-5 | 40/40 | 35/40; 20/20 when sent as `AskUserQuestion` |

- The five misses of haiku were the call written as text (`mcp__x__Ask({...})`). On `claude-oauth` the tool therefore travels under Claude Code's own name, `AskUserQuestion`.
- Unneeded questions: tool 0/30, tag 1/31.

## Rules

- `question` is required and `options` has 2 to 4 entries, none empty. Anything else is a tool error: the turn goes on and the model corrects the call.
- Only a successful `Ask` ends the turn. Results of other tools called in the same step are stored as always.
- **At the iteration limit** the summary request offers `Ask` as its only tool, asking for the summary and then a question on how to go on, whose first option is to continue. The summary always comes first: a question asked without it is kept, the summary is requested alone, and the question is shown after it (v0.148.1). If the model does not call it, the summary stands as before. Any other tool the model calls there is not run: it gets an error and answers again, at most twice (found while measuring: MiniMax called `Bash` in 6 of 24 runs).
- **No new event.** Frontends use `tool_call` (`tool_name: "Ask"`, `tool_args: {"question","options"}`), which is also in the history as a tool call. `types.ParseQuestion(args)` applies the tool's own validation, so arguments it accepts are exactly the ones that were asked. In another language: a `tool_result` with `is_error` means the question was not asked.
- `POST /ask` and `PromptAndWait` return text only, so the question (numbered) is appended to it.

## Where it is on

TUI, `serve` and ACP. Not in `-p` (nobody can answer) nor in sub-agents. Opt-in for the SDK: `AgentOptions.EnableAsk`, `harness.AgentWithAsk()`, `enable_ask` over RPC.

## Frontends

| Frontend | How the question looks |
|---|---|
| TUI | question and numbered options, live and in a resumed history |
| ACP (Zed) | the same as message text, not as a tool call (it would be folded away) |
| Telegram | the question with one button per option; pressing it sends that option as the person's message |
| Slack | question and numbered options as text |
| Colleague | question and numbered options at the end of the reply |

A person who reads numbers may answer with one: the model is told so.

### Telegram buttons

- `sendMessage` with an `inline_keyboard`, one button per row. Presses arrive as `callback_query` through the same `getUpdates`.
- **Stateless:** the pressed option is read from the message's own keyboard, so a question survives a restart. `callback_data` (64 bytes at most) carries only the index.
- Only trusted users can press. Anyone else gets a notice and nothing reaches the session.
- After a press the message is edited to show the choice and loses its buttons. A second press of the same question is ignored.
- Long options are cut by the phone's screen, so then the text also lists them numbered.
- If Telegram refuses the keyboard, the question goes as numbered text.

### Why Slack has no buttons

Slack delivers button presses only to a Slack **app** with interactivity enabled (a request URL or Socket Mode). Harness connects as the person's own account over RTM and has no app, so a press would reach nobody.

## Out of scope

Question ids, an `answer` field, knowing whether a question is still open, rejecting a second answer, a "needs you" mark in the session list.
