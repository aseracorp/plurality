# Device channel: device tools in background runs

Problem: device tools (`shell_client__exec`, `filesystem_client__fs_read|fs_write`,
client-side MCP) are advertised only by an app that streams THAT conversation
(`ChatPayload.ClientSideTools`). Background runs — cron, webhooks
(`jobs.RunPrompt`), sub-agents (`jobs.RunSubAgent`) — build a payload with no
client tools and attach no SSE client, so every device call fast-fails with
"cannot be executed by this client". The user's app is running and logged in;
nothing routes the call to it.

Goal: an app-wide, per-user device channel. The app advertises the device
tools it can execute; any run of that user — background included — can
advertise those tools to the LLM and dispatch calls to the app over the
status stream, blocking in place until the device answers.

## Roles

- **Claim**: a live advertisement `(userID, client_id, tools[], client_folder_path, expires_at)`.
  One active claim per user: the freshest non-expired claim wins. The claim
  lives exactly as long as its status-stream connection (plus TTL renewal).
- **Request**: one device tool call dispatched to the winning claim.
- **Result**: the device's answer, POSTed back, resolves the pending request.

## Endpoints (server)

### `GET /status/stream?client_id=<id>`
Existing endpoint, new optional query param. `client_id` is the app's
`ClientIdentity().id`. The server records it on the `StatusClient`. A status
client with an empty `client_id` is legacy: status events only, no device
channel. When a status client is removed, its claim is dropped.

### `POST /client/claim` (auth'd)
```json
{ "client_id": "abc123",
  "tools": [ { "name": "shell_client__exec", "description": "...", "parameters": {...} } ],
  "client_folder_path": "C:\\Code\\Outlook",
  "ttl_seconds": 120 }
```
→ `200 {"ok": true, "expires_at": "<RFC3339>"}`. Stores/refreshes the claim
for `(userID, client_id)`. `ttl_seconds` default 120, clamp 15..600. The app
re-claims every ~30s while its status stream is open. Claims whose TTL lapse
are treated as expired (lazy expiry check on read).

### `POST /chat/device-tool-result/<request_id>` (auth'd)
```json
{ "tool_call_id": "call_0", "name": "shell_client__exec",
  "result": "<tool output>", "error": "" }
```
→ `200 {"ok": true}` when a pending request of this user matched; `404`
when unknown/expired/belongs to another user (the app ignores the response).
`result` and `error` are concatenated server-side (`result` + `\n` + `error`
when both non-empty), matching how a chat tool result is stored.

### `POST /chat/device-tool-progress/<request_id>` (auth'd)
```json
{ "snippet": "<output tail collected so far>" }
```
→ `200 {"ok": true}` when a live pending request of this user matched; `404`
when the call already resolved, expired, or belongs to another user. `snippet`
is optional — an empty body is a valid liveness ping. The answer is **advisory**:
it never resolves, cancels, or extends the call, never persists a message, and
never touches the timeout budget. The server stamps the pending entry (so the
dispatch's expiry branch can see it) and republishes it as
`device_tool_progress`.

## Status stream frames

`StatusEvent` gains:
- `type` — `""` (legacy status, unchanged) | `"device_tool_request"`
- `request_id`
- `device_tool` — object `{conversation_id, tool_call_id, name, arguments,
  timeout_seconds, source}` where `arguments` is the raw JSON string of args,
  `source` is `"background"` (cron/webhook/sub-agent) or `"chat"`.

Device requests are targeted: the server sends the frame only to status
clients whose `client_id` equals the claim's. Legacy clients never see them.

The progress protocol (P4) adds two types:
- `device_tool_heartbeat` — server → app, every `deviceHeartbeatInterval` (25s)
  while a call is in flight, carrying `{request_id}`. The app answers with the
  progress POST above. A legacy app that ignores it behaves exactly as before.
- `device_tool_progress` — app → server → viewers, carrying
  `device_progress {name, elapsed_seconds, snippet}`. `elapsed_seconds` is
  measured server-side from dispatch (the two clocks are not synchronized), and
  `snippet` is capped at 400 bytes, keeping the tail cut on a rune boundary.
  Routed to the claiming app **and** to the conversation's viewers, with the
  run's `conversation_id` so a viewer can route it.

## Server dispatch (tool loop)

In `RunLLMLoop`, a client tool call whose tool is advertised by the user's
**live claim** is dispatched over the channel — with no conversation stream
attached (the background case, #196) **and** with one attached, when the
streaming client cannot run that tool:

1. Tool must be advertised in `payload.ClientSideTools` (for background runs
   that means: it came from the live claim).
2. A live claim for `ar.UserID` must advertise the tool.
3. `deviceChannelSteersCall` says the attached client is not the executor:
   no stream → steer; stream attached and the client advertised the tool →
   the chat path, byte-for-byte; stream attached and the client did NOT
   advertise the tool → steer (a web tab has no device shell at all, and a
   desktop window whose picker has the tool off cannot dispatch it either);
   `"ask"` mode with a stream attached → never steer, the approval prompt
   lives on the attached client.

If those hold, dispatch **in place** (the loop does not park and return):

- broadcast `tool_use` SSE (`is_server: false`, `device_dispatched: true`)
  for any viewer/reconnect, and `BroadcastStatus("tool_use", name)` so the
  sidebar shows it,
- mark the call in flight (`markDeviceDispatched`), register a pending
  request, send the `device_tool_request` status frame,
- wait for: result | timeout (default 180s) | `ar.Ctx.Done()`,
- persist the tool result message (`db.PushMessage`) and broadcast
  `tool_result` exactly as a chat device call does,
- on timeout: synthesize an error result and arm the device-unresponsive
  memo (`clientToolTimeouts`) so the loop does not burn the whole budget
  again immediately — same semantics as the stall watchdog.

Device calls in one batch run **sequentially** (the device serialises shell
work), then the loop continues to the LLM with all results in place.

### The chat case this fixes (2026-11-20)

Before this, the dispatch block was gated on `ar.ClientCount() == 0`, so a
chat turn could never use the channel. Production signature (conversation
`f533e88d`): the user chats in the **web** app, which advertises no device
shell (web has no `Process.start`); `ai_tools.GetRequests` still advertises
the Registry stub because the picker has `shell_client__exec: true`, the loop
parks on a client that can never run it, and every call costs a 90s stall
plus a watchdog timeout. `server.log` shows both shapes of one conversation:
`"1 connected clients"` + stall at 08:31/09:31, device-channel dispatch
answering fine at 08:33 with `"0 connected clients"`.

### The locked-chat case (2026-12-07)

Routing to the claim on `!advertisedByStreamClient` left one stall alive: a
desktop chat whose app DOES advertise the tool keeps the chat path — the loop
parks and the app's single `tool_results` POST resumes it. That transport has a
ceiling the channel does not: the POST must land inside `clientToolStallTimeout`
(90s), while the app's own bounds allow more (foreground shell 60s + spawn +
drain + handoff margin, and calls run sequentially behind the shell single-flight
gate). Production signature (conversation `e4e93ea594c801b3`, 13:20–13:22):
the app ran the command, its POST landed ~95s after dispatch, the watchdog
synthesized `Client did not respond within 1m30s`, that answer armed the
device-unresponsive memo, and every device call in the thread and in its two
sub-agents fast-failed for the rest of the window.

`deviceChannelSteersCall` therefore gains a `lockedToClaim` term: when the
conversation is locked to the app holding the live claim, that app IS the
executor the user chose, so the call is dispatched over the channel (in-place
180s budget, server-persisted result, client-side POST retry) instead of parked
on the batch POST. Consent is unchanged — `ask` mode never steers, and a chat
locked to a DIFFERENT client keeps the chat path byte-for-byte so work never
migrates to another device. The app stamps its lock when it submits tool results
(`_stampClientLock`), which is what makes a resumed chat eligible.

### Losing a result is the expensive failure

Both transports can execute successfully and lose the answer, and in both cases
the model reads "the device did not answer" — which arms the memo and poisons
every thread of that user. So neither one drops a result:

- device channel: `_postResult` retries the result POST twice (1s + 3s, far
  below the 180s dispatch window, so it lands on a live pending request); a 404
  is final, because the loop already synthesized its timeout,
- chat path: `submitToolResults` retries the `tool_results` POST twice, then
  keeps the results in `ChatSessionState.undeliveredToolResults`.
  `resumeTrailingClientToolsIfNeeded` / `_executeClientTools` redeliver them and
  never re-execute the matching tool call — a re-run of a write is a duplicate
  mutation.

### Viewer echo guard

The `tool_use` of a dispatched call reaches every viewer of the conversation.
A viewer that is not the executing app validates it against ITS advertised
tools, fails, and POSTs the refusal back as a tool result — a `tool_results`
POST cancels the live loop to resume on it, tearing down the pending request
so the device's real answer lands on a 404. Two guards:

- the SSE event carries `device_dispatched: true` and ChatService does not
  queue such a call as its own `pendingClientTools`,
- `dropInFlightDeviceResults` in `HandleChat` discards a result posted for a
  call the live loop has marked in flight (`markDeviceDispatched` /
  `clearDeviceDispatched`), so the loop is never cancelled out from under the
  device. Cleared on every exit path, so a reused provider call id
  (`"call_0"`) is accepted again in the next turn.

`clientToolUnreachable` gains a `hasDeviceClaim` term:
unadvertised → unreachable; advertised + no conversation client + no status
client + no claim → unreachable; advertised + claim → dispatchable. When a
claim exists, the reattach grace is not paid — the channel works without a
conversation stream.

## Background runs advertise the claim

`jobs.RunPrompt` / `jobs.RunSubAgent` populate `payload.ClientSideTools`
from `DeviceRegistry.ToolsForUser(userID)` (the live claim). A sub-agent also
intersects with the parent's advertised set (a sub-agent can never gain tools
its parent lacked). Consequence: a device tool is visible to a background run
only when (a) the user's app is live and claiming it, and (b) the run's
preset/policy enables that tool in `model.Tools`. `ai_tools.GetRequests`
already filters client tools by selection, using the namespaced key
(`shell_client__exec`), so preset tool config governs consent.

## Client (Flutter)

A dedicated always-on device channel, independent of the sidebar's
idle-closing status stream:

- open `/status/stream?client_id=<identity>` and keep it open,
- `POST /client/claim` on connect and every ~30s with the tool defs the app
  can execute *unattended* (`ShellService.getToolDefinition`,
  `FilesystemService` read/write defs when a folder is attached, registered
  MCP tool defs), plus the attached folder path,
- on `device_tool_request`: validate args against the advertised schema,
  execute through the same bounded executor the chat path uses
  (`runClientToolBounded*`), then POST the result. Never execute a tool the
  claim does not advertise.
- Surface it: show a "background run used your device" indicator so an
  unattended call is never invisible.

## The memo must be verified, not trusted (2026-12-07)

`clientToolTimeouts` is the device-unresponsive memo: after a device fails to
answer a client-tool call, later calls fast-fail for one window instead of
paying the stall budget again. Two properties of it caused a 30-minute outage of
device calls on a device that was alive the whole time (conversation
`e4e93ea594c801b3`, parent of two sub-agents):

1. **It is keyed by conversation.** The wedge is a property of the *device* —
   one app, one UI isolate, one shared io-worker pool — so a stall in one thread
   describes every run of that user, and one answered call anywhere makes all of
   them responsive. Keyed by conversation only, a wedged thread poisoned itself,
   its clear un-poisoned only itself, and sibling sub-agents kept reading "the
   device did not answer its previous call" for the rest of the window on a
   device that had demonstrably just answered. The memo is now keyed by
   conversation **and** user (`note/clear/recentlyTimedOut` take the user), and
   an answered call clears both scopes.
2. **Nothing ever checked it.** The claim's app refreshes every ~30s, so "no
   answer" can mean *the app is alive and the watchdog abandoned a command that
   ran past the stall budget* — a long command, not a dead device. Before the
   memo is allowed to answer a call, the loop pings the app:
   `probeDeviceChannel` sends one `device_tool_request` carrying
   `{"command":"echo plurality-device-probe","operation":"exec"}` — no side
   effects, no writes, no network share — and waits 20s. Answered → the memo is
   cleared and the call is dispatched. Unanswered → the fast-fail stands, having
   cost 20s instead of the 180s a real dispatch would have.

Gate (`deviceProbePolicy`): advertised + no conversation client + not `ask`
mode + the conversation's `client_lock` equals the claim's `client_id` + memo
armed. The lock condition is what makes the ping meaningful — the app that owns
this conversation's tool execution is the app being asked — and it keeps every
other path byte-identical: a background run (no lock) is never probed, a
streaming chat keeps its chat path, `ask` mode is never executed unattended, an
unlocked conversation has no owner to ping. The probe is broadcast (tool_use +
tool_result so viewers see the chip close) and **not persisted**: a tool row
with no matching assistant `tool_calls` entry would be sent to the provider and
rejected. It is paid once per batch, and the watchdog fires one in the
background when it arms the memo, so a resume does not pay the bound.

## A long device call must not be silent (P4)

Production signature (2026-12-07, conversation `e4e93ea594c801b3`, nb03): the
app's foreground shell bound is 60s, the chat watchdog is 90s, and a device
dispatch budget is minutes. A 55s command emitted **nothing** in that window —
no transcript row, no banner change, no inbox event. The user watched an idle app
while its machine was busy, and the agent read the silence as a dead device.

The fix has three parts, and the third is the one that changes behaviour:

1. **Heartbeats.** `dispatchDeviceTool` runs `startDeviceHeartbeats` for the
   life of the call: a `device_tool_heartbeat` to the claiming app every 25s
   (~3 reports inside the app's 60s bound, ~7 inside a 180s budget). The app
   answers from its own activity entry — elapsed time, plus what the device is
   doing (`ShellService.describeProgress()`: a foreground command's elapsed
   seconds, a background task's output tail). The probe is synchronous and reads
   only a timestamp and the in-memory registry, so answering a heartbeat cannot
   stall the status stream.
2. **Visibility.** `ReportDeviceProgress` stamps the pending entry and publishes
   `device_progress` to the claiming app and the conversation's viewers.
3. **A report is evidence of life.** When the dispatch budget expires *and* the
   app reported progress, the loop must NOT arm the device-unresponsive memo and
   must NOT send the "device is asleep, offline, app not connected" text. That
   combination is what poisoned the thread: the memo fast-failed every later
   device call (and every sub-agent's) for its whole window, while nb03 was busy
   running the commands it had already reported as running. The in-progress
   result says "still RUNNING on the user's device", quotes the last report, and
   forbids a retry — a retry runs the command a second time.

`deviceRegistry.LastProgress` is deliberately **not** gated on `live()`: the
timeout branch reads it at the deadline instant, where `ExpiresAt` has just
passed, and a `live()` check would read a busy device as a dead one (observed:
the memo armed with progress recorded 20ms earlier). Existence is the gate — the
entry is deleted when the call resolves, so a stale read cannot outlive it.
Silence ("exists, reported nothing") stays a miss: the memo arms and the
synthesized result says the device never answered, which is the honest reading,
and the probe above verifies it before any later call is refused.

Boundary worth stating: the chat path's batch dispatch (one `tool_results` POST,
no `request_id`) has no progress channel, so a command that outgrows the 90s
chat watchdog still synthesizes a timeout. The memo-verification probe is what
keeps that miss from poisoning the thread; extending progress to the chat batch
is a separate protocol change.

## An executed result outlives the app (P1, durable half)

`ClientOutbox` (`client/lib/api/client_outbox.dart`) persists a device result
the app EXECUTED whose POST exhausted its retries, keyed by `tool_call_id`, in
shared preferences — one store, shared with `ChatSessionState`'s chat route.
Retries (1s + 3s) cover a dead socket inside the dispatch window; a 404 is a
**reject** (the turn already synthesized its answer, so replaying it duplicates
a tool row) and is dropped, never stored. A restart, a disposed session, or a
channel result for a conversation with no open session used to lose the bytes;
a restarted channel delivers them on `start()` instead of re-running the
command.

## Invariants
## Invariants

- A device tool never runs on the server. The server only routes.
- The liveness probe runs a fixed echo, never a model-authored command, and only
  against the app that holds the conversation's client lock.
- No claim → the existing fast-fail error text stays exactly as today.
- The claim is per-user and tied to a live connection; a stale claim cannot
  receive work (lazy expiry), so background runs fail fast, not hang.
- Chat-path dispatch is untouched **for the client that advertises the tool**:
  it keeps the broadcast/park/watchdog/approval path byte-for-byte. The device
  channel is used when no conversation SSE client is attached, and additionally
  when one is attached but cannot run the tool (it did not advertise it) and
  the tool is not in `"ask"` mode.
- A viewer must never answer for a call the channel is executing: the
  `device_dispatched` flag plus `dropInFlightDeviceResults` are the two sides
  of that rule.
- Progress is advisory: it can never resolve, cancel, or extend a call, and a
  report for another user's request publishes nothing.
- Reported progress suppresses the unresponsive memo. Silence arms it. The two
  are distinct facts and the model is told which one happened.
- An executed result is never re-run to deliver it: it is stored and POSTed.
  A 404 drops it, so a turn that moved on is never answered twice.
- Heartbeat sends are best-effort and stop when the app's status client is
  dropped; a legacy app that never answers behaves exactly as before.
