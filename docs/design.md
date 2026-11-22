# How bareloop works

[README.md](../README.md) covers what the program is, how to build it and how to drive it. This is the
other half: the decisions, the invariants they leave in the code, and the concrete failures each rule
came from. Read it before changing the loop, the assembler or compaction.

Compaction has a contract of its own -
[`compact-logic.md`](compact-logic.md) - and where this file
summarises it, that file is the authority.

## Layout

| path | what lives there |
|---|---|
| `internal/ir` | the entry tree: entries, kinds, roles, usage, the path from the tip, effective (post-compaction) entries |
| `internal/store` | the append-only JSONL log and the index beside it: entries, the tip, patches, deletes, replay, one row per record |
| `internal/asm` | the **only** place that turns entries into a provider payload, plus per-message sizes |
| `internal/llm` | one OpenAI-compatible provider with usage parsing for OpenAI, llama.cpp and Ollama |
| `internal/mcp` | JSON-RPC 2.0, stdio and streamable-HTTP transports, both protocol eras |
| `internal/compact` | compaction: parameters, triggers, the cut, the summary request, the gate, the replay plan |
| `internal/agent` | sessions, the manager, the loop, tool execution, compaction commits, `n_ctx` resolution |
| `internal/server` | the JSON API, the websocket stream, the SSE fallback, the static UI |
| `web` | the UI: HTML, CSS, ES modules, no build step |
| `cmd/bareloopd` | the server |
| `cmd/llmmock` | a fake OpenAI-compatible server, for testing |
| `cmd/mcpstub` | a fake MCP server (both eras, both transports), for testing |

Two boundaries are load-bearing: only `internal/asm` turns entries into a request (so `payload` is the real
request, not a re-derivation of it), and only `internal/ir` knows what the current path is (so compaction
never deletes anything - it appends and moves the tip).

## Session identity

The session **id is its directory name**: `data/test-1/` *is* session `test-1`, and the `"id"` field
inside `data/test-1/config.json` is a copy of that name, nothing more. Whenever a session is loaded
the two are compared, and a file that disagrees is reported and rewritten:

```text
session "test-1": config.json says id "test"; the directory name wins, rewriting config.json
```

Nothing else is allowed to re-home a session - the log path, the session list, `PATCH` and `DELETE`
all work from the directory. The reason is concrete: a directory whose config carried another
session's id became that session, so messages typed into one were appended to the other's log while
its own `log.jsonl` was never read.

An id is a directory name, so it is validated on the way in: lowercase `a-z 0-9 . _ -`, at most 64
characters, no `..`. Lowercase is not cosmetics: directory names are case-insensitive on Windows and
macOS, so with case folded away two sessions cannot differ only in how they are spelled, which is what
lets the filesystem itself guarantee uniqueness. `POST /api/sessions` requires an id and answers **400**
without one (it used to invent `s<timestamp>`, which left a session nobody asked for in the data
directory); creating over an existing directory is a **409**, and `DELETE` refuses an id that is not a
valid name. The last gate is `filepath.IsLocal`, the standard library's own answer to "is this a name a
directory can have": on Windows it rejects `con`, `nul`, `com1` and trailing dots, and everywhere it
rejects separators. Its rules belong to the running system, so a `data/` prepared on Linux can still
hold a name that Windows would refuse. The API still refuses to guess, but the UI will: it suggests an
id (`quiet-otter-1f3`) when the dialog opens, offers another on request, folds what you type into
lowercase, and makes one up if you clear the field - because the person pressing create asked for it, in
front of them. The id is not the label you see either: `name` is free-form, so spaces and non-ASCII text
belong there.

## What is on disk

A session is one directory of `data/`, and everything in it is one of three files:

| file | who writes it | what it is |
|---|---|---|
| `config.json` | `PATCH`, and every start | the session's settings; its `"id"` field is a copy of the directory name |
| `log.jsonl` | the loop, one line per record | the truth: `entry`, `tip`, `patch` and `delete` records, one hand-written JSON object per line |
| `log.idx` | derived, at every read | one fixed 24-byte row per record of the log, in the same order: what it was, where it lies, how long it is, when it was |

`log.jsonl` is the only one of the three that has to survive. It is append-only, one record per line, and a
commit is one line: "create the entry" and "move the path tip" are the same write, so a crash leaves both or
neither and a torn last line is ignored. A patch rewrites an entry by appending a newer record about the same
id; a delete appends a record and re-parents at read time. Nothing is edited in place, which is why an old
log still replays and why "what happened" is answerable from the file alone.

`log.idx` is what turns "read the log" into "read the part you asked for". To show a session at all, the log
used to be read from its first line and every entry kept in RAM. The rows are not a copy of the tree - a
patch moves the offset and length of one row and touches nothing else, a delete leaves its row exactly where
it was - which is what lets a row be appended in the same breath as the record it describes. Reading one
entry, or one page of a transcript, is a read at an address the rows hand over. Listing sessions costs one
pass over the rows and none over the log: a session that nothing has opened still has its numbers, because
they are the cheapest thing the rows say.

An index is never an authority, and three rules keep it that way:

- **A log write is never lost for want of an index row.** The record goes into `log.jsonl` first. If the row
  cannot be written the index is dropped - once, out loud, and with the reason kept to be asked about - and
  the log goes on taking writes.
- **The rows are checked, and a disagreement is not argued with.** The header carries a SHA-256 of exactly
  the log bytes the rows describe, and the rows read out of the file are compared with the rows just derived
  from the log. What that costs is one line in the daemon log and a rebuild.
- **Nothing rebuilt from it is trusted for long.** Every read of a log derives the rows again and compares
  them with the file's, so a session that is opened has its index contradicted or confirmed in the same
  breath. The one place the file is read as an answer is the list of sessions, which asks only what a session
  adds up to - a number beside a session nobody has opened, where a wrong answer is answered by opening it.
  What is still never read out of an index is a transcript: believing an address far enough to fetch an entry
  means believing the digest, and that is a decision the reader of a page gets to make.

One consequence is worth knowing before a log is edited by hand: a row names an entry by its id read as a
number, so a `log.jsonl` whose ids were written by hand (`"root"`, `"leaf"`) still replays and still shows
its transcript - it only never gets an index file.

## The context window

`llm.nCtx` is a **ceiling you set, not a fact about the server**. The effective window is the smaller of
the two numbers that exist:

| config | server | used | why |
|---|---|---|---|
| not set | reports 40960 | 40960 | the server knows best |
| 16384 | 40960 | 16384 | you are deliberately spending less of the window |
| 262144 | 40960 | 40960 | more than the server has cannot be honoured: it would only be refused |
| 262144 | silent | 262144 | nothing to ask |
| not set | silent | unknown | compaction and the fit check stay off until you fill it in (Settings → `n_ctx`) |

The server is asked at exactly two moments: once before a session sends anything, and once when the
provider refused a request for being too large (which may mean the window was made smaller while the
session was idle). Probing on a timer would move the window under a session that is merely between two
turns for a reason nobody can act on. `/props`, `/model` and `/models` are tried in that order (llama.cpp,
vLLM, Ollama and LM Studio publish it under one of `n_ctx`, `max_context`, `context_length`,
`max_model_len`). **A probed number is never written back to config**, so moving to a server with a
different window needs no config edit; `status.nCtx` is the number in use, and `nCtxConfig` /
`nCtxSource` say where it came from.

A session that outgrows the window is repaired rather than stuck: the provider refuses the request, the
window is probed again, the oversized region is compacted — replayed round by round if it is several
windows deep — and the run stops with
`the context was compacted, please send again` - the next message is answered normally. **Refusing one
request is the accepted design**, not a bug to pre-empt: until a request has been measured or refused
there is no real number to split on, and splitting on a character estimate would compact a session the
provider would have accepted. Nothing is guessed while `n_ctx` is unknown — and nothing refuses a send on a token estimate either. The
pre-send fit check that did (`guardFit`, at 98% of the window) was scar tissue from the cap that had been
built backwards, and it is gone: an over-window request now meets the provider's own 400, which is the same
signal with a better source. The only pre-send check left is the body wall below, and the difference is that
it measures something the provider prices exactly — bytes written — rather than tokens estimated.

Two consequences worth knowing when you read the code: `force` overrides a *measurement* - a forced
compaction ignores a trigger number that is known to be stale - but never a *policy*, so with `compact.auto:
false` or `compact.inLoop: false` the rescue still declines to compact and says which switch to turn on; and right after a compaction
`status.contextUsed` reports `0` / `contextKnown: false` until the next successful turn, because there is
no measurement yet and pretending otherwise would drive the trigger off a guess.

## The body wall (413)

The window is not the only ceiling. `llm.maxRequestBodyBytes` bounds the **bytes** of a request, and a
server that hits it answers `413` before it has read a single token — so no prompt count, nobody's
estimate, predicts the refusal, and the repair is a different arithmetic. 32 MiB of screenshot is 32 MiB
however few tokens the text around it is worth.

The effective ceiling is the same expression as the window's — the smaller of the values that exist:
config when it is the only number, a refusal when it was lower (a body the server sent back is
evidence, and honouring a claim over it means tripping the same wall again and again). It is runtime
state: never written back to config, and forgotten when the endpoint changes, because a wall measured
against one server says nothing about the next.

What the number is used for is the one request that has to survive: the summary. It reads the whole
path, which makes it about as big as the conversation nobody can send — so before this, an oversized
session could not be rescued, because the rescue request was refused too. The question is now cut to
fit **before** it goes out, from the near end: the summariser stops being shown the newest entries
rather than the oldest, because `asked` is a prefix and a prefix is what the cache affinity rests on —
and because those newest entries are the kept tail, which survives the compaction verbatim anyway. The
floor is the cut: a summariser may read less of the path than the round replaces, but not less than
the region it is writing down.

And a request measured over the wall with nothing left to cut is **not sent**. The size is known
exactly, so three attempts would be three uploads of the same refused bytes; the round ends with both
numbers in its skip reason instead (`the narrowest summary this round can ask is 13.2 KiB and this
endpoint takes 8.0 KiB: raise llm.maxRequestBodyBytes…`).

The turn's own request is handled from the other two ends. A `413` that did happen is a **measurement**:
the transport knows exactly how many bytes it wrote, so the refusal moves the ceiling on the spot, and the
loop turns the dead end into a sentence with numbers in it (`request body (119.4 MiB) is over this
endpoint's limit…`) rather than a run that cannot start. And a request already over the wall is not
uploaded in order to find out: the pre-send check (`guardBody`) compares the path's wire estimate plus
the measured skeleton against the ceiling and spends one forced compaction while there is still something
to win. It acts at ninety percent of the wall, for two reasons that were seen in one sentence: the estimate
reads low (0.001% on a path of nothing but images, several percent once tool results start quoting text),
and a refusal sets the ceiling to the size it refused — which is a size the endpoint has already sent back.
A bare comparison therefore lets the same-shaped request estimate a few bytes under a ceiling it is going
to breach, upload it, and be refused again with the guard never once firing. It stops there — it does not
refuse the send. That ruler is an estimate, and an estimate is trusted
with *where to cut*, not with *whether it fits*; refusing on a residual of 8% would invent a way for a
session to fail at a size it could have shipped, to save one round trip.

The ceiling is a bound on where the cut lands as well as on whether the send happens — and which ruler
bounds it depends on how the ceiling was arrived at. The two rulers disagree about images by two orders
of magnitude — an entry is a few hundred tokens and several megabytes — so a path of screenshots sits
inside a twentieth-of-the-window token budget while weighing twice the ceiling, and a plan priced by
tokens alone replaces two entries, sends 117 MiB anyway, and is refused again.

While the wall is **predicted** — by the pre-send guard, and by every round the window starts — bytes
only veto: they raise the floor under the cut and never the roof over it, because there the byte count is
a guess about a number nobody has measured, and the rule about guesses applies.

Once the wall is **measured**, that round pays in its own currency. A refusal is the endpoint answering
in the unit the payload is counted in, so the kept tail is capped at `keepBudget%` of what the path
actually weighs rather than of the window: keep a fifth of what you have, not as much as the ceiling
happens to admit. The point is margin. The shallowest position a wall will fit is a cut with no headroom
in it — the next turn grows and trips the same refusal — while the byte cap cuts once and lands clear,
which is what the resend budget is for. Nothing else moves: the phases still prefer a user boundary, the
floors a user set still outrank the cap, and when `minKeptMessages` asks for a tail the cap cannot hold
the round says so rather than quietly widening it. `Plan` carries both readings (`wireBudget`,
`keptWire`) and the log names the currency in use ("this round sizes the kept tail in bytes — 21.5 MiB of
the 107.5 MiB the path weighs"), because the same numbers mean opposite things under the two rulers.

**Where a size comes from.** A server counts one request, never one message, so a message's own cost is
only ever a difference: the prompt of the next counted request, less the answer in between, less the
prompt before. `asm.Stamp` walks the path in the order the requests were actually made, does that
subtraction once per entry, and keeps the result on the entry in memory — never in the log, because it is
computable from the counts that are, and a stored copy would be a second truth that goes stale when the
bytes underneath it change. Three kinds of number therefore appear in a size table, and they are not
interchangeable: what was **counted** (an entry that has been on the wire), an **estimate** at bytes over
four (an entry no request has carried yet, which is why the huge message that just arrived is never priced
at nothing), and the **head** — the system prompt and the tool schemas, which sit inside the first
request's prompt and belong to no entry, so the code that can see both hands that one estimate in.
A difference is a fact about one message rather than about the conversation in front of it, which is what
lets the numbers outlive a compaction: the entries the summary replaced were what made the difference
measurable, and they are still in the log, so the messages that survived keep the cost that was counted
for them. A summary prices itself from what the summariser was charged for, recorded on the compaction,
and no subtraction is ever taken across that record — the request after it was counted against a payload
the earlier ones never formed.

## Catching up: compaction replayed

Compaction triggers the moment a context crosses its line — but a conversation can arrive at that line
many messages deep: a paste that doubles a turn, a session left running while nobody looked. The answer
is to replay the moments that never happened: cut the path at the entry whose size first pushes its
estimate past `n_ctx × threshold%`, run one ordinary compaction on that prefix, and repeat on the path
that results — `[cmp0?, ...msgX] → cmp1`, then `[cmp1, kept..., ...msgY] → cmp2` — until the estimate of
the whole path is inside the line again. Each round commits one entry and pays for its own summariser
calls; the bill of a catch-up is the sum of its rounds, never a re-count of them. A conversation that
tipped once runs one round, and the loop is invisible — the same floors, acceptance, retries and gate
bind every round as if it were the only one.

What a round asks about is the payload bytes up to its cut — the bytes the loop sent, so a warm provider
reads its own cache — and when those bytes cannot carry the question (a payload whose ids do not describe
its messages, or a region still larger than the window when cut from them) it goes out as one flat
transcript instead. A message too large to fit even on its own is read at its beginning and its end, and
the summary is told that its middle was omitted, so that it does not invent one.

```
summaryCap = n_ctx × summaryCap% / 100   // one round's summary max_tokens, and what its answer is graded against
trigger    = n_ctx × threshold% / 100    // the line a round tips over, and the ceiling of its planning path
```

Every cut lands on a legal boundary (a `user` or `assistant` message, never a tool call or a tool
result), and round boundaries are chosen from the measured per-message sizes, not from a character
count. Which mode actually ran is written into the compaction entry's meta, because the log line is not
the durable record.

## Compaction in one paragraph

The path is the truth and exactly one assembler decides what leaves the process. A trigger is
`contextUsed > n_ctx × threshold%`, where `contextUsed` is the reported usage of the last completed turn
plus a token count of everything appended since. That appended term is nothing at all in the ordinary case
— the trigger runs the moment an answer finishes, before the next message is even read, so the number is
purely the provider's — and it is exactly one thing otherwise: the tool result this loop still has to send.
The estimate exists to weigh what must go out, not to predict a wall, and nothing refuses a send on it.
Two percentages of the window decide the shape:
`keepBudget%` says how much raw history the kept tail must REACH, and `summaryCap%` says how much room the
summary itself may take — which is also `max_tokens` of the request that writes it, one number doing both
jobs — two independent settings answering two questions, how much raw history to keep and
how short the summariser must write. (The tail used to be `(threshold% - the summary cap%)`, and tightening
the summary silently resized it.)
`keepBudget%` is a demand, not a ceiling: the search takes the deepest legal cut whose tail still reaches
it, so the tail rounds OUTWARD past the budget rather than collapsing below it. What bounds a demand is
reach, not permission — the tail is never asked for more than (a) what still leaves a region worth a
summary call (`minSummarizeTokens`) or (b) what the transport can carry, when a byte wall is in force. So a
tail of 0 is a legal answer in exactly two cases: nothing was demanded (`keepBudget: 0` with
`minKeptMessages: 0`), or that reach left nothing to keep. It is NOT the answer to "the newest message is
bigger than the budget" — that collapse used to hand the model a summary with no question in it, and it is
the reason the percentage was cut out in token units at all. `minKeptUserTurns` cannot veto such a cut (it constrains turn boundaries, and a
cut floored by `minKeptMessages` has no turn boundary to constrain). A cut is reported as split when
it is not a user-message span boundary: phase 2 of the search *moves* the cut rather than relabelling
one, so a cut that still lands on a `user` message is an ordinary boundary even though phase 1 refused
it. The two ways a compaction can refuse are kept apart because they point at different knobs — a
whole path smaller than `minSummarizeTokens` names that parameter, while a path that is large enough
but has no boundary satisfying the floors says that instead. One rule covers every parameter: a 0 or a
negative on a percentage or on `minSummarizeTokens` falls back to its default, while 0 on either floor
(`minKeptMessages`, `minKeptUserTurns`) means "no floor", 0 on `keepBudget` means "keep nothing but
the summary", and only negatives clamp to that 0. The cut never
lands inside a tool span or before a tool result. Everything above it is summarised by a request
whose prefix is
byte-identical to the last payload actually sent, so the provider's prompt cache survives. The commit
writes the boundary entry and moves the tip in one log record; the old branch stays intact, so any
compaction can be undone by moving the tip back. Acceptance is size-based (with one retry and then a
three-option gate), failures fall open, and the summary enters the payload as one `user` message with a
fixed marker prefix. `Inspect` shows the exact numbers the decisions were made from.

**A summary belongs to the session, not to whoever asked for it.** The manual trigger runs on a context of its
own, because nothing it produces depends on the caller still being there: a closed tab and a proxy that gave up
waiting are not a change of mind. While it runs it is announced - the phase says `compacting`, so status shows
it and the composer offers the square - and the path is held for the duration, for a reason that is not the one
behind the other two holding moments (*Three moments for a message* in `README.md`): the entry about to be
appended **is** the boundary, and the plan for it was made from a path without the new message in it. So a send
meanwhile waits in memory, and is appended behind the boundary the moment the summary lands; the run that
message earns is what answers it. `Stop` is the only hand on one, and stopping it commits nothing: the summary
is one entry written at the end or nothing written at all, so the path is still the one it was and the next
compaction starts from scratch. Every summary is cancellable by somebody, and every one is asked one last
time at the commit: the loop's own - including the forced compaction the pre-send fit check runs, which used
to run on a context of nobody's - dies with the run, and a manual one with `Stop`. An interrupt is refused for
the duration, and it is the only place the bolt does
not get what it wants: an interrupt aborts a generation so a new message can be answered, and a summary has
neither a generation to abort - it writes nothing until it finishes - nor an answer owed to anything. The error
names `/stop`, and after it the interrupt works. The three-option gate waits on that same context, so a card
nobody is left to answer is a `skip` - which is what its own timeout had already decided.

## What is actually sent

`GET /api/session/{id}/inspect` answers the size question (per-message tokens, budget, plan, tool list)
and also returns the `system` head verbatim; `GET /api/session/{id}/payload` answers the content question
with the exact body of the next request - `{system, messages, tools}`, the same `[]Message` values the
provider receives. The inspect panel shows both (`payload as sent`), so no part of the prompt is hidden
behind a byte count.

Every request also leaves one line in the process log:

```
turn 3: 14 messages + system prompt (287 bytes), 9 tools, 41233 bytes
```

and `BARELOOP_PAYLOAD_DUMP=1` appends the whole body as JSON after it - large, and only worth turning on
while debugging. Use it whenever the model behaves oddly: it settles in one line whether something other
than the user's own words is steering the answer.

Language and script are not free. The assembler sends no text of its own (there is not a single non-ASCII
string in the Go code or the UI), so the model answers in whatever it was trained to prefer unless the
system prompt says otherwise - which is how a Traditional Chinese question comes back in Simplified.
`defaults.systemPrompt` in `config.example.json` pins both: same language, same script, no unrequested
switching.

## When a request fails

A provider error is retried at most twice, and only where a retry can plausibly help: a transport failure
(the request never got an answer), 429, and the 5xx family. A 400/401/403/413/422 is an answer about the
request itself and will be identical forever, so it is not retried at all - except that a 400 saying the
request does not fit the window starts the recovery above.

Either way, **the turn ends with an entry**. If nothing ever came back, the loop commits an assistant
message that says so -

    [generation failed: llm: 500 Internal Server Error: {"error": …}]

- and the UI draws it as a failure rather than as an answer. That commit is not decoration: the loop
owes an answer exactly while the path ends with a user or a tool message, so committing nothing leaves it
owing one forever. A provider that answers 500 reliably then produces a storm - one identical request per
round, each with a payload line and an error event, forever. As the belt to those braces, a round that
committed nothing stops the run instead of starting another round.

That entry is written for a person, and it is not replayed to the model: `ir.Entry.Notice` marks it, and
the assembler keeps a notice off the wire while it stays on the path. "118.4 MiB sent, 12 tools" is our
report about a body the provider never read, so handing it back credits the model with a sentence it
never said - and it does so in the one request where the conversation should have been unchanged, the
retry. The exception is deliberate: a stream that died *after* producing words leaves those words in the
conversation, because half a sentence the model said is still something the model said.

What was sent rides along with the failure, because it is the one thing that cannot be reconstructed later:
a provider that refuses a body usually says nothing about it — llama.cpp answers a body over its HTTP
layer's size cap with an empty one, a proxy with HTML — and the next turn is a different payload. So every
non-2xx carries the message count and the size of the finished body (images base64 by then, structured caps
applied, `extra` merged in), and the turn adds the entries that payload was assembled from:

    [generation failed: llm: 413 Request Entity Too Large: (empty body) [142 msgs, 118.4 MiB sent, 12 tools]
                         [entries 0000003–0000146 (141) +system]]

An id range rather than the ids, because a payload is the path or a window onto it and the range is the thing
a person opens in the transcript. The summariser's own request gets the first half (it is assembled from a
cut of the path whose range the compaction lines already report around it).

### A certificate nobody trusts

An https endpoint whose certificate the system trust store cannot check — a llama.cpp box with a
self-signed certificate, an MCP server under a private CA — fails as a transport error, which means it is
retried twice like a dropped connection and then lands in the transcript as a failed entry saying
`x509: certificate signed by unknown authority`. Two fields answer for it, `insecureTLS` and `caFile`, on
the llm endpoint and on any MCP entry with a `url`
([README](../README.md#reaching-an-endpoint-no-trust-store-knows)); three rules are what keep them honest:

- they are **mutually exclusive**, and both are checked where the config is written rather than on the
  first request that needed them: a `caFile` that cannot be read, or that holds no certificate, fails the
  save while the session is still in front of whoever typed the path;
- there is **no fallback to the system trust store** when a `caFile` cannot be used, because the endpoint
  that needs one is precisely the one the system store cannot verify — a fallback would turn a wrong path
  into a session that looks healthy over a connection nobody checks;
- a policy where it can mean nothing — a plain `http` endpoint, or a `stdio` server with no connection to
  verify — is refused rather than stored, because a line in a config that does nothing is a line someone
  will later read as a guarantee.

`internal/tlsconf` is the only place that turns those fields into a transport, and it returns a transport or
an error: the two packages that reach the network (`internal/llm`, `internal/mcp`) may not import each other,
so a third one holds the rule. A policy is part of the identity of an endpoint (`llm.Config.Same`,
`mcp.Config.Identity`),
so changing one rebuilds the provider or reconnects the server, while a patch that merely spells out the
default does neither. Whatever it decides is said once when a session opens and once when its endpoints
move, because a connection that is being impersonated looks exactly like one that is not.

A proxy is the other reason an endpoint is unreachable, and it is configured twice on purpose: once for a
session and once for an endpoint ([README](../README.md#reaching-an-endpoint-through-a-proxy)). The nearer
answer wins and the inheritance is one hop deep, because chaining proxies raises a question — which one wraps
which — that nobody here has answered yet, and a half-implemented order is worse than none. What is worth
keeping in mind is where the answer is computed: `internal/agent/proxy.go` resolves it onto a **copy** of the
endpoint when a provider is built or a server connected, and never writes it back. An inherited value that
reached `data/<id>/config.json` would reach `GET /config` too, and a settings page that PATCHes the config it
cached would hand the daemon its own inheritance back as something the user typed — the pricing block taught
this project that lesson twice (§2.13). So the stored config keeps saying only what was configured, the log
line says which proxy is actually in force with any credential masked, and an address that cannot be parsed
fails the save rather than becoming a direct connection.

## Images

An attached image is stored in the log as base64 and goes on the wire as an `image_url` part with the
message's own text next to it: an attachment does not replace what you typed, and a tool result keeps its
text beside its screenshot.

Whether a server can see at all is one request away: llama.cpp's `/props` answers with
`{"modalities": {"vision": true, …}}`, and `false` there means no projector is loaded. A text-only server
- a plain GGUF with nothing attached - has to parse the part anyway, and the base64 is charged to the
context whether anyone looks at it or not. For those, `"asm": {"sendImages": false}`: the payload then
carries one line instead of the bytes,

    [attached image4.png (image/png, ~184 KiB) is in this conversation but its pixels were NOT
    sent to you: this session sends text only. You cannot see it, so do not describe it and do
    not guess what it shows - say that you cannot see the image and ask the user …]

which is worded as an instruction because the polite version does not work: a note that only mentions that
a picture was in the conversation gets answered with an invention. In a real session a model produced a
confident four-point description of an image it had never received, and its own reasoning channel said
why - "the prompt says the image was not sent … but since I am a multimodal model, I can actually see the
image". If `sendImages` is off, the only honest answer is "I cannot see it".

The UI always shows the real image, and an attachment stored as a reference rather than as bytes is shown
as that reference: a path is more use than a broken image icon.

## MCP notes

`2026-07-28` is stateless: no `initialize`, every request carries its identity in `params._meta`,
`server/discover` is the only discovery probe, `resultType` marks a final result, and multi round-trip
requests (a tool that needs input) replace server-initiated requests. The client probes `server/discover`
and falls back to the `2025-11-25` `initialize` handshake when a server does not know it.
`x-mcp-header` schema properties are mirrored into `Mcp-Param-*` HTTP headers, and an answered input
request is retried under a **new** JSON-RPC id.

A tool call whose server asks for input raises an elicitation request in the UI (the same dialog serves
legacy server-initiated `elicitation/create` requests).

### Where a stdio server is started

`command` and `dir` are handed to `exec.Command` as they stand, so both are resolved the way the
operating system resolves anything a process asks for — against **the working directory `bareloopd` was
started in**, which is not where `data/` lives and not something `mcp[]` can adjust. Concretely: a
`command` containing a slash (`./bin/mcpstub`) is found relative to the daemon's cwd, a `command` without
one goes through `PATH`, and a child whose `dir` is empty inherits that same directory. An absolute path
in both fields is the only configuration that does not depend on how the daemon was launched.

The other half is how many times it is started: MCP registries are **per session**, and every `data/<id>/`
directory is opened at startup. The same stdio entry written into three session configs is three child
processes, each with its own tools/list cache.

### What a stdio server inherits

The child's environment is built from three named layers — the platform base set, `envPassthrough` (names resolved
against the daemon's own environment at spawn, only the names ever reaching disk) and `env` (literal lines) — and
nothing is inherited wholesale
([the user-facing shape](../README.md#the-environment-a-stdio-server-starts-with), `internal/mcp/env.go` the code).
The reason is a property of how this daemon stores secrets: `${VAR}` in `config.json` expands at load time, so the
provider keys live in the process environment and nowhere else, while every stdio server is third-party code with a
stdout and a network. Passthrough exists as its own layer rather than as the same variable written into `env` with
`${VAR}` because an expanded value lands in `data/<id>/config.json` and comes back from `GET /api/session/{id}`
verbatim; a name keeps the value in the child's environment only. `envBase: false` drops the base set as well, and
since what a process runs with is part of what it is, all three fields belong to the server's **Identity** —
changing one restarts the child, like a changed url.

### Who is allowed to decide the server set

The same logic that freezes a server's environment wants the server *list* frozen one level up: a session — or
anything that can reach the API — naming a new stdio entry is a new program spawned on this machine, which is a
machine decision no conversation should get to make. `mcpLock` in `config.json` says so where the writes happen
(`Manager.create` and `Session.UpdateConfig`), and the design question was what one comparison to reuse. The
answer is the server's `Identity()` with the enabled bit pressed flat: Identity already means *everything about
this entry that would mean reconnecting it*, so the lock and the reconnect logic can be shown by construction
never to disagree about what a server is — and the tool-policy fields, deliberately outside Identity, fall free
of the lock for the same reason they fall free of a reconnect. A settings save that re-sends the list it read
therefore passes on the same equality that keeps it from reconnecting anything, and the list is compared itemwise
in order, because the order is what the tool registry walks.

The rest follows from aiming the lock at writes and nothing else: sessions already on disk are never audited
(changing one is stop-and-edit, like every other hand edit), a fork carries its source's servers because the copy
introduces nothing the daemon did not already host — the one internal `Create` exempted, by asking *where the list
came from* rather than what it says — and `config.json` itself, the trust root the lock is defined in, answers to
nothing it defines. A refusal leaves the everyday untouched: toggle, tool switches and prefix keep working, which
is what keeps the lock something an operator leaves on.

### What a tool result is stored as

A result's `content` blocks become the entry's `content` and its image `parts`; `structuredContent` goes
into the entry's own `structuredContent` field, byte for byte, never pasted into the text. Whether the
model sees it is decided per session and per server **while assembling**, which is what lets the decision
be changed later without rewriting `data/<id>/log.jsonl`
([the four words](../README.md#structured-content-in-four-words)). `outputSchema` is parsed and travels
with the tool definition; nothing here re-validates a result against it — the server is the one that
promised, and bareloop stores what it answered.

How much of that field a session is willing to put in front of the model is the other half of the same
decision, taken at the same moment: `structuredMaxBytes`, 16 384 bytes by default, applied on the way
out. What survives is the document's **beginning** rather than a clip of its ends, because a prefix of
the same JSON is byte-identical across every rebuild of a session, while a head-plus-tail clip changes
which bytes are shown every time a budget moves — the difference between a capped result that costs the
prompt cache nothing after its first turn and one that costs a fresh prefill on every turn. What follows
the fragment reports how much was shown, how much there was, and that the piece will not parse: a
truncation the model cannot see is answered with an invention, which is the same lesson `imageNote`
carries for an image whose pixels were never sent.

The estimate has to be handed the same number, or the ceiling is a trap worse than the overflow it
prevents. A message that has never been part of a request is priced at bytes over four, and a tool result
is by construction in that set for as long as it is the newest thing on the path; `status.contextKnown` is
a memory-only fact that a restart clears, so the first send after a restart has nothing but those
estimates for the fit check to refuse with. Ten megabytes priced as ten megabytes is two and a half
million tokens on that ruler, no window holds that, and the session would answer `context will not fit`
to everything it was asked for the rest of its life over a payload of 16 384 bytes. So
`Estimate` bounds the field by the fragment plus the widest note it can produce — a ceiling stays a
ceiling — while the per-entry `entryBytes` of `inspect` goes on counting what is **stored**: one figure
is what the disk holds and the other is what the wire can cost, and merging them would make both wrong.

The wire's half is now a column of its own rather than an argument. An inspect row carries `wire` beside
`bytes`, priced from the blob table's own size column — a `blob:<sha>` reference is 69 bytes in the log
and four thirds of that blob's bytes inside a data URL on the wire, so the two columns disagree by a
factor of forty thousand exactly where it matters, which is a screenshot-heavy path a server refuses
with 413 for being a body too large before it has read a token. `envelopeBytes` is the body's fixed part
(model name, sampling fields, every tool schema, the system head) measured by the transport that writes
it, because a hand count of JSON punctuation drifts the day a field is added. `bytes` has not moved:
a number that has always meant "what the disk holds" is worth more kept than repurposed.

### The name builtin is taken

The tools this daemon answers itself go through the same registry as MCP tools and are recorded under the
server name `builtin`, because a transcript reading `builtin/wait` has to mean one route and one owner. Three
rules come from that: no MCP server may be named `builtin`, and a config that tries is refused where it is
written; `toolPrefix` is refused on the builtin group, since these tools are published under their own names
or not at all; and a builtin is **never renamed to make room**. An MCP tool that already owns
`wait` keeps it — that is what a prefix is for — and the builtin is not published, with a line in the log
naming who has the name and what to do about it. The same stability that protects the KV prefix of every
session with history protects a transcript already written: a name a tool was published under before a prefix
change moved it keeps resolving to that tool, because two tools answering to one name is a misroute rather
than a namespace ([switches, prefixes and the cache](../README.md#tools-switches-prefixes-and-the-cache)).

## Sleeping, and who owns the wake-up

**A tool call is a debt.** `runTools` commits the assistant entry carrying the `tool_call` before it calls the
tool, so between that write and the write of the result the path ends on a question with no answer — and while
that is true, nothing may be appended to the path. `asm.repair` is what turns the rule from tidy into
mandatory: an unanswered call with something after it is not a shape a provider accepts, so the assembler
invents one — `[no result recorded — turn was interrupted]`, marked as an error. A message appended during a
wait therefore does not merely read out of order; it destroys the result before it exists, and what the model
gets handed is a failure for a tool that was merely still running.

One predicate decides whether anything is owed (`answeringLocked`, `internal/agent/park.go`), and it asks three
questions in order: is the owed call a parked `wait`, is a request **on the wire** with its answer not yet
committed, does the path itself end on a call with no result. None of them mentions a sleep, because an ordinary
tool call in flight leaves the same window open for the length of the call, with nothing scheduled and no timer
anywhere - and so does a request that has left the process and not come back. While it says yes,
`POST …/send` is accepted and the message is **held in memory** instead of appended: it joins the path in
arrival order once the answer is written, `status.queued` is the only sign it exists, and nothing is emitted
meanwhile. `Close()` drops that
memory, so a restart loses those messages — the documented cost of the arrangement, whose alternative is a path
with a hole in it, and a hole is precisely what the assembler has to invent an answer for.

**A request on the wire is a debt too**, and not for the reason above: nothing has been written yet, so there is
no hole for a message to fall into. What breaks is the ledger. A message appended while the request is in flight
lands *before* the answer the model had already written, because the answer is committed only when it finishes,
and so the path ends on that answer - a shape that owes nothing, which is what the run looks at when it decides
whether to ask again. The message is never read: the answer beside it was written before it existed. Held, it
lands behind that answer instead, and the loop that just wrote the answer finds a question at the end of the
path and asks about it. `awaitingReply` is what the session remembers during that window: the id of the entry
the request will become, set before the payload is built and cleared at every way out - committed, refused,
error, aborted, overflow, panic. A debt needs a creditor, so the flag is always cleared when the run holding it
stops being able to pay, and the path answers for the case where no run is left (a process that died mid-request
is a path ending on a question, which is exactly what a restart finds and re-arms).

**Ordering is the other half of the rule**, and flushing the queue is what could break it: `flushHeld` appends
what it just emptied while a concurrent `Send` appends whatever arrives meanwhile. So the drain holds the same
lock the debt is checked under, and emits only after releasing it (`Status` and `pendingIDs` take that lock
themselves). A message sent mid-flush either joins the queue ahead of it or reaches the path after everything
in it; it cannot slip between two held messages and rewrite the conversation.

**Stopping is not an answer.** `Stop` aborts the request, lands what was held, and leaves the path ending on a
question nobody answered; that is the intended state, not a dangling one. The way to continue is the button on
that message - "run again from here" - which moves nothing, appends nothing, and asks for the run to be picked
up (`POST …/resume`), rather than making the person write the same words twice. The same exit serves a run that
stopped at `maxTurns`, with one detail worth knowing: that path ends on the assistant's unanswered call, which is
a legal place to stop (`repair` only invents a result for a call that has something after it) but not a place a
request may be built from - `Resume` takes a user message, a tool result or a summary and refuses anything else.
So the button that works there is the one on the last tool result of the run.

### Two ways to spend a wait

`wait` is the one tool that can outlive the request that asked for it, and it sleeps in one of two places.
Under `parkAfter` (five minutes) the run's own goroutine sleeps with it: the session has a run, the loop is held
open, and the wait costs a goroutine for every second of it. Past `parkAfter` the tool answers `Parked` instead,
and what the process holds is one timer, the messages that arrive meanwhile, and one line of explanation for a
wake the daemon had to produce for itself.

Nothing new is written for the handover, which is what makes it worth doing: the moment a wait is due is
recomputable from the call's own arguments plus the timestamp of the entry that carries it — and, for a
`duration` written as a range (`"10m..25m"`), from the call's **id** as well, because that is what its length was
drawn from. The id rather than the clock, since a few milliseconds are enough to change a draw and the moment the
entry was written is not the moment the call read the time. So `recoverPark` can
walk the log when a session is opened, find the call still waiting, and rearm the timer for whatever is left —
**continuing** the wait rather than restarting it — and it never cares what the process that died was doing
with that wait, sleeping a short one in a goroutine or holding a long one on a timer, because it reads nothing
but the log. The anchor for "when was this asked" is that entry timestamp, handed back to the tool as
`builtin.Input.ResumeCalledAt`; without it a resumed wait would count a fresh interval from the wall clock and
every restart would push the promise further out. The answer says what it did in three fields a reader can check
against each other: `scheduled_at` is the moment that was promised, `resumed_at` the one the tool woke to, and
`duration` the length that was drawn when the call asked for a range rather than a number — written nowhere else,
so without it a ranged wait would be a promise the log could not audit. The answer it eventually writes says the
daemon was not running, because that is a fact about the wait the model has to be told rather than invited to
infer. A wait is
therefore the part of this that survives a restart; the messages held in front of it are the part that does
not, and that is the same asymmetry seen from the other end.

A goroutine held for six hours buys nothing a timer does not, and holding a run open for six hours holds
everything a run holds — among them the tool array it started with, and the policy change queued behind it.
`parkAfter` is what trades that against the common case: a wait under five minutes is a plain sleep, one code
path, nothing to recover. Two constants are about the world rather than the code:

- **`wakeLead` (twenty seconds)** fires the timer early so a run is already being assembled while the last
  moments of the wait are still being slept. It cannot make a wait finish early, because the result's
  `resumed_at` is the tool's own clock after its own sleep rather than the timer's.
- **`rearmCap` (one hour)** is how long a timer is ever allowed to sleep at once. Go's timers count monotonic
  time, which does not pass while a laptop is closed — one set for forty days on a machine asleep for thirty
  of them fires thirty days late. Rearming hourly and comparing against the wall clock bounds that lateness to
  the cap, and a daemon that was simply not running wakes on the first comparison after it starts.

A handed-over wait can also be ended, and the two ways of doing it are the two ways of ending anything else:
`Stop()` does the only thing stop can mean when nothing is generating, answering the call `interrupted` and
naming nobody, because nothing of anybody's is coming after it; `Interrupt(msg)` holds the message like any
message sent into a debt and then ends the wait as `user interrupt`, so the model reads the wait's own sentence
about who ended it and then reads the message - and it always has a message, since a body with neither words nor
pictures is refused there by the very rule send applies (ending a wait while saying nothing is what `Stop` is
for). Either way what was held is written out rather than left behind, because once nothing is owed to the tool
the messages the user sent are owed to the conversation.

### Why a parked session still reports running

`status.phase` stays `running` while a session is parked — no run, no request in flight, nothing streaming. It
is neither cosmetic nor an oversight: the phase is the guard that says *this session is spoken for*, and a
parked session is exactly as spoken for as one with a run in it. It is what stops `Send` from starting a second
run to answer a call that already has an owner, what keeps `SetTip` from moving the path out from under a
scheduled wake, what makes the one-run-at-a-time guard mean the same thing at wake time as anywhere else, and
what keeps the composer showing the two controls that still do something to a wait — stop and the bolt —
instead of a send arrow and no way to end it. A fourth phase value would put each of those decisions in a
second place to get right.

What the phase cannot carry, two fields do. `status.wakeAt` is the moment the wait is due, in UTC: the wait is
due at one instant everywhere on earth, and the session's timezone is for what the tools answer, not for this.
`status.queued` counts what was sent while waiting for it, and it is reported whenever the queue is non-empty
rather than only while parked — the few seconds of a wake are a live run with an unanswered call, and a queue
nobody can see during them reads like a lost message.

## The login gate

The daemon is arbitrary code on this machine (MCP stdio spawns it), files it reads and writes,
and LLM quota it spends. Bound to loopback that is a personal tool and the operator is the
network boundary; bound to anything else, it needs a gate. One account, one password, configured
in `config.json` — this is a single-operator tool, and an account database would be a second
product.

**Server-side sessions behind an HttpOnly cookie, not Bearer tokens in localStorage.** Three
transports must carry the same credential — `fetch`, the SSE stream, and the websocket — and a
websocket hand-shake cannot attach an `Authorization` header at all, which leaves the cookie as
the only kind that covers all three without special cases. HttpOnly means a rendered-markdown
XSS cannot read the credential off storage, and the session map costs a map: no token format, no
signing secret, nothing to rotate. **The map lives in memory and dies with the process, on
purpose** — a signing key or a session dump on disk would be one more secret the `data/`
directory does not need, and "everybody logs in again after a restart" is the honest and only
cost.

**HTTP Basic is accepted but never requested.** Accepted, because the tooling speaks it —
`curl -u`, `go tool pprof -header` — and both send it pre-emptively, without being asked.
Never requested, because of a live incident worth writing down: the moment a 401 carries
`WWW-Authenticate`, Chrome registers the origin in its HTTP auth cache and pops its own dialog
over the app's login form. If the pair remembered there is ever wrong, the cache answers every
later request to the origin itself — and then poisons it: fetches fail with
`net::ERR_INVALID_AUTH_CREDENTIALS`, or hang pending while the console repeats `HTTP
Authentication failed; no valid credentials available`. The UI's login dialog is triggered by a
JSON 401, so a poisoned cache locks the front door by eating the very response that opens it —
with no user error behind it, a bad pair can be cached from a single challenged 401 nobody
answered. An intermediate fix (challenge only requests browsers do not `fetch` — which is exactly
what `go tool pprof` sends) was tried and works, and was removed anyway: it keeps the poison path
open in every browser that ever implemented the cache. A 401 here is a bare
`{"error": "authentication required"}` with no challenge header, and the UI that reads it shows
its own dialog — a native `<dialog>`, with the message the server earned for a wrong password.

**The login endpoint is slow on purpose and unfair on purpose.** Every answer is held to a
constant 500 ms, so timing does not say which half was wrong; the hold measures real time
(`time.Since`, not the injected clock) because a clock jump during a hold would otherwise put a
login to sleep for the size of the jump. Wrong passwords are metered per client: `maxAttempts`
per `window`, then every answer is `429` with an honest `Retry-After` — and a blocked attempt is
**not charged**, or the lockout would be the one moment the endpoint could be hammered for free.
A successful login clears that client's slate: an honest user who mistyped five times waits
fifteen minutes at most, not the whole window.

**"Client" is the TLS fingerprint of the connection when there is TLS, and the IP otherwise**,
because an address is what a lockout cannot be anchored to: a reconnect, a DHCP renewal, or a
phone changing cells walks past an IP-keyed gate with a quarter-second's pause. The fingerprint
is a JA4-style hash of the ClientHello — cipher list in order, TLS versions, and the extension
list — after three filters that make it stable per client rather than per connection: every
**GREASE** codepoint is dropped (RFC 8701; they appear in ciphers, extensions, curves and
versions alike, and a raw digest changes every connect), **extensions are sorted** (Chrome
shuffles them per connect), and the handful of extension slots that record *state* rather than
identity — session ticket, early data, the post-HRR echo slot, the PSK-KEM ids whose contents
change on every resume — are removed, so a resuming hello and a full one fingerprint the same.
A HelloRetryRequest carries a server-chosen subset and never enters the table at all. The
differences from published JA4 are deliberate and one note long: JA4 sorts ciphers against
"TLS stunting" while this keeps their order (no hostile middlebox is in the threat model, and
real clients keep real orders), JA4 keeps the resumption signals to identify *the same client*
across reconnects while this filters them to bucket *the same kind of client* — the use here is
a rate-limit key, not personhood — and it does not read signature algorithms at all, which is
how it survived, unmodified, the June 2026 BoringSSL change that greased sigalgs values and
burst 16 distinct JA4 codes per Chrome session across a CDN's dedupe. Nothing is licensed from
that family — JA4+ carries a patent-pending licence — because the whole implementation is two
hundred local lines, and the field is described as JA4-style for exactly that reason. A changed
fingerprint rehashes into a fresh bucket (a rebuilt browser is a new client, and earns its own
allowance), and buckets idle for an hour are evicted. With no TLS there is no hello to hash and
the IP is all there is; behind an unconfigured reverse proxy every client shares one bucket,
which is why `bind.trustedProxies` exists and why `X-Forwarded-For` is consulted right-to-left,
stopping at the first untrusted hop — never at all when no proxy is declared, because a header
any passer-by can set is not an identity.

Two log lines carry the whole subsystem's observability, because a gate that is working is
silent: one at startup naming the protection in force, and one per first-seen client,
`tls client <fp> from <host>`, repeated only when that peer's fingerprint changes. A TLS peer
certificate chain, deliberately, is not part of it: nobody authenticates here except after the
gate, so what a chain identifies is a browser, not a person.

## The UI, and why it is shaped like this

`web/js/session.js` and its neighbours are plain ES modules; the behaviours worth knowing are the ones that
were bugs first.

- **Order is the path, not a sort.** `GET /api/session/{id}` answers with `Session.Path()` — the root-to-tip
  sequence that would be sent — so the handler has nothing left to sort, and the entries of a branch nobody
  is on never cross the wire to be dropped by the browser. The UI still sorts by id and still walks parents
  (`pathOf`) as a check that the two readings agree — starting from the **newest entry of the page it was
  given**, which is the tip whenever the page ends at the tip and is not when the page is parked elsewhere.
  **Only the path is drawn**: an entry that is not on it belongs to a branch nobody can switch to
  yet, so it is not shown at all (it stays in the log, and `GET /api/session/{id}/inspect` still lists
  it). That is also the real reason there is no branch switcher: a tree cannot be drawn honestly by
  appending to a list.
- **The action row is copy / raw / run again / delete** - on a compaction entry, "run again" reads "re-make
  this summary" (see *Running the loop again*). `const BRANCH_UI = false` in
  `web/js/transcript.js` removes the tip-move button (see *Deferred*); `RESTART_UI = true` keeps "run again
  from here", which is a recovery tool rather than a way of browsing. There is no edit button: `entry/patch`
  rewrites shared history in place, which is not a thing to hide behind a pencil.
- **Caching is bounded, and cheap to revalidate.** `index.html` - the file that names every asset - is
  `Cache-Control: no-cache, must-revalidate`, so navigating to the UI always asks the server. Everything
  else is `public, max-age=60, must-revalidate`. Both carry an `ETag`, so a revalidation costs a 304 and
  no body, and a hard refresh always bypasses the lot. Serving the UI from a directory (`-web`, see
  *Embedding the UI*) therefore means an edit under `web/` shows up on the next navigation, or immediately
  on reload - while the copy inside the binary is exactly what it was built with.
- **The URL is the session.** `#/s/<id>` is written when a session is picked and read on boot, so a reload, a
  bookmark or a pasted link lands on the conversation it names (a closed one too - a deep link is deliberate,
  while the no-URL default only has to guess), and Back steps through the sessions you looked at. An id the
  list does not know gets the list re-read once, then a note and the current session written back into the
  address bar: the URL never claims something the page is not showing. `session.js` owns the hash and nothing
  else touches it, which is also why the `hashchange` listener cannot fight `selectSession` - writing an equal
  hash does nothing, so the listener just sees the id it has already selected and stops.
- **The transcript is a page, and the page has two places.** `session.js` asks for 40 entries on every read:
  on one measured 66-entry session that is 681 KiB and 82 251 px of transcript instead of the whole path's
  1.9 MiB and 213 211 px. A page either **ends at the tip**, which is what opening a session gets you, or is
  **parked** on a turn away from it, asked for with `?anchor=<id>`. Reading backwards is a floating
  `↑ older · 40 of 66` at the top of the transcript, the only place it is ever wanted, and it counts what came
  back (`window.count`) rather than what was asked for, because a page is whole turns and can arrive smaller.
  At the tip that chip **grows** the window at the older end — one render path, and the page still ends at the
  tip — while a parked page would only grow the page it is already standing on, so the same chip **slides** it
  back one and a chip at the bottom walks it forward again, until it reaches the tip and becomes `↓ latest`.
  Growing must not move what you are reading, so the distance from the bottom is remembered before the
  transcript is cleared and pointed back afterwards; a parked page has no bottom worth holding on to, so it is
  placed where it was asked to be — the turn it jumped to, or the newest entry of the page that just slid.
  Once the window is bigger than the server's `maxLimit` the client asks for `?all=1` by name, because a page
  cannot grow past a ceiling without forgetting entries that are already on screen.
- **A parked page stops believing live traffic.** Everything that answers "what is happening now" draws at the
  bottom of the transcript, and the bottom of a parked page is a page boundary: one arriving entry puts
  tonight's answer in the middle of a conversation from last week, and the rule that re-reads when the tip has
  moved would then drag the view to the tip a frame later. So while parked those events are counted and
  dropped, and the count is written into the bottom chip's tooltip the moment it changes: a page being ignored
  looks perfectly calm otherwise, and a parked page is exactly the one that never refreshes to say so. Asking
  for a page by its anchor is also what makes a reconnect land where the reader left it. Three things end the
  parking by themselves: the chip; dragging the transcript down to its bottom while the chip is holding
  something back (at the tip that gesture is how you say "follow the tail again", and a parked reader is owed
  the same gesture — but only on a page that already reaches the tip, since elsewhere the bottom of the screen
  is not the end of the conversation); and Escape, whose promise is "take me to the newest message" and
  therefore means a page jump here. A tip that moves *backwards* is the one case the parked page cannot stay
  on, because the entry it was anchored to may have stopped existing: that goes back to the tip, with a toast
  saying why.
- **Following is opt-out, and the composer never loses.** The transcript scrolls with the output only
  while you are at the bottom; scrolling up (or wheeling up) unpins immediately and a floating
  `↓ latest` counts what you missed. A wall of tokens must never steal the viewport from the composer,
  because that is where stop and interrupt live. Sending a message re-pins for the same reason —
  "show me the answer" — except from a parked page, where it would be a keystroke that turns into two
  hundred thousand pixels of travel: there the message is simply sent, the loop queues it, and getting back
  to the newest message stays a gesture the reader makes. `#log` is the only scrolling container
  (`min-height: 0` on the flex items is what keeps the document itself from scrolling).
- **A row's date is the log's newest entry, not the entry you are standing on.** `GET /api/sessions` answers
  every row from that session's `log.idx` and never opens the transcript, and the timestamp it prints is the
  newest one any entry of the log carries (`newestTs`, which asks entry rows only - a tip move, a delete or a
  record this build cannot act on has no entry to take a time from, and answering 1970 for those would be a
  date that is a lie). So a row says *when this conversation last had something to say*, which is the question a
  list sorted by recent activity asks. It is not the timestamp of the tip: the two agree until the path is moved
  back underneath itself without anything new being written, and then the entries that fell off the path keep
  their later times, so the row keeps the later time too and a session cannot make itself look fresh by
  rewinding. Which entry you are standing on is a separate fact, and the same row's tooltip prints it beside
  that newest entry's date.
- **A message that is not on the path still has to be shown.** One box carries both kinds of waiting:
  `pending: N` for user entries that are on the path and not answered yet, and `held: N` for the ones the
  daemon is keeping off it (`park.go`, and *Three moments for a message* in `README.md`) — up to four of them,
  oldest first, each with its words collapsed onto one line, then `+ N more` for whatever the count covers and
  the box cannot name, then one line saying what it is: not in the log yet, a restart drops these. The count is
  the server's and the words are this tab's, because the daemon reports how many it is holding and never what
  they say; a message sent from another window, or before this page was loaded, is counted out loud rather than
  invented. Two limits follow from that and are drawn rather than worked around: the box is not a transcript of
  the queue, and the number is not live across tabs — the page is event-driven, and a sleeping or parked wait
  emits nothing at all (measured: a send from a second client left the box on `held: 2` for the rest of a
  parked wait while the daemon was already counting 3, and it corrected itself when the hold ended). A send
  from *this* tab does not wait for an event, because the reply to `POST …/send` carries the whole status and a
  `queued` that went up is the message arriving in the box. `asleep → 14:32` beside the phase is the same
  `status.wakeAt`, drawn as a moment rather than a countdown: nothing re-renders while a session is asleep, and
  a figure that goes stale next to a promise is a lie about the promise.

Below 860px the UI is one column: the session list becomes a drawer (☰, closed by the scrim, by picking a
session or by Escape) and the side panel becomes a bottom sheet. Heights use `dvh` because on a phone
`100vh` is the *largest* viewport and would hide the composer - the composer is where stop and interrupt
live - behind the browser's own bar; inputs are never smaller than 16px because iOS Safari zooms the page
otherwise; and padding adds `env(safe-area-inset-*)` so the notch and the gesture bar do not cover
anything.

### Running the loop again

`POST /api/session/{id}/resume` starts a run from the current tip and appends nothing. It exists because the
loop can stop half way - `Stop()` keeps the partial answer, a provider error ends the run, a forced
compaction ends it with "the context was compacted, please send again" - and the answer to all three is "ask
again with what you have". `Send` cannot do this job: it always appends a user entry and refuses an empty
message, so using it would write a duplicate question just to restart a turn.

Only three kinds of entry may end a request, so only those are offered as a break point: a **user message**
(answer it again), a **tool result** (the model thinks with the result it already has; the tool is *not*
re-run), and a **compaction summary** - which is not a request but the record of one, so its button does
something else, described below. A finished assistant answer is not offered, because "continue from your own
last answer" is a different question and answering it silently would be presumptuous. A half-finished or
failed answer is not a boundary either - its *parent* is - so its button moves the tip to the parent and the
truncated text is what gets given up.

Giving that up is what the confirm box is for: it counts the entries after the chosen one and says plainly
that they stay in the log but cannot be reached from the UI. When the tip already sits at the break point
with nothing after it - the ordinary case right after an abort - there is nothing to confirm and the run
just starts.

**A summary is re-made, not re-asked.** "Run again" on a compaction entry moves the path to the summary's
*parent* and asks for a summary of it (`POST /compact` with no instruction - the trigger writes the prompt it
would write today). That is precisely the state the compaction ran in: the path is the one it saw, and this
summary no longer applies to it. So the second summary is made from the same messages, and the old one plus
everything that had followed it leave the path.

Whether the run then continues follows the rule the loop already lives by - **what was running keeps running,
what had stopped stays stopped** - and the entry's label is the only trace of which it was. `in_loop` is
written before sending, inside a run (it is also what the forced compaction after a provider refused the
payload writes), so that one resumes; `end_of_turn` follows a finished turn and `manual` is the button pressed
while idle, so those two only replace the summary and leave the session stopped - starting a turn nobody asked
for is worse than a summary you have to follow up yourself. A summary that is still the tip has nothing to
redo: there the same label decides whether the button exists at all, and resuming an `in_loop` one is the
"the context was compacted, please send again" moment.

`Resume` deliberately does not call `needsRun()`: that function also drives the loop's own
auto-continuation, where a compaction boundary must say no (otherwise a compaction with nothing new pending
would immediately re-ask). For a resume the compaction boundary is the whole point.

### Embedding the UI

The UI is plain files, and they are compiled into the binary, so one file is a whole deployment. `embed.go`
at the module root holds the one `//go:embed all:web` - the directive cannot reach above its own package,
which is why it sits at the root and not in `internal/server` - and exports `bareloop.WebUI`. `cmd` peels
the prefix with `fs.Sub(bareloop.WebUI, "web")` and hands `server.New` an `fs.FS` rooted at the UI itself,
so `server` never imports the module root and never has to know which source it is reading.

`-web <dir>`, or the config's `"web"`, swaps that filesystem for `os.DirFS(dir)` and nothing else changes:
one handler, one path-cleaning rule, one set of cache headers, the same single-page-app fallback. Two
things do differ between the two sources, and both are the handler's own business:

- **the `ETag`.** A file from a directory is `size + modification time`, re-derived on every request,
  because that pair is exactly what an edit changes and caching the answer is how an edit gets hidden. An
  embedded file has no modification time to speak of - the archive does not carry one - so its identity is
  a hash of its bytes, remembered per name for the life of the process, and `Last-Modified` simply goes
  missing on that side.
- **the failure worth naming.** An embedded UI cannot go missing; a named directory can, and a `-web` that
  holds no `index.html` stops the daemon at startup with both ways out in the message. The alternative is
  a browser showing a 404 that the daemon never once mentions on stderr.

What did not change is the cache split: the entry point is revalidated, assets have a lifetime. If the
asset names ever grow content hashes (`app.4f9c1.js`), drop `max-age` to a year and hash the name into
`index.html` instead; until then 60s is the staleness budget that lets an upgrade self-heal.

There is deliberately no search of the usual places for a `web` directory any more: a binary that carries
its own UI uses it, and quietly serving a stale `./web` because it happened to be the working directory is
the worse surprise. While developing the UI, say so out loud - `-web web`.

Development files are not the UI and have no business inside a binary, so they get a mount of their own:
`-testdata <dir>` puts a directory on disk at `/testdata/`. The one page that lives there today is a
benchmark somebody opens once a month, which used to be compiled into every release. It is one more pattern
on the same mux, so it wins over the catch-all for `/` exactly as the profiler does, and it shares the
handler's safety rule - a name is cleaned against the mount, so no spelling of `..` ends up above it. Two
answers differ from the UI's, both because this is a directory being edited rather than an application being
delivered: a name that is not there is a 404 rather than the entry point (a fixture typed one character
wrong arriving as a page full of HTML is a JSON parse error nobody can read), and nothing in it is cacheable.
Off unless named, so a released binary has no mount to serve - and the one directory it refuses to serve is
the one `bareloopd` runs from, since that is where the config file and the session logs are, and static
paths - this mount among them - are what the login gate does not cover.

## Markdown rendering

`web/js/md.js` is a dependency-free renderer that escapes first and only then builds markup, so pasted
model output cannot inject script. It exports `{ register, render, renderTo, escape }` and also sets
`window.bareloopMarkdown`, which is the extension point:

```html
<script type="module">
  import md from './js/md.js';
  md.register({
    name: 'mermaid',
    // code hooks see the fence body and language; return null to let the default render it
    code: (code, lang) => (lang === 'mermaid' ? `<pre class="mermaid">${code}</pre>` : null),
  });
  md.register({
    name: 'math',
    // inline hooks run after the built-in inline pass
    inline: (text) => text.replace(/\$\$(.+?)\$\$/g, '<i>[$1]</i>'),
  });
  md.register({
    name: 'callout',
    // block hooks see the line array, the index, the output array and helpers;
    // return the index of the next line to process, or -1 when the line was not yours
    block(lines, i, out, helpers) {
      if (!lines[i].startsWith('!!!')) return -1;
      out.push(`<p class="callout">${helpers.escape(lines[i].slice(3))}</p>`);
      return i + 1;
    },
  });
</script>
<script type="module" src="js/app.js"></script>
```

Hooks run in registration order; the first `code` hook that returns a string wins. A `script` tag of
`type="module"` is deferred, so an extension module placed before `app.js` still sees the renderer; a
classic inline script would run too early.

## Deferred

Built, half-built, and deliberately not built - with what each one is waiting for.

**Branching UI.** The log is a tree and `POST /api/session/{id}/tip` moves the path tip; the transcript has
no button for it - "branch here" sits in `web/js/transcript.js` behind `const BRANCH_UI = false`, and
flipping that constant is the whole re-enable, handler included. It is off because one list in id order
cannot show two branches side by side (they interleave), so a button that moved the tip would leave you
typing at the end of a path you cannot see, cannot name, and cannot get back from. "Run again from here"
stays available: it is not browsing, it is how a stalled loop is picked up, and it says which entries it is
giving up before it does it. What a tree view has to provide first:

- every child of an entry reachable from that entry (a fork you cannot find is not a feature, it is an
  orphaned subtree);
- which node is the tip, always visible, one click to move it there;
- what would be sent from that node before you move - `pathOf` already computes it client-side;
- and the paths that "run again from here" gives up have to come back into view: today they are not drawn at
  all, which is honest only while nothing can switch to them.

Off-path entries are not drawn at all, and `POST /tip` still works for anyone who wants it by hand: the
storage model did not change, and a log written by anything else may already branch.

**`entry/patch` does not branch.** `PatchEntry` rewrites one entry and replay keeps its `ParentID`
(`patches never move a node`, `internal/store/store.go`), so editing an ancestor changes the shared history
of every path through it. That is either exactly what you meant or quietly destructive, and the alternative
is a new entry with the same parent plus a tip move - a real fork where the old text survives on the old
path. Unresolved because "edit" is not in the UI either; the API table now documents the real behaviour.

**Not pre-splitting a request that will not fit.** On a freshly started server nothing has been measured
yet, so the first oversized request is *refused with a 400*, probed, and answered by a forced compaction
that asks you to send again. Guessing the window from config to avoid that one refusal was considered and
rejected: an accepted refusal is honest, a guessed window is a new wrong number to maintain. Revisit only if
the provider starts reporting its limit (then probe it at startup instead).

**Parallel summarisation.** The config used to reserve `"map-reduce"` (cut a region, summarise the
parts in parallel, merge) and run the serial chain instead. The chain is gone — replay catches a
context up one tipping point at a time — and replay's rounds cannot be parallelised: each round plans
against the entry the previous one committed. Summarising in parallel is therefore a different design
rather than a mode word, and the word no longer parses: `summaryMode` accepts `prefix-stable`,
`transcript`, and nothing else.

**`CompactResult` does not report `summaryMode`.** The mode that actually ran is recorded on the compaction
entry - which is what replay and the inspector read - but the result of a manual compact still omits it.

**No ceiling on the queue held off the path.** A message sent while a tool call is unanswered goes into
`s.queue`, which only ever appends: there is no length at which the daemon says no, drops the oldest, or writes
one somewhere durable instead. A run that goes all night with somebody pressing send is enough to ask the
question, and nothing has been measured about what the queue costs or where it would hurt. Revisit with a
number, and with an answer to the harder half — refusing is honest but loses the message unless the client
learns to keep its draft, and `web/js/composer.js` clears the composer before the request answers.

**A parked handover leaves nothing for replay to read.** The `asleep` badge on a tool card comes from the live
`tool_result` frame whose status is `parked`, and there is no entry behind it to draw from: the whole point of
the handover is that the result has not been written. Reload during a parked wait and the badge is simply
gone — measured — while the status line still says `asleep → 14:32`. So the only place a re-loaded page learns
about a wait is a session-level field, which cannot say which call was handed over; the entry carrying the call
keeps its arguments and nothing about what the daemon decided with them. Recording it anywhere durable is a
bigger question than a UI field, since a `tool_call` entry has no such field today for anything.

## Go version

Go 1.27 or newer - that is what `go.mod` asks for, and an older toolchain refuses to build. The code
itself needs much less (the HTTP routes use the method-and-wildcard patterns added in 1.22), so raising
the requirement costs nothing and buys the 1.27 standard library: `encoding/json` is backed by the v2
implementation there, and `filepath.IsLocal` is what keeps session ids from being named `con` on Windows.
