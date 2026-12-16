# Invariants

Facts about the systems around this gateway that a change must respect. Each one cost a
review round or a live failure before it was written down; the pull request in brackets is
the evidence. Read this before changing `pkg/channels/slack`, `pkg/channels`, `pkg/routing`
or `helm/`. Add a line when a review finds a new one.

## Slack

- **A Slack timestamp identifies a message only within its channel.** Process-local turn
  slots, prompts, parked messages and retained output use the routing key
  `(channel, channelID, threadID)`, matching the durable row. Equal timestamps in different
  channels must remain independent. Inspection modals carry their source channel; a modal
  without that metadata must be reopened (#653).
- **Nothing a person waits on lives only in memory.** A message parked for a sign-in or an
  approval and an interrupted task live in the thread's row (`Entry.Held`) and nowhere else;
  the sign-in's PKCE verifier is derived from its signed state. A new piece of per-thread
  state a restart must not lose goes there too (#132, #648).
- **Conversation input is stored before Slack is acknowledged.** Slack sends nothing
  again after the events `200` or the Socket Mode envelope's acknowledgement, so a message for a
  conversation is written into the thread's inbox (`held.inbox` in its row) before either goes
  out. It leaves the inbox atomically with its A2A task record, or once dispatch is done with it
  (parked, refused), in the write that keeps what dispatch parked of it; one that cannot be
  queued because five messages wait already, or that waited 24 hours, is answered privately.
  Failed preparation returns HTTP 503 or leaves the Socket Mode envelope unacknowledged, and
  releases both dedup reservations so a retry can store it. Notices are best effort. A command word is answered after the acknowledgement, and a `stop` or
  `mute` that rejects an open approval card is queued after it too: a crash in between leaves
  the card open (#528).
- **A mention inside a thread arrives twice**, as `app_mention` and as `message.channels`.
  A gate on the plain-message copy must skip text that mentions the bot, or it answers the
  mention twice (#307).
- **Only the agent picker opens a conversation.** The slash command and the Ask an agent here
  shortcut bind the thread's agent before they dispatch; dispatch answers any other message
  whose thread names no agent with the help and writes nothing. A new entry point that opens a
  conversation binds the agent first, and a notice that says how to start one names the slash
  command (`slack.slashCommand`), never a mention (#514).
- **Slack acknowledges an interaction before the gateway acts on it.** The 200 goes out,
  then the handler runs in the background. A test that sends the next message on the ack
  races the write; wait for the write's own side effect, such as the `response_url` rewrite
  that follows a grant (#287).
- **A thread's conversation is its initiator's.** Its Session is started under the
  initiator's identity, through agent-manager's `start_session` as that person; a granted collaborator's turns run under their own token and reach
  that session through the thread's Session share (#350). Letting a person in is the
  initiator's consent decision, taken through the Allow prompt; no entry point grants a
  newcomer as a side effect (#279).
- **kagent answers NotFound to anyone who is not the session's creator.** A lookup, delete
  or share revoke under a collaborator's token without a share gets NotFound for a session
  that exists. Never read that as "gone": do not clear the binding, report a reset or log a
  revoke on it. Only the creator's token, or a share, makes the answer mean something (#356).
- **kagent 2.0 reports a task's token usage as a lifetime total.** Every runtime (kagent,
  claude, codex) writes `https://kagent.dev/extensions/usage/v1` on the status update that ends
  an execution and on the stored task's metadata, covering the whole task: a later value
  replaces an earlier one, never adds to it. A turn counts what a total adds to the last one it
  saw, from the stored task's total when its stream continues a task. The per-call
  `kagent.dev/a2a/usage` the Go ADK still writes on artifacts is not read: only the kagent
  runtime writes it, and beside the total it would count a call twice (giantswarm#39525).
- **A turn that an approval resumes streams the approved call's result, not the call.** The
  call arrived in the turn that asked for approval. The writer of the resumed turn takes it
  from the pending task (`approvedCalls`, replayed at the start of `run()`), and that replay
  is what puts the call, and the tool `call_tool` really ran, in the tool log. Without it the
  result reads "`call_tool` result" (#370).
- **Payload fields change shape between message kinds.** A block element's `text` is a
  string in rich text and a `{type, text}` object in a button; PagerDuty posts carry both.
  Decode leniently: accept both shapes, and a type mismatch in one field skips that field,
  never the whole read (#288).
- **A `response_url` ephemeral appears in the channel view**, not in the thread pane. A
  tester who looks at the thread sees nothing (#288 live test).
- **A `response_url` replacement of an ephemeral stays where that ephemeral is.** With the
  thread's `thread_ts` and `replace_original: true`, a sign-in card in a thread became the
  confirmation in the thread. The Sign in click reaches the gateway seconds before the link
  completes, so its `response_url` is there in time (#346 live test).
- **Slack applies a new OAuth scope only on re-install** of the app. A manifest change alone
  changes nothing on an existing install (#288, `UPGRADE.md`).
- **A mention notifies only when the message is posted.** A mention that `chat.update` adds
  to a message sends no notification, so a notice that names a second person does not ping
  them (#332).
- **The composer keeps a message that starts with `/` for Slack's own commands**, in a DM
  too, so such a message reaches the bot only after a mention. The gateway's own commands are
  plain words for that reason: a message that
  is exactly `usage`, `help`, `agents`, `login` or `logout` runs that command wherever the bot reads,
  `mute` does the same in a channel thread, and `stop` in a thread with a running turn. No in-message slash command is
  served any more, so a message that starts with one goes to the agent. The Slack API sends
  `/stop` as text, so a test through the API does not show this (#339 live test).
- **A suggested prompt that starts with `/` never reaches the bot.** Slack runs its text as
  a Slack command, the same as the composer, and it removes a leading space first, so
  `" /agent"` fails too. A prompt whose message is exactly one command word does run that
  command, because Slack sends it as an ordinary message (#344 live test on glean).
- **A `response_url` from a button on a normal message replaces that message.** A refusal
  sent through it overwrote the public roster for everyone. Answer such a click with a
  thread-scoped ephemeral, and send `"replace_original": false` on every `response_url` reply
  that is meant as a new message (#343 live test).
- **A streamed message that holds text is refused near 13,800.** Slack answers an append or a
  stop with `msg_too_long` once the message outgrows about 13,800 characters of text, so the
  12,000-character cap leaves a margin. A `task_update` step would count toward the same limit
  as a card (about 90, plus 160 per field, plus its JSON-escaped characters), far more than its
  characters, and an update's `output` and `details` add to the card rather than replace it
  (#358, replays on graveler, 2026-09-28).
- **Every message in a served channel reaches the inactive-thread gate.** That path is the
  most frequent one the gateway runs; it costs at most one store read (#307). A reply under the
  bot's own message (`parent_user_id`) costs one more: the lookup of a decision it may answer or a
  conversation it belongs to, one record under one id (#360, #369). A message the gate admits
  costs one read-modify-write more before Slack is answered (a GET and a compare-and-set on Valkey),
  its place in the thread's inbox; a mention or a direct message, which skip the gate, cost that read too and
  write only into a conversation. One the gate drops writes nothing (#528).
- **Some Slack errors are permanent: the same call gets the same answer however often it is
  sent.** The bot token is refused (`account_inactive`, `invalid_auth`, `not_authed`,
  `token_expired`, `token_revoked`); the token may not do it (`missing_scope`,
  `not_allowed_token_type`, `team_access_not_granted`); the channel or the thread is gone or
  closed to the bot (`channel_not_found`, `invalid_thread_ts`, `is_archived`, `not_in_channel`,
  `restricted_action`, `restricted_action_non_threadable_channel`,
  `restricted_action_read_only_channel`, `restricted_action_thread_locked`,
  `restricted_action_thread_only_channel`, `thread_locked`); the message or the change is refused
  (`as_user_not_supported`, `cant_delete_message`, `cant_update_message`,
  `compliance_exports_prevent_deletion`, `edit_window_closed`, `invalid_blocks`,
  `message_not_found`, `msg_too_long`, `no_text`). `slackErrorClass` holds the table; a reply
  write refused with one is not retried: the rest of the reply is dropped, and the failure note
  comes when the agent ends the turn. Any other error, a network error, a 5xx, a 429 past its
  `Retry-After` budget or a code the table does not name, keeps the retries. A stream's
  `msg_too_long` roll-over and a branded post's unbranded retry come before the table (#530).
- **Some Slack refusals say the call's effect is already in place.** `already_reacted` on
  `reactions.add`, and `no_reaction` and `message_not_found` on `reactions.remove`, count as
  done; on any other method `message_not_found` is permanent (#530).

## Thread state and the store

- **Delivery records outlive task execution when channel output remains unacknowledged.** `TurnDeliveryRecord`, `Recovery` and `DeliveryProgress` describe channel delivery, independently of A2A task state. `AcknowledgeDelivery` retires a settled delivery without completing its task. The stored keys `resume`, `delivered`, `Resume` and `Subject` remain compatible with existing thread rows and held messages.
- **A channel sender ID remains stable during email resolution.** `SenderID` keys access and replay; `SenderEmail` supplies display attribution and is not stored. Authentication uses bearer-token claims.
- **The routing store is the single source of truth for thread state.** Slack history is
  never read to recover an agent, an initiator or a grant (#272). Reading a thread to hand
  its messages to the agent is a different purpose and is documented as such (#288).
- **Every update of a thread's row is atomic.** Memory uses a mutex and Bolt a write
  transaction. `Store.Update` on Valkey uses compare-and-set and writes only
  when the row is unchanged since it was read and runs `mutate` again otherwise, so a closure
  resets what it reports to its caller on every run; otherwise a retry keeps the outcome of an
  attempt that was not written (#652).
- **Valkey expires and evicts silently.** The gateway acts before a row's expiry, never on
  it; a row that must outlive its conversation carries its own longer TTL (#307).
- **The Session request id is `SynthesizeContextID(channel, channelID, "", threadID, agentRef, workspace)`**
  with an empty user slot, and the workspace hashed only when one is chosen. It is the
  controller's idempotency key: change it, and every live thread asks for a session the
  controller does not hold (#320, #428). Three things move it, and the row's
  `request_generations` then names the generation the thread's next start of that agent and
  workspace takes, hashed with the base id; a base without an entry is the request id itself.
  A start that agent-manager answered with a Session of another Agent (#655), a Session
  deleted from under the thread's binding, by a reset or elsewhere, and a start agent-manager
  refused because its request id belongs to a deleted Session the row kept no record of: kagent
  keeps the request id of a Session deleted on request and refuses a start under it
  (`request_id belongs to a deleted Session`). Its sweeps release only the request ids of the
  Sessions they delete themselves, so nothing releases the request id of one deleted on request
  (#662). The refused start goes again once under the next generation, in the same turn (#579).
- **An A2A call is routed by its tenant and the message's context id.** The tenant is the
  Agent, `namespace/name`; the context id is the Session's id, which the controller reports as
  its `context_id`. There is no routing header, and a call whose context id names another
  Session is refused.
- **A thread's mute is the row's `muted_at`, its own field, not part of `held`.** The
  inactive-thread gate reads it from the one row it already reads, so the gate path still costs
  one store read. The mute's write also drops what waited in `held` from before it (#410, #648).
- **The row is the only copy of `held`.** The inbox, the interrupted task, the workspace choice
  and every parked message (for a link, an Allow or a workspace check) are read from and written
  to the row, one compare-and-set per change, by whichever process a message, a click or a
  sign-in reaches (#528, #648). Parking a message takes it out of the inbox in the same write,
  and a release moves it back in one write, so the row never holds a message twice; dispatch
  then returns `errInputMoved` so the inbox does not settle a message a release may already
  have put back. An Allow writes the grant and the move together. A link callback names a
  person, not a thread, so the process serving it reads every live row for their parked
  messages. A workspace choice is known by the
  time it was opened. Workspace selection uses the thread's turn lock and moves all its
  messages into the inbox in one compare-and-set. Only the workspace name is stored;
  dispatch obtains a fresh grant before starting its Session. A collaborator passing the
  workspace check moves their messages and the triggering input into the inbox atomically (#677).
- **A URL elicitation prompt is one record in the elicitation prompt store.** The record
  (`store.ElicitationPromptRecord`, `klaus-gateway:elicitation:<id>` on Valkey, `elicitations`
  on bolt, 30 minutes) holds the person it
  asks and its continuation: muster's elicitation with the call it answers, plus the Session
  start message, paused task, review decision, decision answer or conversation reply it holds.
  *Done*, *Not now* and muster's return mark it answered with one compare-and-set, so of two
  answers on any processes one continues it (#650).
  - The return link's `prompt` value is the id and a random key; the record keeps only the
    key's SHA-256, compared in constant time.
  - Claiming runs as adapter lifecycle work: a stopped adapter claims nothing. One answer allows
    one continuation attempt; a crash during it is not replayed, since tool calls can have side
    effects.
  - A Session start's surfaces (waiting line, DM card, prompt ids) live in the thread row's
    `held`. Posting and settling them hold the lock `session-connect:<thread key>`, so a stale
    post cannot overwrite another process's settlement. If the lock is unavailable, no prompt is
    posted and the person is told to try again; if only the surfaces cannot be written, the
    posted prompt still works and the failure is logged.
  - muster retries send `requestState` back unchanged and use a fresh random JSON-RPC id, so
    the original call and its retry from another process never share one; the SDK workaround
    and its upstream exit are in `docs/development.md`.
- **An inbox snapshot is rechecked under the turn lock.** Two processes can read the same
  next message; only one may dispatch it. A stale reader cannot park input that has already
  left the inbox. Thread access is checked again when parking, and an access decision checks
  the current initiator inside the same write as its grant or deletion (#679).
- **Persistence reports committed transitions before delivery is scheduled.** Thread access
  approval and account-link release return whether input was queued; their callers wake the
  inbox only after the row commits. Held input, thread permissions and mute state share one
  transaction helper. An update confined to unchanged held input does not refresh the row's
  lifetime (#679).
- **Mute cleanup keeps messages newer than the mute command.** A new mention can be parked or
  queued before the mute's write lands. Sign-in, consent and inbox queues compare each message
  timestamp with the command's timestamp; newer input survives, and the inbox message the
  muting process runs keeps its slot (#668, #648).
- **Delivery deduplication records acceptance, not execution.** The `event_id` and the
  message's (channel, ts) are reserved as `store.DedupRecord` entries for 5 s. Successful
  preparation before acknowledgement sets `Accepted` and retains the keys for two hours,
  covering Slack's [default delivery window](https://docs.slack.dev/apis/events-api/#delayed-events-retry).
  Delayed Events is not enabled by the app manifest; enabling that optional Slack setting
  requires longer retention to cover its hourly retries for 24 hours.
  Failed preparation releases its reservations; another delivery waits within its inbound
  deadline for the outcome. Valkey decides whether a stored key is live using server-side
  expiry, independent of the reading pod's clock. A dedup store failure bypasses further
  deduplication for that delivery with a warning; durable inbox insertion must still succeed.
  This is best-effort deduplication: an outage, expired reservation or crash between an
  acknowledgement and its command's execution can still duplicate or lose that command (#649).
- **A thread's turn is held through its turn lock on Valkey.** Taking a thread's turn takes the
  lock `turn:<routing key>` (valkeylock under `klaus-gateway:lock:`, 5 s validity, extended every
  2.5 s) along with the process's own slot; a lock another process holds is a busy thread. A lost
  lock ends this process's stream with `channels.ErrTurnLockLost` and leaves the task running and
  its record in place, as a shutdown does. Task registration cannot replace another task,
  and delivery writes and completion acknowledgements match the task ID. A terminal event
  buffered by the facade does not acknowledge Slack delivery: the record stays until the
  adapter flushes the reply or posts its pending prompt. Recovery refreshes the task and its
  delivery cursor after acquiring the lock. Every 15 s a process attempts to recover the
  recorded turns whose lock no process holds. A `stop` or `mute` for a turn another process holds
  calls A2A `CancelTask` as the person the turn runs for, checking that the response confirms
  `canceled`; it needs their link on every
  process: the `secret` link store. The lock is judged against each pod's clock: pods whose clocks
  drift apart by more than its validity can both hold a thread. This is a lease-based lock,
  without fencing: a paused process or an in-flight Slack request can outlast ownership,
  and a Valkey failover that loses lock keys can admit two holders. Slack delivery and the
  cursor write are separate operations, so exactly-once delivery is not guaranteed. Memory and bolt serve one
  process, whose slot is the lock (#647).
- **Pod shutdown leaves time for endpoint removal.** Kubernetes removes a terminating pod's
  endpoint asynchronously. The pod's pre-stop hook keeps serving for 10 s before SIGTERM;
  its grace period also covers HTTP draining and the adapter's stop budget.
- **Several Slack replicas need Valkey and the Secret link store.** The chart refuses
  `replicaCount` above 1 with Slack on any other stores, and rolls with `RollingUpdate` only on
  those two and with no link-store claim mounted; otherwise `Recreate`, so pods that do not
  share state never overlap (#651). Inboxes and messages awaiting an account
  link or thread access live in the row. Startup and the 10-minute held-state pass resume
  inboxes and release input whose sender is linked; callbacks also retry transient store
  failures. Valkey `Store.Update` uses
  compare-and-set to preserve concurrent row changes; turn ownership is the turn lock above.
  Parked messages live in the row (#648) and URL elicitation prompts in the elicitation prompt
  store (#650). A pod acting on another pod's turn calls A2A as the turn's person, which needs
  their link on every pod: the Secret link store. Token usage is read from the controller
  (A2A `ListTasks` on the Session), not kept by the gateway, and whether the agent answered in a
  thread is read from its row (#699). State that stays per pod on purpose (#699):
  - `deliveryRecoveryCooldowns` spaces one pod's own retries of a recorded turn. The turn lock
    already keeps two pods off one turn, and a shared cooldown claimed by a pod that then dies
    would hold every other pod off that turn (#690).
  - `accountLinkResponseURLs` holds Slack `response_url`s, which are never stored; a pod
    without the click's URL confirms the account link with `chat.postEphemeral`.
  - `promptPresentationLocks` orders prompt presentation only without a `Locker` (memory or
    bolt, one process); with Valkey the shared lock does.
  - `authorizeModals` maps a modal's view ID to its person. A pod that does not know a modal
    leaves it unchanged until its Refresh, which adopts it for the person who clicked.
  - `threads` holds the running turn's slot, a stop that arrived before the turn registered,
    and the waiters for its end; `inboxes` holds the goroutine draining a thread's inbox. The
    turn lock and the inbox itself are shared; a stop on another pod cancels the task with A2A
    `CancelTask`.
  - `agentSessionTitles` hands the opening message's title to the turn that creates the Slack
    agent session, within one dispatch; a parked or queued copy carries `Opener` and `Title`, so
    a replay on another pod parks it there.
  - `toolLogs` keeps up to 100 calls per thread with their arguments and results, too much and
    too sensitive for the store; the inspect modal says when the turns ran elsewhere.
  - `emailCache` and `displayNames` are caches: a miss costs one `users.info` call.
  Shutdown leaves queued input for recovery on durable stores; the memory store drains until
  exit. Delivery is not exactly once: acceptance of a remote A2A task and its local journal
  cannot be one transaction, so a crash between them can replay input (#528).
- **A once-per-window notice is marked in the dedup store.** The DM redirect, the assistant
  pane greeting, the unserved channel notice and the notices of dropped parked messages (past
  the cap, or by a mute) each mark a key of their own (`notice\x00<kind>\x00<key>`) through
  `UpdateDedup` for their window before they are posted, so a person hears each once per window
  across the pods sharing the store. A mark costs a store read, and a write when no mark is
  live (a GET and a compare-and-set on Valkey), bounded by the dedup store timeout. When the
  store fails, the pod marks the notice in its own memory with a warning, so a person may hear
  it once per pod, and a store failure never suppresses it (#690).
- **The starting-fresh notice follows the binding's clear.** A reply that continues a
  conversation and is refused with `TaskNotFound` asks the controller for the Session it sent
  to. The reply whose compare-and-set clears the binding of a Session the controller no longer
  has posts the notice; a reply that finds no binding, or one bound to another Session since its
  send, posts none. So one reply per lost Session posts it across the pods sharing the store and across
  restarts, with no mark kept anywhere. A crash between the clear and the post loses the
  notice: Slack's `chat.postMessage` takes no idempotency key, so the notice is at most once
  rather than at least once (#695).
- **The controller's create is idempotent per caller and request id.** The same person gets
  the earlier session back; a different person gets a new one (giantswarm#37896).
- **muster revokes a sign-in when a rotated refresh token comes back.** mcp-oauth's reuse
  detection revokes the token's whole family, the token it has just issued included, and
  answers `invalid_grant`. Retrying with the newer token after that fails too, so a process
  must never present a refresh token another one may be presenting: every refresh of a link the
  store holds takes the link's refresh lease first (`pkg/auth/musterlink/lease.go`), and a test stub that answers a replay
  with a plain `invalid_grant` hides the bug (#568).

- **Account-link presentation converges from the thread row.** Ordinary sign-in cards and the
  shared thread notice use recorded message references, prompt IDs and delivery revisions.
  Posting, rewriting and acknowledgment use a separate `account-link:` lock; Slack calls never
  run inside compare-and-set callbacks. Startup, account-link callbacks and the held-state pass
  retry unfinished delivery, including rows with no parked input. A successful account link is
  independent of Slack availability. Authorization URLs, credentials and `response_url` handles
  are not stored in held state. A crash between a Slack post and its reference write can leave a
  duplicate; lock loss can allow stale Slack writes even when their acknowledgment is rejected.
  A successful channel ephemeral settles delivery when its optional DM is unavailable. An
  expired thread notice is updated before its message reference is discarded.

## Tests

- **Flow tests wait with `flowWait`, `waitThreadIdle` and `waitTurnStreaming`**, never with a
  literal duration or a `time.Sleep` (#285, #287).
- **A step that posts twice is asserted on its second post.** The consent prompt to the owner
  goes out before the newcomer's ack; asserting on the first ephemeral flakes (#318).
- **The Slack package passes `go test -race -count=3`.** A failure only under `-count>1` is
  state shared between tests, not slowness (#285).

## Chart and platform

- **agent-platform forwards its whole `klausGateway` block verbatim, and this chart's schema
  refuses unknown keys.** Deleting or renaming a values key is a major release, and the meta
  chart must admit that major first (#271, #497, #319). The layers are described in
  `docs/deployment.md`, "Where an installation's values come from".
- **A key the chart stops reading stays in `values.yaml` as a documented no-op** until the
  umbrella and the config layers stop sending it; only then does the schema drop it (#320,
  #636, shared-configs#743, #328).
- **The customer BOM in agent-platform pins a component version.** A change to what the
  chart needs from its values must move that pin (#636).
- **agent-platform's golden render compares against current `main`.** Merge `main` right
  before pushing there, and drop a golden-only hold in the same change that lands its
  removal on `main`, or every branch fails the check (#643).
