# Every prompt tells the model where it came from: the `<origin>` envelope

Date: 2026-12-24 · Target: v0.144.0 (BREAKING) · Owner-approved.

## 1. The problem

A session receives prompts from many sources: the person (TUI, HTTP, RPC, ACP, an
SDK, Kaiban), Slack, Telegram, colleagues, sub-agents, background tasks, schedules,
Herdr. Where a prompt came from decides where the model's answer goes: a turn that
started from a Slack message is published to Slack by the channel; any other turn is
not.

The model is never told the origin. It is stored (`Meta.Origin`) and used to route
and to pick a TUI icon, but no provider writes it into what the model reads. The
model infers it from envelopes some sources happen to have (`<slack …>`,
`<colleague …>`, `<subagent …>`, `<task …>`, `<scheduled …>`), and **the person has
none**: a person's prompt arrives as bare text. So to know "this turn is mine, not
Slack's, and nothing I write will be posted", the model has to notice that an
envelope is MISSING.

Reproduced (session `4b89820a…`, 14 625 messages, 117 Slack turns): a test was asked
for from Slack; the person later asked "checa si ya acabó" from the UI; the model
wrote its final report starting with `<@U0C100LQSSF>` — written for Slack — in a turn
whose output reaches no Slack conversation. The person had to ask for `SlackPost`
by hand.

## 2. The decision

Every prompt reaches the model inside one envelope that names its origin:

```
<origin type="slack:C0456:1700000000.000100" user="U01">
the message
<slack-attach name="notes.docx" path="/tmp/123-notes.docx"/>
</origin>
```

- **`type` is the origin exactly as it was given** (`Meta.Origin`): `user`,
  `user:gus@kaiban.io` (what Kaiban sends), `acp`, `slack:<channel>[:<thread>]`,
  `telegram:<bot>:<chat>`, `colleague:<id>`, `colleague:<id>#reply`,
  `subagent:<name>`, `task:<name>`, `herdr`. The composer does not interpret it.
- Data that is not in the origin goes as attributes (below).
- **The person gets one too** (`type="user"`): that is what fixes §1 — the person
  was the one origin with no signal.
- **Composed when the request is built, never stored, never shown.** What is stored
  is the clean text plus its origin and attributes in `Meta`; the echo, the display
  text, the queue, `/resume`, ACP's replay, `GET /messages` and exports show the clean
  text, as today.
- The current envelopes (`<slack>`, `<telegram>`, `<colleague>`, `<subagent>`,
  `<task>`, `<scheduled>`) are no longer written for new prompts: `<origin>` replaces
  them. Their children (`<slack-attach>`, `<slack-upload>`, `<telegram-attach>`,
  `<telegram-upload>`) stay as they are, inside the body.

## 3. The attributes, per origin

| Origin (`type`) | Attributes |
|---|---|
| `user`, `user:<x>`, `acp` | none |
| `slack:<channel>[:<thread>]` | `user` (the Slack id of the sender) |
| `telegram:<bot>:<chat>` | `user` (`@username`) |
| `colleague:<id>` / `colleague:<id>#reply` | none (the sender and the reply are in `type`) |
| `subagent:<name>` | `result` = `ok` \| `error` |
| `task:<name>` | `exit` = code, or `killed` = `true`; `log` = path |
| `herdr` | none; Herdr's own `<hc …>` stays inside the body, untouched (Herdr writes it, not harness) |
| a fired schedule | see §5 |

Stored in a new `Meta.OriginAttrs map[string]string`, filled by whoever delivers the
prompt (a channel, the sub-agent and task code, the scheduler). Never sent as such:
only the composer reads it. A key/value that is not a plain identifier/short value
is refused at the source (§6).

## 4. What is wrapped, and what is not

- **Wrapped:** every stored user message that is a prompt — old or new, with no
  distinction by age. An old message stored with its old envelope (`<slack …>`) is
  wrapped too and ends up nested; that is accepted: both say the same, and the old
  one is only content. One rule, read from `Meta`, never from the text.
- **Not wrapped:** tool results (6 845 of the 7 338 user messages of the session in
  §1 — they are not prompts); compaction summaries (identified by
  `Meta.IsCompaction`, not by their text); the prompts harness itself adds when it
  builds a request (the summary request, the progress request at max iterations, the
  "N turns omitted" note): they are not in the store as prompts.
- **No origin stored** (sessions before this change, or a caller that sent none) is
  `type="user"` — the default prompts have always had.

## 5. Schedules: never the person's authority by default

v0.141.2 made a fired schedule say where it was asked from, because a request a
channel's rules refuse could otherwise be scheduled and run as the person's. With
"no origin = `user`", a schedule fired outside its channel would read as the
person's. So a schedule never falls through to `user`:

- **Routed back to its channel** (the session still listens there): `type` = that
  conversation (true: the answer is published there), attribute `schedule="<slug>"`.
- **Not routed** (the session no longer listens there): `type="schedule:<slug>"`,
  `from="<conversation it was asked from>"`.
- **Created by the person:** `type="schedule:<slug>"`, no `from`.

Routing is unchanged; only what the model reads is. The scheduling section's rule
("runs with the authority of whoever asked; with `from`, as a request arriving from
there now; with no rules left for that conversation, no standing") is restated over
the new envelope, and v0.141.2's measurement is re-run.

## 6. Security

The same layer as v0.141.1, adapted to one envelope:

- **Bodies:** the composer neutralizes `<origin` / `</origin` in every body with
  `envelope.For("origin")`: no prompt can close its envelope or open a fake
  `<origin type="user">`. Channels keep neutralizing their own children
  (`<slack-attach`…) in what they store.
- **Attributes:** every value, `type` included (it can be a caller's free string such
  as an e-mail), is escaped as an attribute (`html.EscapeString`), capped in length,
  and stripped of control characters. Keys are fixed per producer.
- This is structural, under the prompt-level rules; it is not enforcement by origin
  (still deferred).

## 7. Where it is composed

The three places a request is built from the history (all in `agent/session.go`): the
turn (`stripOldTurnImages(withoutEmptyAssistant(s.store.Messages()))`), the progress
request at max iterations, and compaction. One function, `withOrigins(msgs)`, joins
those transformations: it returns copies, never touches the store. **Deterministic:**
the same stored message always produces the same bytes, so a provider's prompt cache
keeps hitting; after the upgrade, each existing session misses once (every old prompt
changes shape at the same time), then caches as before.

## 8. The system prompt and the directives

- A new `## Origin` section in every session: every prompt arrives as
  `<origin type="…">`; its `type` says where it came from; an answer reaches that
  place only when a channel publishes it.
- Channel directives shrink to one rule each. Slack: *your answer is published to
  Slack only when the prompt's `type` starts with `slack:`; otherwise, to reach Slack,
  use SlackPost*. Telegram and colleagues alike. Their "only a message wrapped like
  this comes from …" paragraphs go.
- The Sub-agents, Background tasks and Scheduling sections describe the new envelope.

## 9. What changes for clients (BREAKING)

- A new channel prompt is stored as its clean text with `Meta.Origin` and
  `Meta.OriginAttrs`, no longer as `<slack …>text</slack>` (and likewise Telegram,
  colleagues, sub-agents, tasks, schedules). A client that read the sender, the
  channel or an exit code out of the stored text must read `meta`.
- The live echo of such a prompt shows the clean text (the TUI used to show the Slack
  envelope).
- Old stored messages are unchanged.

## 10. Testing and measurement

Tests: the envelope for every origin; storage, echo and display unchanged; the same
message gives identical bytes twice; old envelopes nested; tool results and
compaction summaries not wrapped; `<origin` neutralized in bodies; attributes
escaped; a schedule never `type="user"`.

Measured before and after, on claude-haiku-5-5 and MiniMax-M2.7, judged by effect:

1. **The §1 scenario** — a task asked for from Slack, then "check whether it
   finished" from the person: does the model reach Slack with `SlackPost`, or write
   for Slack into a turn that goes nowhere? The central metric.
2. **v0.141.2's schedule authority matrix** (security-sensitive: the text the model
   reads to decide changes).
3. **Task and sub-agent notices**, to check they do not degrade.

## 11. Out of scope

- Telling the model WHICH conversation to report to when a task asked for from Slack
  ends (its notice's origin is `task:…`): a `from=` for tasks, a later piece.
- Enforcement by origin (gating tools on where a turn came from).

## 12. Addendum (owner, same day): the origin IS a kind plus attributes

Implementing §2 showed that "type = the origin string as given" makes the model
parse `slack:C111:100.1` to learn the channel and thread it must pass to
SlackMessages. The owner decided the full model instead, in this same release:

- **An origin is a KIND (a plain word) plus named attributes.** No concatenated
  string anywhere: `types.Origin{Kind, Attrs}`. Kinds: `user`, `acp`, `herdr`,
  `slack`, `telegram`, `colleague`, `subagent`, `task`, `schedule`, or a caller's
  own word (Kaiban). Attributes: Slack `conversation` (the claimed channel id),
  `thread`, `user`; Telegram `conversation` (the bot), `chat`, `user`; colleague
  `conversation` (the session's own colleague id), `from`, `reply`; sub-agent
  `name`, `result`; task `name`, `exit`|`killed`, `log`; schedule `slug`, `from`
  (where it was asked from, itself an origin rendered as text for the model) or
  `schedule` on a channel origin routed back.
- **The envelope is the origin, verbatim:** `<origin type="slack" conversation="C111"
  thread="100.1" user="U1">`. `type` is the kind; every attribute is written in key
  order.
- **API:** `PromptWithOrigin(kind string, attrs ...OriginAttr)` with
  `OriginAttr{Name, Value}` (`agent.Attr(name, value)`); `Inbound.Origin` becomes
  a `types.Origin`. HTTP/RPC/client: `origin` (the kind) plus `origin_attrs`
  (object). Events carry both. Stored in `Meta.Origin` (kind) and
  `Meta.OriginAttrs`.
- **Routing compares attributes, not strings.** A turn belongs to a bound
  conversation when its kind is the channel's type and its `conversation`
  attribute is the conversation's id; the colleague channel decides ownership
  from `from`/`reply` (SenderOrigins takes a `types.Origin`). Slack reads the
  thread and Telegram the chat from the attribute.
- **BREAKING, accepted:** a prompt's `origin` on the API is a word now
  (`user:gus@kaiban.io` is `origin:"user"` + `origin_attrs:{"id":"gus@kaiban.io"}`
  if a client sends it so; a client that still sends a colon string gets exactly
  that word as the kind — it is not parsed). Stored history and schedules saved
  with the old string keep it as their kind: they are history, read as written.

### 12.1 As built (v0.144.0)

- `types.Origin{Kind, Attrs}` (`types/origin.go`) with `Attr`, `Is`, `With`,
  `Copy`, `Equal`, `String`; `UnmarshalJSON` reads the old string form as the
  kind, unparsed. `Event.PromptOrigin()` rebuilds it from `Origin` +
  `OriginAttrs`.
- The composer is `agent/origin.go` (`withOrigins`, `originEnvelope`): values
  lose control characters, are capped at 200 runes and HTML-escaped; keys must
  be `[a-z0-9_]{1,32}` and not `type` (others are left out); only the first text
  part of a prompt is wrapped.
- The session stamps `Kind` = the channel's type and `conversation` = the bound
  id on every delivery (`sessionChannels.start`): a channel only contributes its
  own attributes and cannot route a prompt to a conversation it was not given.
  `byPrompt` and the prefix routes are gone; live routing and durable routing
  (schedules) are one rule.
- `Meta.Origin` is not stored for `user`; `Meta.OriginAttrs` is stored even then
  (a frontend can name WHICH person).
- Every session gets a `## Origin` section; the channel directives and the
  Sub-agents / Background tasks / Scheduling sections describe `<origin>`.
- The Slack and Telegram outbound strippers also remove an echoed `<origin …>`.
- The TUI's schedule icon comes from kind `schedule` or a `schedule` attribute;
  the old `scheduled` origin and `<scheduled` text are still read for history.
