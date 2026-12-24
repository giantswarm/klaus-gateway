# Slack channel adapter

The Slack adapter lets workspace members talk to the platform's agents from a channel or
from the app's direct message. A conversation starts through the app's slash command or the
**Ask an agent here** message shortcut, both of which open the agent picker; a mention of the
bot outside a conversation, or a message in a new chat, is answered with the help, which says
so. The adapter is disabled by default and must be enabled explicitly.

Two connection modes are supported:

| Mode         | Value        | When to use                                           |
|--------------|-------------|-------------------------------------------------------|
| Events API   | `events`    | Production. Requires a public HTTPS webhook URL.      |
| Socket Mode  | `socketmode`| Development. No public URL required.                  |

## How it fits together: surfaces, sessions, sign-in

Three separate concepts decide where a message appears, which agent session it
lands in, and whether the gateway will act as the user. They are easy to
conflate, so they are described here in one place; the operational sections
below assume this model.

### Surfaces

DMs and channels are two independent surfaces, gated separately:

- `SLACK_DM_MODE` gates the DM surface (`message.im`, in the `D…` channel):
  `serve` (answer, the default), `redirect` (point the user at channels), or
  `ignore` (drop silently).
- `SLACK_CHANNEL_MODE` gates channels: `all` (every channel the bot is invited
  to, the default), `allowlist` (only the IDs in `SLACK_CHANNEL_ALLOWLIST`), or
  `none` (DM-only deployments).

For an **Agent-type Slack app** the DM surface *is* the assistant pane: Slack
replaces the top-level DM composer, so every user message arrives threaded
(`thread_ts` is always set) and plain top-level DMs do not occur. The
per-message-thread DM path applies only to non-Agent deployments.

While a turn runs, the thread carries Slack's **native working indicator**. It
is driven by the agent session's lifecycle status
(`agents.sessions.setStatus`, granular bot token with `chat:write`), which the
adapter sets to `processing` when the turn starts and back to `active` on exit:
normal end, stream error, a stop. Every turn makes that exit call, right after
the `chat.stopStream` that closes its answer. The stop names the same status in
its own `session_status` field, but Slack was observed (graveler, 2026-09-21) to
accept that field without clearing the indicator, so the status call is what
ends the session. A turn that pauses on a HITL prompt — an
approval, an `ask_user` question, a form — ends in `suspended` instead, which
Slack renders as *waiting for you*, so a conversation that needs an answer is
told apart from a finished one at a glance. The user's answer starts the next
turn, which sets `processing` again. Nothing leaves `suspended` on its own, so
the two moments a prompt dies do it explicitly: the 24-hour sweep of pending
tasks releases the sessions of the prompts it drops, and a click on a prompt
the gateway no longer holds (a restart loses them all) releases that thread's
session as it replaces the buttons with `_Already answered._`.
The explicit idle state is mandatory — unlike the legacy assistant status, this
one does **not** clear itself when the app posts, and a session left in
`processing` keeps spinning for up to an hour. Both surfaces get it: DM threads
and channel threads alike, because `channel_id` and `thread_ts` are always sent
(the bot must be a member of the channel).

The indicator carries no text of its own — it says only *that* the agent is
working. While the agent runs tools and writes no prose, it is the only sign of
progress in the thread: the tool calls are not shown in the reply (see
[Message flow](#message-flow)). Installs where the method is unavailable — the
scope missing from the bot token, the wrong token type, or agent messaging
disabled for the workspace — drop the native indicator for the rest of the
process lifetime; the reply is unaffected. A
`not_authorized` rejection (the bot is not a member of that one channel) only
costs that call.

The indicator also carries Slack's **native stop button**, but only for an app
subscribed to the `agent_session_stopped` bot event — the subscription is what
draws the button, so an existing Slack app must have it added by hand (Event
Subscriptions → Subscribe to bot events) before users see it. Pressing it is
equivalent to the `stop` word: the adapter cancels the thread's in-flight turn and
confirms with the context line `Stopped by @presser` in the thread — the notice names the
presser because, unlike a typed `stop`, the press leaves no message of its own,
so it is the thread's only record of who stopped the turn. It carries the same
per-thread access rule as `stop` — only the thread owner and the people they
allowed can interrupt the agent — and refuses anyone else ephemerally, since a
press nobody saw being made should not get an answer the whole thread reads.
Slack does not move the session out of `processing` by itself, so a press that
finds nothing running (a stranded indicator, or one racing the turn's last exit)
sets `active` directly instead of posting anything. A thread waiting on an
approval prompt is left exactly as it is: the button cannot normally reach one,
and in the race where it does, the prompt is still on screen and the user
answers it or types `stop`.

The `processing` call of a conversation's first turn also **names the
session** (`agents.sessions.setStatus` takes a `title`), so the Messages tab
timeline lists conversations as "Investigate CPU alert on gazelle" rather than
untitled. The title is the conversation's opening message, normalised: the bot
mention is
stripped (it addresses the bot, it does not describe the conversation),
whitespace collapses to single spaces, and the result is cut at a word boundary
to Slack's 200-character limit with a trailing `…`. It is sent only with the
turn that opens the conversation — the picker's question, which the slash command
posts as a new root and the shortcut as a reply in the invoked thread — because
Slack applies a title when the call *creates* the session and ignores it
afterwards, which is also what keeps a title a user renamed by hand from being
overwritten. The title is derived when the message is dispatched and sent by the
turn that eventually runs, so an opening message held for sign-in still names
the session once it replays. A question that normalises to nothing sends no title
and leaves Slack to name the session. Should Slack refuse the decorated call, the
status is sent again bare, so a refused title never costs the turn its indicator.

The creating call also **names the session's starter** (`initiator_user_id`):
the thread's initiator, the owner the access rule already keeps in the thread's
routing-store row, falling back to the turn's sender when the turn carries no
owner. Slack applies it on creation only, like the title, so it rides on the
same calls — a turn's `processing` call, or a status set from outside a turn,
which can create a session too — and a thread whose owner is unknown sends
none. It needs no scope beyond the `chat:write` the call already uses.

The same line names the thread's kagent conversation, so both surfaces list the
thread under what was asked in it (see `docs/kagent-a2a.md`). That title travels
on every turn, not just the opener's: the gateway names a conversation when it
creates one, which a turn that switches agents does mid-thread.

### Threads and conversations

- `threadID` is `thread_ts` if set, otherwise the message `ts`.
- A thread is bound to exactly one agent and exactly one **Session** — the
  running conversation the kagent controller creates and owns, which holds the
  agent's memory of that thread (see [kagent A2A](kagent-a2a.md)). The thread's
  first turn starts the session through agent-manager's `start_session` tool,
  called through muster as the person behind the turn, with the agent, the
  thread's request id and the conversation's name; agent-manager creates it at
  the controller as that person, and the session id it answers is what the
  thread binds. A start muster answers with a URL elicitation for (a sign-in, or an approval of
  the start) gets the generic prompt (`docs/slack-hitl-surface.md` section 7), to the person
  alone, with the message held behind it; *Done*, or muster's return, retries the start and the
  held message then runs as the first turn. A retry muster refuses drops the held message. Once
  a start went through behind its prompt (after *Done*, muster's return, or the person's next
  turn in that thread), each other thread where the same person waits on a Session start runs
  its held message as a new call: what muster asked (a sign-in to a server) is often the
  person's, so muster runs that start too, or asks again and the thread is prompted again.
  That thread's own *Done* then continues nothing. The
  hold is an elicitation prompt record in the routing store for 30 minutes, so a click or muster's return
  reaching any process continues it. A collaborator whose turn would start the
  owner's Session (nothing bound yet) meets the owner's challenge: they get a private note
  naming the owner and no link, and the owner's own next message gets the prompt. The start
  is idempotent per person and
  thread, so a retried first turn — the binding was not written, the process died
  in between — gets the same session back instead of a second one. The session
  id and the agent ref are written into the thread's row, every later turn of the
  thread is addressed to that session, and a gateway restart keeps the mapping on a
  persistent store (`valkey` or `bolt`), because the row carries it, not the process.
- **Only the agent picker opens a conversation**: the slash command (in a channel or in
  the direct message) and the **Ask an agent here** shortcut (on a message, for its thread).
  Any other message that finds no conversation in its thread — a mention on a channel
  message or under an alert, the first message of a new chat in the assistant pane, a reply
  after the conversation ended — starts nothing: it is answered in its thread with the help
  reply, led by "No conversation is open here, so your message did not reach an agent. Here is
  how to start one.", and nothing is written to the store, so the thread stays free for the
  shortcut. A command word with a mention (`@bot agents`, `@bot help`, `@bot login`) is still
  that command. A row the store cannot read is not "no conversation": the message is not
  handled and its author is told, as for any store outage. In the direct message, every
  conversation is one the slash command opened, and a "New chat" of the assistant pane sends
  its first message to the help. The suggested prompts the manifest pins there are therefore
  the slash command with a question: Slack runs a message that starts with `/` as a Slack
  command (see `invariants.md`), so the click opens the picker with the question filled in.
- The session is started under the thread **initiator's** identity, and kagent
  lets only its creator act on it. A granted collaborator's turn runs under the
  collaborator's own token and reaches the session through an **Session
  share**: the first collaborator turn mints a read-write share under the
  initiator's token, and every collaborator turn after that presents it as
  `x-share-token` next to their own bearer. The agent, and muster behind it,
  act with the collaborator's rights, and the collaborator is named to the agent
  as attribution. The conversation stays the initiator's, which is why a
  newcomer needs the initiator's consent — the access prompt — before their
  message runs (`applySessionOwner` in `pkg/channels/slack/slack.go`).
- The share is kept in the thread's row, sealed with AES-256-GCM under a key
  derived from the OBO link-store key, so a copy of the row does not hand out
  the share. A collaborator turn uses the stored share without the initiator's
  token, so it keeps working after the initiator signs out. The gateway revokes
  a share when the thread moves to another agent, and when a turn finds the
  conversation ended; deleting the session, as a session reset does, removes
  its shares at the controller. Only the session's creator may revoke its
  shares, so a turn that does not hold the creator's token (a collaborator's
  while the creator is signed out, or the picker's turn that restarts an ended
  conversation) leaves the share valid and logs it.
- The share is minted to expire after the thread's lifetime (`--thread-ttl`).
  A collaborator turn replaces a share that expires within the renewal window
  (an hour, or half the thread lifetime when that is shorter) under the
  creator's token and revokes the old one. With the creator signed out, the
  turn keeps using the old share until five minutes before it expires, and is
  refused from then on, so a turn does not start on a share that runs out
  under it. With `--thread-ttl 0` the share is minted without an expiry, and a
  controller that predates share expiry ignores the lifetime: in both cases a
  share stays valid until revoked.
- A thread has one share for all its collaborators, and only the gateway holds
  it. Who may use it is the thread's access list: the gateway sends a turn with
  the share only for a granted user.
- When the thread holds no usable share (none yet, or one expired) and the
  initiator's token cannot be minted, the gateway refuses the collaborator's turn and tells the thread that
  the initiator has to be signed in. Such a turn is not sent, so it neither
  clears the binding nor posts the starting-fresh notice.
- A collaborator whose turn opens the thread's binding while the initiator is
  signed out starts the session under their own token. The row records that
  collaborator as the session's creator (`instance_creator`): their turns need
  no share, and every other person's turn in the thread, the initiator's
  included, is a collaborator's turn that borrows the creator's token for the
  share. A row without a recorded creator reads as the initiator's. The row's
  fields keep their stored names (`agent_instance_id`, `instance_creator`,
  the share's `instance_id`): they hold the Session's id and creator.
- A collaborator's turn that finds the session's history corrupt deletes the
  session through the share, the same recovery an initiator's turn runs, and
  the thread's next turn starts a fresh session (below); without the share or
  the creator's token the reset is refused and the thread is told to start a
  new one.
- **A Session the controller will not share takes its owner's turns only.** kagent's
  `CreateSessionShare` (1.11.1 and later) refuses a share of a Session whose Agent's Harness
  may run code a turn leaves behind (every runtime but `kagent`), or whose Agent is gone,
  with `FailedPrecondition` and a reason written for the person it is shown to. A
  collaborator's turn meets that refusal when it asks for the thread's share: the turn is
  not passed on, and the thread is told the controller's reason. The row records it
  (`share_refusal`, bound to the session and dropped with the binding), so later
  collaborator turns are refused from the row, and a newcomer is answered privately with
  the same reason instead of the initiator getting an access prompt. The gateway reads no
  Harness and names no runtime: which agents share their Sessions is the controller's
  decision.
- The agent still sees the session creator in `X-User-Id` on a collaborator's
  turn (kagent#2459), so anything that names the person from that header names
  the initiator.
- **When the session is gone.** Two cases clear only the binding fields of the row;
  the thread keeps its agent, its initiator and its grants, and the next turn creates
  a fresh session under a new request id: the controller keeps a deleted session's
  request id and refuses a start under it, so the same write records it as spent
  (`request_generations`, [kagent-a2a.md](kagent-a2a.md)). A session the controller
  no longer has is found when a reply that continues a conversation (not the message
  that opens one, nor an answer to a paused task) is refused with `TaskNotFound` and
  the controller confirms the Session is gone: the reply whose write clears the
  binding gets the starting-fresh notice ("The earlier conversation in this thread
  was not found, so the agent starts fresh."), once across the processes sharing the
  store, and its message goes to a fresh Session in the same turn. A reply into a
  thread that has no binding gets no notice. A `ResetSession` after a corrupt history posts the corrupt-session notice
  instead — "An earlier interrupted turn corrupted this conversation's history … I've
  reset the session: please resend your message …" — so the person knows to resend.
  A session deleted where the row keeps no record of it — agent-manager deletes the
  session of a start it refused, such as one muster would not bind to the person — is
  found by the next start: agent-manager refuses its request id, and the start goes
  again once under a new one, so the turn, or the message a workspace prompt held and
  replays after the choice, runs without a resend.
- **The thread's earlier messages go to the agent.** When a conversation opens inside a thread that
  already has messages — the **Ask an agent here** shortcut, a roster row's Select, both of which
  open the picker on that thread — the adapter reads that thread once, on the opening turn, and hands
  the messages written before the opener to the agent as a labelled part of its own (`[thread
  context shared by <name>: N earlier messages in this thread, oldest first]`, one line per message
  with a UTC time and the author's display name). Every human's message is shared; of the bots,
  only the ones `slack.contextBotIDs` names by Slack `bot_id` or `slack.contextBotNames` matches by
  bot profile name (the alerting integrations; `*-alertmanager` admits every installation's
  Alertmanager app, each with its own `bot_id`). The profile name is the Slack app's own bot name;
  the name a post sets is whatever it posts under and never admits a bot; any other bot's post is left out, and the
  catch-up of a muted thread admits the same authors. Either list admits posts only in threads the gateway can
  read, which are those in channels its bot is a member of: for alert posts to reach an agent, the gateway's bot is
  invited to each alert or incident channel it should serve. An allowed bot's alert is flattened out of its attachments
  and blocks, which is where PagerDuty and friends put the text; `<@U…>` mentions become names; the
  gateway's own posts and content-less events are left out; files are named, never downloaded. At
  most 12,000 characters, oldest dropped first, root always kept — a constant, not configuration;
  there is no message limit, so a thread of many short messages is handed over whole. The read
  itself is bounded to ten pages of the Slack API (about 500 messages); a thread longer than that is
  labelled as a partial read rather than presented as its newest messages. The picker offers a
  checkbox ("Include the earlier messages in this thread", ticked) so the person starting the
  session can leave a noisy thread out; it carries no count, because counting would mean reading the
  thread before the modal opens and Slack kills the trigger after three seconds. A conversation
  that starts its own thread (the slash command) has nothing earlier to read, and a DM is never
  read at all, whichever entry point opened the conversation — the shortcut included, which Slack also offers in a DM: the
  assistant pane roots every chat at an anchor of Slack's own, so there is no thread there that
  predates the conversation, and the only earlier messages are the person's own and the bot's.
  Nothing is posted in the thread for this, and later turns read nothing: they are turns of the
  conversation already. One 5-second budget covers every call the transcript costs — the paged
  thread read and the display-name lookups behind it — so a rate-limited Slack cannot hold the first
  reply: past it an author is named by their Slack ID, and a read that failed outright leaves the
  turn running without a transcript and the person who opened the conversation with one ephemeral
  naming the reason.
- Each thread's durable state — its agent, its initiator, the collaborators the initiator
  allowed, and its Session binding — lives in one row in the routing store, at the
  thread's key (`slack|<channelID>|<threadID>`). It is the only carrier: the gateway never
  reads Slack history to recover any of it — the context read above is a
  different read, for the agent's benefit, and nothing it returns is ever written back. The row has one sliding
  lifetime — `routing.threadTTL` (`--thread-ttl`), 90 days by default, `0` never expires —
  refreshed by every turn. While the thread lives, the initiator and the collaborators they
  allowed instruct the agent without mentioning the bot again and their grants hold. After that
  long without a message the **conversation has ended**: the agent, the initiator, the grants and
  the binding all read as absent, an un-mentioned reply is not answered, a mention is answered
  with the help, and the shortcut on a message of the thread starts it over — the submitter
  becomes the initiator and no grant carries over. Whether
  the agent remembers is the controller's call: its create is idempotent per person and thread,
  so the same person gets the earlier session back while the controller still holds it, and
  another person gets a new one.
- **A reply in a conversation that ended is told so.** The row itself stays in the store for
  twice the lifetime (180 days by default; `0` still never expires), and while it is there the
  gateway knows the difference between a thread whose conversation ended and a thread it was
  never in. So an un-mentioned reply in one of the former, unless it opens with someone else's mention (below),
  gets one private line — "This
  conversation ended after 90 days without messages. Start a new one with `/swarmgeist`, or with
  *Ask an agent here* on a message in this thread." — instead
  of silence. The sentence names the configured lifetime exactly, as the count of the largest
  unit it is a whole multiple of: `--thread-ttl=36h` reads "36 hours", not "1 day", and `90m`
  reads "90 minutes". It is ephemeral, so only its author sees it, every reply gets it, and
  nothing is written to the store for it. A reply that **does** mention the bot gets no notice —
  it gets the help instead, and Slack delivers it twice (as a mention and as a plain
  message), so the notice would answer the same message twice. Past twice the
  lifetime the row is gone and the thread is a stranger again: replies are ignored without a
  word, as for any thread the bot was never in. There is no warning before the end, and no
  sweep: the notice is posted when somebody writes, which is the moment it is useful. A
  thread's row adopts the configured lifetime on its next message.
- **A reply that opens with someone else's mention is not for the agent.** In a channel thread,
  a reply whose first token mentions a person other than the bot (`@alice can you check?`) is
  ignored without a word, even in a live conversation and even while a question or approval is
  pending. A mention later in the text (`ask @alice about it`) does not count, and a mention of
  the bot anywhere in the reply (`@alice @bot look too`) still addresses the bot. Direct
  messages are not affected. Only a person's mention counts: a reply that opens with a user group
  (`@oncall`) or `@here` still reaches the agent.
- **A muted thread is the people's until someone mentions the bot.** `mute` — the word alone, or
  after a mention — from the thread initiator or a collaborator they allowed in, mutes a channel
  thread that has a conversation with the agent, and the gateway says so in the thread ("Muted. I
  won't reply here until someone mentions me."). Anyone else gets the not-permitted note; a thread
  with no conversation ("There is no conversation with the agent in this thread to mute.") and one
  already muted ("Already muted.") are told privately, and the first writes no row. A busy thread is
  muted too: a running turn is stopped the way `stop` stops it, and the note says so ("Stopped and
  muted. I won't reply here until someone mentions me."); an open approval card is rejected the way
  a deny word rejects it, and the resumed task's turn runs on the `mute` message, which does not end
  the mute. That turn runs in the muted thread and may ask again: a repeat of `mute` there stops it
  or rejects its card the same way, and answers "Already muted." for the rest. Beside an open question (`ask_user`, or one without a card) `mute` refuses privately
  ("The agent asked a question here. Answer it, or mention the agent, before you mute."), is not
  sent as the answer, and the thread stays unmuted. A prompt restored after a restart counts the
  same. While the thread
  is muted, a reply that does not mention the bot is dropped before the access check: no turn, no
  consent prompt for a newcomer, no note, and command words without a mention (`usage`, `stop`) go
  with it, and so does the word as an upload's caption. A
  mention passes. A mentioned command word is answered and keeps the mute; any other message
  written after the mute that reaches a turn ends it — in a muted thread that is a mention — and
  the gateway posts "Unmuted. I'll reply to messages in this thread again." and the agent answers,
  and replies without a mention reach it again after that. A newcomer's mention goes through the
  access prompt first: Deny keeps the thread muted, Allow ends the mute. `mute` drops the messages
  parked in the thread — a newcomer's waiting for the initiator's Allow, a signed-out sender's
  waiting for their sign-in, every message queued behind the running turn — in the process and in
  the thread's row, and tells each sender
  privately: "The thread was muted; mention the agent to ask again." A sign-in that completes
  later, on this process or after a restart, replays nothing; an access prompt left open stays,
  and its Allow grants the newcomer and runs nothing, so the thread stays muted. A replay already
  under way — an Allow or a sign-in that took its messages before the mute, waiting for the
  thread's turn to end — runs nothing for a message written before the mute, and its sender gets
  the same note. A message written before the mute that still runs keeps it. The mute is
  cleared before the turn is sent, so a turn that fails leaves the thread unmuted. The turn that
  ends the mute carries what the people wrote while it lasted, read the way an opener reads its
  thread: `conversations.replies` with `oldest` set to the mute's `ts` on every page, the messages
  after the mute and before the unmuting message, the thread root left out by its `ts`, under its
  own label (`[messages written in this thread while the agent was muted: N messages, oldest
  first]`). The same filters, the same 5-second budget and the same 12,000-character cap apply,
  with no root pinned: the newest lines are kept. A read that fails runs the turn without them and
  tells the person who mentioned the bot privately; a mute with nothing written after it adds no
  label. Later turns read nothing. A mention that answers an approval or a question the agent left
  open reaches it as that answer alone, without the catch-up. Muting keeps the agent, the session and the grants, and it is the row's `muted_at` (the
  `ts` of the `mute` message), so it survives a restart on a persistent store and ends with the
  conversation: after the thread lifetime a mention gets the help, and the shortcut starts the
  thread over, unmuted. In a DM `mute`
  is a message for the agent. In a private channel the app reads only mentions anyway, so a mute
  there silences nothing, but the mention that ends it still brings the catch-up of what was
  written meanwhile (read with `groups:history`).

### Selecting a workspace

With workspaces on (`workspaces.toolsPrefix`, see [deployment](deployment.md#workspaces)), a
thread's Session runs in the workspace its initiator picks, or in none; an agent with a default
workspace starts in it unless the initiator picks otherwise. A Session in a
workspace works in its own directory on the workspace's volume, with the workspace's
repositories as read-only mirrors beside it.

- **In the agent picker.** The slash command, the message shortcut and a roster row's Select
  open the picker ([the surface](slack-hitl-surface.md#12-agent-picker-starting-a-conversation)),
  which carries the choice itself: a **Workspace** select under the agent, offered when the
  person has workspaces and the listing (as them, beside the roster) answers within 1.5 s of
  the trigger. **No workspace** comes first, then the workspaces as in the prompt below. It is
  preset to the person's last choice with the selected agent from the picker (**No workspace**,
  or a workspace while it is still listed), else to the agent's default workspace while it is
  listed, else to **No workspace**; the hint says which ("Last used with …", "The default of
  …"). A change of agent redraws the picker (`views.update`) with that agent's preset, its
  default read from the person's roster. On submit a workspace is authorized as the person
  before anything is posted; a denial is answered privately as in the thread below (the
  unreadable repositories, not synced yet, or each provider's sign-in link) with the prompt
  quoted back, and nothing starts. The thread then starts with the choice and is not asked. The
  last choice per person and agent is a row of its own in the routing store (channel
  `slack-workspace-pref`, the person and the agent as its key, the name or `none`, never a grant),
  which ends with the thread lifetime. A picker opened without the select (the listing was late
  or failed) leaves the choice to the prompt, as a mention does.
- **The agent's default workspace.** An Agent carries it as the annotation
  `agent-platform.giantswarm.io/default-workspace` (`<namespace>/<name>`, written by
  agent-manager's `defaultWorkspace`); the roster reads it as the person and takes it only in
  the Agent's own namespace. The message that would ask (below) asks nobody on such an agent:
  it is held, and the default is chosen on it as the initiator's click would, authorized as
  them, without listing their workspaces or posting a prompt. Granted, the Session starts in
  it and the thread says so, with the slash command that picks another ("Working in workspace
  *platform*, this agent's default. To work in another, start with `/swarmgeist` and pick
  it."). A provider or the workspace-manager to connect gets the connect prompt as below, and
  their next mention, once connected, chooses the default again with the held message. Any
  other denial starts nothing and keeps nothing: the initiator alone is told why (the
  repositories they cannot read, not synced yet, the check failed), never that the agent is
  closed to them, that the slash command starts it in another workspace or in none, and their
  message is quoted back. A roster that cannot be read is no default: the initiator is asked.
- **Who is asked, and when.** The initiator's message that would start the thread's Session —
  no Session bound and no choice recorded yet, the message carries none itself, and the agent
  has no default workspace — lists
  the initiator's workspaces (`list_workspaces`, as them). With none, or when they cannot be
  listed, the Session starts without a workspace and nobody is asked (the second case with a
  note in the thread). A listing muster answers with a URL elicitation is no failure: the
  message is held behind the Connect prompt, as a Session start's elicitation is
  (`session_connect_required`). *Done* or the elicitation return requests an accepted retry,
  then replays the message, which lists again and gets the prompt. Otherwise the message is held and the thread gets one prompt. Nothing
  is read from the message: a workspace named in its text neither narrows the offer nor
  picks one.
- **The prompt.** A select of the workspaces, grouped by Organization, each with how long
  ago its last sync succeeded ("platform · synced 3 h ago", "never synced"); a workspace
  being deleted is not offered. Beside it a **No workspace** button. The prompt is a normal
  message in the thread ([the surface](slack-hitl-surface.md#15-workspace-a-new-threads-session)).
- **Only the initiator's click counts.** Anyone else's click is answered privately that the
  choice is the initiator's. A workspace is authorized as the initiator
  (`authorize_workspace`); its short-lived grant goes to `start_session` with the held
  message, which is the Session's first turn. A workspace that is not granted starts
  nothing: no `start_session`, no binding, the message stays held and the prompt open. The
  initiator alone is answered in the thread (ephemeral in a channel, so the channel does not
  learn which repositories exist): a refusal names the workspace and every repository they
  cannot read; one that has not synced yet says so; both offer **No workspace** again beside
  the prompt's select. A provider they have not connected gets the connect prompt, one per provider in
  `authorize_workspace`'s `connect`: its button opens the link muster's `core_auth_login`
  answers, called as the person for the server the entry's `signIn` names; a `signIn` that names
  no muster server (muster holds no grant for that provider) is quoted instead, without a button.
  An `authorize_workspace` muster answers with a URL elicitation gets a
  Connect prompt with muster's message and URL.
  Once connected, their next pick or mention in
  the thread authorizes it again and starts the Session with the held message, as a sign-in
  replays a held message. Each outcome logs a `record` (`workspace_granted`,
  `workspace_refused`, `workspace_connect_required`, `workspace_unavailable`,
  `workspace_check_failed`); repository names are logged at debug only. **No workspace**
  starts the Session without a grant. Every start without a grant tells `start_session`
  `noWorkspace: true`, so agent-manager never starts it in the agent's default instead.
- **After the choice.** The prompt is replaced by the start notice ("Working in workspace
  *platform*, chosen by @…", or "Working without a workspace…"). The choice is written to
  the thread's row with its Session (`store.Entry.Workspace`), so the later turns of the
  thread run on that Session without asking. Messages written while the prompt was open are
  held with it and follow the first message in order. Selection uses the thread's turn lock
  and atomically moves every held message into the inbox. The first carries the workspace
  name, never its grant; dispatch authorizes it again as the initiator and obtains the grant
  for `start_session`. A process can stop between selection and dispatch without losing
  the messages or storing credentials.
- **Collaborators.** A collaborator's turn runs on the initiator's Session, whose directory
  holds clones of repositories the initiator may read. Their first turn on a thread with a
  workspace asks `authorize_workspace` as them on the thread's workspace. A pass is
  remembered in the thread's row by name (`store.Entry.WorkspaceReaders`, never the grant)
  while the thread keeps that workspace, so their later turns ask nothing; another workspace,
  a rebind or a dropped binding forgets it. Anything else is answered to them alone and their
  turn does not run: a refusal names the workspace and the repositories they cannot read, a
  provider they have not connected gets the connect prompt, and a check that could not be
  made says so. A refusal is not remembered: their next turn asks again.
- **A collaborator connecting.** Behind the connect prompt the collaborator's messages are
  held for a day, their last five, in the thread's row (`held.workspace_connect`, by person),
  and the prompt says so; past five they are told the oldest went. Their first turn that
  passes the check, typically their mention once connected, moves the held messages and
  itself into the inbox in one compare-and-set. They run in that order. Any other answer drops
  what is held and says so; a collaborator who never connects has no turn run. The initiator's "allowed" on such a thread says
  the person still needs access to the workspace. Each refusal logs
  `record=workspace_collaborator_refused` beside the outcome's own record. The initiator and
  a thread without a workspace are not asked.
- **Restarts and expiry.** The held messages and the prompt are kept in the thread's row
  (`held.workspace`), so a click after a restart on a persistent store completes the start.
  The prompt expires with its held messages after a day; a click on an expired prompt says
  so, and the next mention asks again. A thread whose Session binding is dropped (a reset,
  the conversation ended) drops its choice with it, and its next Session asks again.

### Two auth layers

These are independent; a user can have completed one and not the other.

1. **The gateway's account link** (`login`, musterlink): binds a Slack user to
   a Giant Swarm identity. The callback enforces an email match between the
   OAuth identity and the Slack profile email. GitHub-backed sign-in releases
   the GitHub *primary* email by default, which is the usual mismatch cause;
   dex deployments can set `preferredEmailDomain` on the GitHub connector
   (supported since dex v2.36.0) so a verified email on the work domain wins
   over the primary. This is what the "Sign in to Giant Swarm" prompt starts.
2. **The agent's own per-backend connector OAuth**, brokered by muster
   (`core_auth_login`): authorizes the agent to call a specific backend as the
   user. It is separate from layer 1 and is triggered by the agent, not the
   sign-in prompt.

Layer 2 is one grant per server whose authorization server is the person's own account (each
GitHub App behind a `*-manager` server, GitHub, Slack, …); muster files it under the person,
so it is given once. The **authorize modal** collects them all in one place before the agent
needs them. It lists every server muster reaches with a grant of the person's (`kind: grant`
in muster's `core_auth_status`), its state, and, shown whole with its domain in bold, the link
that starts the grant with an *Authorize* button opening it; the servers that come with the sign-in itself (token forwarding or exchange)
are a count. Each link is muster's, unchanged; *Refresh* redraws the modal, so a row turns
*Authorized* once its grant is given, and issues new links (muster's live ten minutes). It
opens from:

- the direct message right after the sign-in, when a grant is still missing ("You're signed
  in. 2 tools need your one-time authorization …", button *Authorize all*);
- `/<command> connect` (or `authorize`), anywhere;
- *Authorize all* beside every muster server's Connect prompt's button (a workspace
  provider's Connect prompt offers the provider's sign-in alone). A grant given from the modal
  continues nothing the prompt held: the prompt's own *Done* does, and muster finds the
  grant there.

The modal opens on the click's `trigger_id` with a loading view and is filled by
`views.update` once muster answers. It needs `obo.connectorsEnabled` (the Connect prompts) and
a muster with `core_auth_status` (giantswarm/muster#1507); a muster that refuses the tool as
unknown withdraws the offer until the gateway restarts.

The gateway learns which tool a `call_tool` result belongs to from the result itself: muster
ends the `call_tool` envelope with the dispatched tool (`tool`: `name`, and
for a backend's tool `server` and `serverTool`) and carries it in the result's `_meta` under
`io.giantswarm.muster/tool`. The Inspect agent steps log relies on it, so it needs muster
5.68.1 or later. A result that names no tool still pairs with its call by call id.
The Connect prompt that answers a Session start reads muster's
challenge from the `start_session` answer itself (its structured content, or its text), so it
needs no tool name.

## Slack app setup

Use `deploy/slack/manifest.yaml` to create and configure the Slack app in one step:

1. Go to [api.slack.com/apps](https://api.slack.com/apps) → **Create New App** → **From an
   app manifest**.
2. Paste the contents of `deploy/slack/manifest.yaml` and follow the wizard.
3. After creation, collect the following credentials from the Slack console:
   - **Signing Secret** (Settings → Basic Information)
   - **Bot Token** (OAuth & Permissions → Bot User OAuth Token)
   - **App-Level Token** (Settings → Basic Information → App-Level Tokens) — Socket Mode only

The app subscribes to two bot events:

- `app_mention` — fires when a user `@`-mentions the bot in any channel
- `message.im` — fires for direct messages to the bot

The manifest also declares a slash command (`/swarmgeist` by default; the name is per app and the
gateway does not depend on it), two message shortcuts (**Inspect agent steps** and **Ask an agent
here**; their display names are per app too, the gateway routes on the callback id) and the
`commands` scope they need. Manifest changes are applied by
hand at api.slack.com/apps; adding the `commands` scope to an install that lacks it requires a
reinstall.

## Agent routing

Every Slack thread is routed to a single agent via the A2A executor. A conversation picks its
agent when it opens, and keeps it for life. It opens through the agent picker, which preselects
the default agent (`a2a.defaultAgent`); the picker is reached through one of these entry points:

- **The roster**: `agents` lists the agents as rows: an "Agents" header, how many
  there are and which one the picker preselects, then one row per agent, the default first
  and the rest A–Z: the display name, its tenant, the first sentence of its description, and a
  **Select** button. The roster is the person's own: it is listed as them, across the platform
  tenant, their organizations and every organization's public agents, each time, with no
  agent-manager call. A public agent's tenant is its organization followed by `· Public`
  (`acme · Public`), in the rows, the text list and the picker alike; any person may start it,
  member of that organization or not ([kagent-a2a.md](kagent-a2a.md), "An organization's public
  Agent"). At most 8 rows; the rest are named in the footer. Select opens the same picker as the
  shortcut below, for the thread the
  roster was posted in, with that agent preselected (the default, when that agent has left the
  roster since); a thread that belongs to someone else is refused privately. In a thread that
  already has its conversation the rows carry no button, and the footer points at a new thread.
  The picker's own notices, sent through its `response_url`, keep the roster as a text list.
- **Slash command**: `/swarmgeist [question]` opens a modal with an agent select over the live
  roster (the default agent preselected) and a **Prompt** box, titled "New conversation". On
  submit the gateway posts the conversation root itself, under the app's own identity
  ("@user asked *Agent*:" and the question as a quote), makes the submitter the
  thread initiator, and runs the question as the first turn. It works in a channel and in a direct
  message — Slack offers the command in the agent pane's composer, and the root the submission
  posts is the conversation the pane then shows — but never inside a thread: Slack sends no
  thread with a command, so the conversation always starts on a fresh root (the shortcut below
  is the entry point for an existing thread). In a channel the bot is not a member of, the
  gateway joins public channels and asks for an invite to private ones. Where the gateway does
  not serve direct messages (`slack.dmMode`), the command is refused there privately with the
  redirect notice — under `ignore` too, which drops a *message* without a word: a command was
  typed deliberately, and the picker would otherwise open on a conversation that goes nowhere.
  Slack also offers the command in a direct message between two other people, whose channel id
  looks like any other direct message's; the bot is not in that one, so the conversation cannot
  start, and the submission says where the command does work rather than asking for a retry
  that cannot succeed. Other failures (unknown agent, roster unavailable, channel not served)
  are reported privately to the invoking user too.
- **"Ask an agent here" message shortcut** (⋯ menu → Apps on any message): opens the same picker
  where the command cannot reach — inside an existing thread. The conversation starts in the
  thread of the message the shortcut was invoked on (or in the thread that message roots, when it
  is a top-level one), so an alert another app posted or a running discussion is handed to a
  chosen agent without leaving it. On submit the gateway posts the same question message as a
  **reply** in that thread, makes the submitter the thread initiator, and runs the
  question as the first turn. Two kinds of thread are refused, with nothing posted: one that
  already talks to an agent — reply in it to ask that agent, a second conversation would fork the
  one it has — and one that already belongs to someone else (a `usage` or `stop` typed there
  made them its initiator) — reply in it, so the owner is asked to allow you, since a conversation
  opened by the picker would run in the owner's conversation. Refusals and failures
  are private to the invoker, like the command's. The shortcut works in DMs too when DMs are
  served.

An agent that is installed but whose `Agent` never had a ready revision (no
`status.latestSuccessfulRevision` and its `Ready` condition is not `True`) is refused by the pickers with that reason instead of as an unknown name. The roster lists
selectable agents only, so such an agent has no row to pick in the first place.

A thread's agent binding is not re-derived after a restart — it does not need to be. It lives
in the thread's row in the routing store (see [Threads and conversations](#threads-and-conversations)),
so on a persistent store (`routing.store: valkey` or `bolt`) a restart changes nothing: same
agent, same initiator, same grants, and the same messages held for the thread — those parked
while their sender signs in or while the initiator decides on a newcomer, those queued in the
thread's inbox, and the prompt a paused task waits on. The adapter keeps that held state in the
row's `held` field, and only there: every part of it is read and changed in the row through
compare-and-set, by whichever gateway process a message, a click or a sign-in reaches. A
sign-in or an Allow moves the person's parked messages into the thread's inbox in one write,
so of two processes serving it one does; the inbox runs them in order under the thread's turn
lock. A sign-in, an Allow or an Approve after a restart replays or resumes as it would have
before it, a sign-in completed while no process moved the messages (during a shutdown) replays
at start, and the queued messages run at start, in order (see [Message flow](#message-flow));
a `mute` drops the thread's parked and queued messages from the row in the write that mutes it,
and a replay of a message written before the thread's mute runs nothing
(see the muted-thread entry under [Threads and conversations](#threads-and-conversations)).
Parked and queued messages and a paused prompt still expire after 24 hours. A parked or queued
message is stored without its sender's token and without attachment bytes it can download again.
Link callbacks retry transient store failures within the adapter's recovery window. The
10-minute held-state pass also releases input from linked senders and restarts queued inboxes,
so work left by a stopped process does not require another message or a restart.

Account linking connects a Slack user to their sign-in identity. **Allow** grants that user
permission to instruct the agent in one thread. These are application controls, separate from
an OAuth authorization grant and from MCP URL elicitation. The internal `ReleaseReason`
records `account_link` or `thread_access` for replay failure reporting; it is not a protocol
field. A2A tasks waiting for input retain their task ID when resumed; the kagent HITL extension
also retains the prompt request ID to identify the particular interruption being answered.
The gateway never reads Slack history — no
`conversations.replies`, no re-parsing the opening message or the slash command's root — to
recover any of it; the routing-store row is the only carrier. On `routing.store: memory` a
restart loses this state: every conversation is gone, a plain reply in one gets no answer, a
mention gets the help, and the thread is free for the shortcut again. On any store a
thread nobody has written in for `routing.threadTTL` has ended, agent and all: a mention there
gets the help, and the shortcut starts it over (see [Threads and conversations](#threads-and-conversations)
for what the agent may still remember and for the notice an un-mentioned reply gets meanwhile).

The turn that opens a conversation posts no notice of its own: the agent's first reply, under
the agent's name, is the first sign of which agent joined the thread. The picker's branded echo
(the slash command's root, the shortcut's reply) names the agent up front, because there the
agent was chosen before any message existed.

| Flag | Env var | Required |
|------|---------|---------|
| `--a2a-default-agent` | `KLAUS_GATEWAY_A2A_DEFAULT_AGENT` | Yes (when Slack is enabled) |

The adapter refuses to start without it. The name is not checked at startup: the picker
lists the roster, and an agent that is not on it is reported to the person privately.

The help, the channel intro, the assistant-pane greeting and the notices name the slash
command as the way to start a conversation. Slack sends the command's name only with an
invocation, so it is configured: `slack.slashCommand` (`--slack-slash-command`,
`SLACK_SLASH_COMMAND`), `/swarmgeist` by default as in `deploy/slack/manifest.yaml`. An app
whose command is named differently sets it, or the help names a command Slack does not run.

Example Helm values:

```yaml
slack:
  enabled: true
a2a:
  enabled: true
  defaultAgent: sre-agent
  namespace: kagent
```

## Running in Events API mode (production)

1. Create a Kubernetes Secret with the credentials:

    ```bash
    kubectl create secret generic slack-credentials \
      --namespace klaus-gateway \
      --from-literal=bot-token='<Bot User OAuth Token>' \
      --from-literal=signing-secret='<Signing Secret>'
    ```

2. Enable in Helm values:

    ```yaml
    slack:
      enabled: true
      mode: events
      secretName: slack-credentials
    ```

3. Set the **Request URL** in your Slack app (Settings → Event Subscriptions) to:

    ```
    https://<your-domain>/channels/slack/events
    ```

    Slack sends a URL verification challenge on save; the adapter handles it automatically.

## Running in Socket Mode (development)

Socket Mode uses a WebSocket connection; no public URL is required.

1. Enable Socket Mode in the Slack app (Settings → Socket Mode).
2. Create the App-Level Token (Settings → Basic Information → App-Level Tokens). Grant the
   `connections:write` scope.
3. Provide the credentials as environment variables or in a secrets file:

    ```bash
    export SLACK_BOT_TOKEN=<Bot User OAuth Token>
    export SLACK_SIGNING_SECRET=<Signing Secret>
    export SLACK_APP_TOKEN=<App-Level Token>
    ```

4. Start `klaus-gateway` with:

    ```bash
    ./bin/klaus-gateway \
      --slack-enabled \
      --slack-mode=socketmode
    ```

## Credential precedence

Credentials are resolved in this order (later sources win):

1. Secrets file (`--slack-secrets-file`, default `~/.config/klausctl/gateway/slack-secrets.yaml`)
2. Environment variables: `SLACK_BOT_TOKEN`, `SLACK_SIGNING_SECRET`, `SLACK_APP_TOKEN`

The secrets YAML format:

```yaml
bot_token: <Bot User OAuth Token>
signing_secret: <Signing Secret>
app_token: <App-Level Token>   # socketmode only
```

`bot_token` and `signing_secret` are always required. `app_token` is only required in
Socket Mode.

**Note:** Do not commit Slack tokens to the repository. The CI gitleaks scan will fail on
any string that begins with `Slack bot`, `Slack app-level`, or `Slack user`.

## Message flow

1. Slack delivers an event to `/channels/slack/events` (Events API) or via WebSocket
   (Socket Mode).
2. The adapter ignores bot messages and messages with a subtype, with one exception:
   `thread_broadcast` (a thread reply the author also sent to the channel) is a normal human
   reply and is routed like one. It processes `app_mention`, `message.im` and, for replies
   in a thread that has its conversation, `message.channels` events.
3. The `@mention` prefix is stripped from `app_mention` text before routing.
4. The routing key is `(channel="slack", channelID=<Slack channel ID>,
   threadID=<thread_ts or ts>)`.
5. The thread's row in the routing store names its agent and its Session. The picker's
   submission wrote the agent when it opened the conversation; a message in a thread whose
   row names no agent is answered with the help and goes no further. The thread's
   first turn creates the session and records it; every later turn is addressed to it, so
   every participant in the thread talks to the one conversation. See
   [Threads and conversations](#threads-and-conversations).
6. The gateway forwards the turn through the A2A executor to the thread's Session — the
   agent the row names.
7. Progress is shown by adding a working reaction to the triggering message. On success the
   working reaction is removed with no residual emoji (default); set
   `SLACK_CLEAR_REACTION_ON_DONE=false` to swap in a done reaction instead. A failed turn always
   swaps in the failed reaction. A turn with no triggering message (a button or form resume, a
   resume after sign-in) gets no reaction; neither does any turn once Slack refused
   `reactions:write` (the refusal is remembered until the process restarts). No message stands
   in for the reaction: the thread's working indicator shows that the turn runs, where Slack
   accepts the agent session status (on an install where it does not, such a turn shows nothing
   until its answer streams). Without a reaction, a failure note, an empty-output note and the
   restart notice post as messages in the thread; a stop or a pause on a prompt posts nothing of
   its own.
8. The whole turn is streamed into **one** Slack message with the streaming API:
   `chat.startStream` opens it, `chat.appendStream` adds what has accumulated since the last
   tick (one second), and `chat.stopStream` closes it with the answer's last words, naming
   the session's exit status. Slack animates the message while the stream is open.

   The stream carries a list of typed **chunks**, not a plain text field: the answer and the
   agent's interim narration (the prose it writes before firing a tool call), as
   `markdown_text` chunks in the order the agent produced them. The stream opens at the first
   narration passage or answer text, whichever comes first.

   **The tool calls are not in the reply.** A call and its result go to the thread's tool log
   alone, which the **Inspect agent steps** shortcut shows with the arguments and a result
   preview. A turn that only calls tools opens no message until it writes prose. A call that
   needs approval shows in the log twice: in the turn that asked for approval, without a
   result, and in the resumed turn, with the call and its result.

   A reply whose tool calls include failed ones — a result the tool or the runtime reported as
   an error, ❌ in the log; an approval request is not one — ends with one muted line that
   counts them, `⚠️ 2 tool calls failed`, and a **Show tool calls** button. The button opens
   the thread's **Agent steps** modal for the person who clicks it, as the shortcut does:
   the click brings the `trigger_id` a modal needs, and the thread is the clicked message's.
   Line and button are a context block and an actions block the final `chat.stopStream`
   adds below the streamed text (its `blocks` argument), so they are part of the reply and
   everyone in the thread sees them. It counts every failed call of the reply, also one the
   agent recovered from with a later call, and starts from zero for each reply; after a
   gateway restart during the turn, it counts only the calls after the restart. The button
   stays in the thread, but the calls it opens are kept for 24 hours only; a later click
   opens the modal with the "No tool activity is kept" notice. A reply that
   rolls over carries it on its last message; a turn without prose has no reply to carry
   it, and a final stop that fails loses it.

   Each append carries only what is new, and answer text is sent up to the last whitespace
   boundary — an unfinished word waits for the next append, so nothing is ever half-written.
   Replies over 12,000 characters roll over into a further streamed message; the intermediate
   close carries `processing`, so the working indicator stays on mid-answer. Slack refuses a
   streamed message near 13,800 characters of text (see [invariants](invariants.md)), so the
   12,000 cap leaves a margin. Should Slack still answer `msg_too_long`, the full message is
   closed and the rest continues in a new one in the same flush, whose size then bounds the
   turn's later messages. Every narration
   passage ends in a paragraph break, so two passages — or a passage and the answer after it —
   never run together in the message body. Narration counts toward that per-message limit like
   any other prose, but never toward the answer length the delivery record carries — a process
   continuing the turn after a restart replays the answer, not the narration, so the two are
   counted separately. In a channel the stream names the
   person it answers (`recipient_user_id` + `recipient_team_id`); in a DM it names nobody,
   which is what Slack requires there. Each streamed text run is rendered once — the A2A
   artifact update's append/replace semantics are honoured, so the Go ADK's re-send of a
   finished run does not duplicate it — and runs separated by tool calls are separated by a
   paragraph. A Slack refusal while
   rendering never fails the turn: flushes keep retrying until the agent finishes, a message
   Slack closed under the app gets one replacement stream, and only a final flush that still
   fails is reported in the thread (the reply is incomplete, with the failed reaction) while
   the turn still counts as completed. A refusal no retry fixes (`channel_not_found`,
   `is_archived`, `invalid_blocks`, a revoked token, …; the table is in
   [invariants](invariants.md)) is not retried: the rest of the reply is dropped, and the
   thread gets that note when the agent ends the turn. Pressing Slack's stop button ends the
   stream on Slack's side: the adapter learns it from the `stopped_by_user` its next call is
   answered with and stops writing — quietly, since the button's own "Stopped by @user" notice
   already tells the thread. `/metrics` counts the lifecycle as
   `klaus_gateway_slack_stream_total{event}` (`started`, `stopped`, `stopped_by_user`,
   `recovered`); `chat.startStream` and `chat.stopStream` are tier-2 methods, about 20 calls
   a minute for the whole app, so those rates are what says how close a workspace is to the
   ceiling.

   Throttling itself is counted as `klaus_gateway_slack_rate_limited_total{method,outcome}`:
   one per call made through the Web API client that Slack answers with a 429, under the
   method it answered (`method`) and what the client did about it (`outcome`) — `retried`, it
   waited the `Retry-After` and called again, so nothing failed; or `exhausted`, it gave up,
   because the four attempts ran out or the requested wait was over the 30-second cap, and the
   call failed with `rate limited`. Three Slack HTTP paths do not go through that client and
   are therefore not counted: the Socket Mode `apps.connections.open` handshake, the ephemeral
   posts to a slash command's `response_url`, and the `url_private` file downloads. A retried
   429 leaves no other trace, so any increase here is the early
   warning that a workspace is being paced: alert on
   `sum(rate(klaus_gateway_slack_rate_limited_total[5m])) > 0` for five minutes, then read the
   `method` label to see which call is being held back. Each 429 also writes a debug log line
   with the method, the wait and the attempt.

   Every call through the same client is counted as `klaus_gateway_slack_call_total{method,class}`,
   under how it ended (`class`): `ok`; `permanent`, an error no retry fixes; `retryable`, one
   another attempt may fix (a network error, a 5xx, a 429 past its budget, a code the table
   does not name); or `converged`, a refusal that finds the call's effect already in place (a
   reaction already there or already gone), which counts as done. `retryable` also counts the
   calls a stopped turn cancels, and `permanent` also counts expected steps, such as the `not_in_channel`
   before the picker joins a channel and the `missing_scope` before a branded post goes out
   unbranded. Read both by `method`: an outage shows as `retryable` on many methods at once.

Turns are serialized per thread, and a message for the thread's conversation waits for its
turn in the thread's **inbox**, a queue in the thread's row. The message is written there
before Slack is answered: one store write after the inactive-thread gate's read, in both
transports (the Events API's `200`, the Socket Mode envelope's acknowledgement). It leaves the
inbox in the same store transaction that records its A2A task and recovery data. Deduplication
first reserves the event's `event_id` and the message's channel and timestamp in the routing
store, suppressing redeliveries and the `app_mention` and `message` twins across processes.
Accepted keys are retained for two hours to cover Slack's default delivery window. The
app manifest does not enable Delayed Events; enabling it in Slack requires longer
retention to cover hourly retries for 24 hours. Acceptance
means preparation before acknowledgement succeeded; commands and notices still execute
after acknowledgement and remain best effort. A deduplication store failure bypasses
deduplication with a warning, but does not bypass durable inbox insertion. Failed preparation
returns HTTP `503` or leaves the Socket Mode envelope unacknowledged, and releases both
reservations, allowing Slack to retry;
failed task-record writes are retried while the input remains queued. On a routing store that
outlives the process (`valkey`, `bolt`) the next process runs the inbox in order and recovers
recorded tasks. Inboxes drain after the thread's pending state is restored. Several replicas,
and overlapping pods in a rolling update, are supported on Valkey with the Secret link store
(`docs/deployment.md`); on any other store the chart runs one replica with `Recreate`. A crash
between remote A2A acceptance and recording the task can still replay input, so delivery is
not exactly once. On the `memory` store no next process reads the
inbox, so a process told to stop runs it on until it exits. A message in a thread with no
conversation writes nothing: a reply is dropped at the gate, a mention gets the help. A command
word (`usage`, `help`, `mute`, …) is answered at once, not queued; a `stop` or `mute` beside an
open approval card, which the word rejects, is queued as the card's answer.

- **A message that arrives while a turn runs** waits for it and runs after it, the waiting
  messages in the order they came, each as its sender's turn. Its sender is told privately:
  "Queued. It runs after the reply in progress." Nobody is told the thread is busy.
- **Everything about a message is decided when it runs**, not when it is queued: the access
  check (a newcomer's Allow), the sign-in, a workspace prompt.
- **Five messages wait at most.** The sixth is not queued, and its sender is told so and to
  send it again once the others have run. A message that waits longer than 24 hours is dropped,
  and its sender is told.
- **A prompt waits for its answer.** When the running turn pauses on an approval or a
  question, the messages written before the prompt do not answer it: the next message written
  after it, or a click, does, also when five messages wait, and the waiting messages run after
  the turn the answer resumes.
- **`stop` interrupts the running turn**, and the next queued message then runs. `mute` stops
  the turn too and drops the queue, telling each sender (see the muted-thread entry under
  [Threads and conversations](#threads-and-conversations)).

A button click on a thread whose turn still runs gets the busy notice: a click has nothing to
queue.

### Records

Three structured log records (`record=…`, JSON fields) tell a turn's story; join them on
`thread_id` (the Slack `thread_ts`) and `trace_id`:

- `turn_dispatch` -- the turn is admitted and about to be sent: `agent`, `agent_source`
  (`command`, `shortcut`, `thread`, `task`, `replay`), `slack_user`, `subject` (the resolved
  e-mail), `sub` (the linked muster identity), `channel_id`, `thread_id`, `message_id`,
  `task_id` (on a resume), `resume`, `trace_id`, `dispatch_ms` (since the event arrived).
- `turn_complete` -- one per turn, whatever its end: `outcome` (see
  [deployment.md](deployment.md#observability) for the values), `failure_class` on a `failed`
  or `send_failed` turn (below), `agent`, `slack_user`, `subject`, `channel_id`, `thread_id`,
  `message_id`, `task_id` (the A2A task the controller named), `tool_calls`, `streamed_chars`,
  `retries` (how often the turn was sent again), `input_tokens`, `output_tokens` and
  `total_tokens` (summed over the turn's LLM calls; 0 when the agent's runtime reports no usage,
  which is also when `usage` has nothing to show; `total_tokens` is also 0 for an Anthropic
  model, which reports no total, so the `usage` card shows only in and out), `trace_id`, `error` on a failure, and the phases as
  milliseconds since the events POST (or the Socket Mode frame) arrived: `token_mint_ms`,
  `roster_ms`, `dispatch_ms`, `create_session_ms`, `first_event_ms`,
  `first_text_ms`, `task_done_ms`, `stream_end_ms`, `final_flush_ms`, `total_ms`. A phase that
  did not happen (no session created on a follow-up) is absent. A message that waited in its
  thread's inbox carries the wait in every mark. A turn a
  previous process left running and this one delivered after a restart gets a record too, its
  timeline starting at the delivery. Its tokens are the turn's full total, the calls made before
  the restart included; the previous process's `shutdown` record of the same `task_id` holds only
  the calls it saw, so do not sum the two.
- `session_connect_required` -- a Session start muster asked a sign-in for, the turn ending as
  `connect_required`: `agent`, `slack_user`, `owner`
  (the thread owner the start ran as, on a collaborator's turn), `channel_id`, `thread_id`.
- `a2a_event` (debug level only, `--log-level=debug`) -- one per A2A event a turn receives:
  `event` (its Go type), `task_id`, and `metadata_keys`, the metadata keys of the event, of its
  status message (`message.` prefix) and of its artifact (`artifact.` prefix), never their values.
  It shows which keys a runtime sends,
  for example whether a status update carries `https://kagent.dev/extensions/usage/v1`.
- `turn_retry` -- a fresh turn failed before it showed anything on a failure a second attempt
  may get past, and is sent once more on the same Session: `channel`, `channel_id`,
  `thread`, `agent`, `failure_class`, `error` (the first attempt's). The thread sees only the
  second attempt; `task_done_ms` and `stream_end_ms` are that attempt's. With
  `reason=stream_lost` and `task_id`, the turn's stream broke and the gateway picks its task up
  again ([kagent-a2a.md](kagent-a2a.md#a-stream-that-breaks)): one record per attempt, whose
  `error` is the broken stream's or the previous attempt's.
- `token_refresh` -- a refresh of the person's muster id_token was attempted: `trigger`
  (`ahead` for the background refresher, `turn` for a refresh on the turn's path), `source`
  (`request` when the returned token came from this replica's refresh request, `store` when
  it came from a link another writer stored, `none` on failure), `refresh_requests` (the number
  of refresh requests this replica attempted, including failed ones), `slackUser`,
  `duration_ms`, `expires_in_s`, or `error`. Sum `refresh_requests` to count requests: a
  discovery or lease failure has zero, and a concurrent sign-in can yield `source=store`
  after a refresh request was already sent. These fields are always logged; no flag is
  required. A turn is dispatched only with a token that covers a turn: the
  agent keeps the token it starts with until the turn ends, and muster ends the turn's session
  (and its tools) when that token expires, so a cached token with less than
  `obo.minTokenLifetime` left (`--obo-min-token-lifetime`, 25 minutes by default) is refreshed
  first. The refresher keeps the tokens of the people whose token a turn asked for in the last
  48 hours above that minimum -- every minute it refreshes those within a minute of dropping
  below it, at most once per five minutes per person, under the same per-user lock and through
  the same store write as a turn's refresh, so the rotating refresh token is never raced -- and
  a turn's `token_mint_ms` stays at a cache hit. When the refresher could not reach muster in
  time the turn refreshes as before; a refresh muster refuses drops the link like a turn's
  would, and the person is asked to sign in on their next message. A refresh that returns a
  token with less than the minimum left logs `id_token refreshed below the turn minimum` with
  `min_lifetime_s`: muster's tokens live shorter than the minimum, or muster handed back the
  upstream token it already held. Then every turn gets a freshly refreshed token, shared by the
  calls of one turn within a minute of the refresh.

The same phases feed the `klaus_gateway_turn_phase_seconds` histograms and the outcome and
failure class the `klaus_gateway_turn_total` counter; the trace the records name spans the gateway, the kagent
controller and the actor when `observability.otlpEndpoint` is set.

### Restarts and stopping

A turn ends early for one of two reasons, and the thread can tell them apart:

- **A stop** is the user's decision. The working reaction is cleared, the reply's stream is
  closed where it stands, nothing else is posted, and the task is cancelled at the
  controller so the agent stops working.
- **An error** before any answer text (an agent that did not start in time, a controller
  refusal) marks the triggering message with the failed reaction and posts a note in the
  thread — the emoji alone does not say whether a retry helps, and for a
  conversation the gateway opened itself it sits on the bot's own root message. The note names
  what broke, read off the runtime's error (its `failure_class`):

  | Class | What broke | The note |
  |---|---|---|
  | `tools` | the agent's tool set: the MCP `initialize` or tool listing failed, an MCP server asked for authorization | The agent could not connect to its tools … a retry right now does not help |
  | `platform` | the connection between the gateway, the controller and the runtime (connection refused or reset, gRPC `Unavailable`) | The agent platform could not be reached … a retry right now does not help |
  | `model` | the model or its provider returned an error | The model behind this agent returned an error … try again in a minute |
  | `model` | the provider refused the platform's credentials (Anthropic `authentication_error` or `permission_error`, such as an invalid API key) | The model provider refused the platform's credentials … a retry does not help |
  | `policy` | a gateway policy refused the request (authorization, a prompt guard, a rate limit) | A platform policy refused this request … sending it again does not change that |
  | `connection_required` | the agent's model runs on the person's own provider account (a ChatGPT subscription) they have not connected, so the egress refused to lend its credential: kagent's failure reason `connection_required` (`kagent.dev/a2a/failure-reason` on the failed task's status message), or the refusal's text `credential provider <authority> denied` | Connect your ChatGPT subscription in the Dev Portal to talk to this agent, then send the message again. |
  | `session_start` | agent-manager refused to start the turn's Session for a cause it names and no other note does: a caller it cannot act as, such as muster refusing to bind the Session's sandbox to the person; a start it cannot make or takes as invalid | The agent platform refused to start the conversation: <agent-manager's cause>. Nothing was sent to the agent, and sending the message again does not help until this is fixed. |
  | `session_deleted` | the start's request id belongs to a Session deleted since, and so did the next one the start went again under ([kagent-a2a.md](kagent-a2a.md)) | This thread's earlier session with the agent was deleted, so the conversation did not start again. … Send your message again to start a new session. |
  | `unknown` | anything else | The turn failed before an answer. Send the message again to retry. |

  A fresh turn that fails on `tools` or `platform` before anything of it was shown — the
  controller refused the send, or the task ended `failed` — is sent once more on the thread's
  Session first (`turn_retry`): the runtime sets its tool set and its MCP sessions up
  again on every run, so a connection that broke once may hold the next time, and the
  conversation stays where it is. Only when the second attempt fails too does the note go out.
  A stream that broke is not sent again: the task may still run at the controller, so the
  gateway picks it up again and the reply goes on in the same message, with no note
  ([kagent-a2a.md](kagent-a2a.md#a-stream-that-breaks)). Neither is a HITL decision (the
  paused task it answers is gone once it failed).
  Once the reply has started (narration or part of the answer), the failed reaction marks
  it and one note goes under it: `The turn ended with <a platform error>
  before the agent finished. What it did so far is in the Dev Portal; reply here to try again.`
  It names the class (a tool connection error, a platform error, a model error, a policy
  refusal, an unconnected ChatGPT subscription, or just an error), never the error's text. A stream reset by a controller restart
  (`RST_STREAM`) whose task cannot be picked up again is a `platform` failure.
- **A gateway restart** (a pod restart, a node loss with a grace period) is nobody's decision.
  The thread gets a one-line notice — `The gateway restarted while *<agent>* was working. The
  agent keeps going: its result is in the Dev Portal, and it is posted here when it is done.` — the
  working reaction is cleared, the reply's stream is closed where it stands, and the task is
  **left running** at the controller. On Valkey the process releases the thread's turn lock, and
  any process that finds the turn recorded with no holder (every 15 s, or the thread's next reply)
  takes the lock and delivers it. The new gateway process reads it with A2A `GetTask`,
  delivers a finished or waiting task's snapshot, or uses `SubscribeToTask` while it works.
  If it completes between the read and the subscription, the gateway reads it again.
  Those calls use the same user's freshly minted token and deliver what is left into the thread,
  with the working reaction back on the
  original message while it does. The answer text arrives whole when the task completes (the
  resubscription does not replay what streamed before it), so the process continues the
  reply where its predecessor left it rather than repeating it: the thread's row records, as
  a turn streams, how much answer text has landed and which streamed message it is landing
  in; the continuing process posts only the text after that mark — without the paragraph break
  the cut leaves in front. A message the previous
  process left open is adopted, so the reply goes on in the same bubble; if Slack closed it in
  the meantime the
  rest opens a message of its own. An adopted message is always closed, even when nothing is
  left to add, so it stops animating. A graceful restart closes the streamed message on its
  way out, so a continuation after one always opens a new message. A turn whose whole answer
  had landed before the restart closes with `Done. The reply above is complete.` The start-up recovery keeps
  trying a turn it cannot reach yet (the routing store or the controller not up, muster
  refusing the token refresh while it rolls too) with a backoff from 10 s to 2 min, for as
  long as the turn may run (30 min). A turn it gives up on, or whose user is signed out, gets
  a note that a reply in the thread brings the result — the restart notice's promise does not
  stand — and the thread's next reply delivers it, ahead of that reply's own answer; a task
  the controller no longer has gets a short note instead.

The Valkey lock serializes the gateway's local delivery attempts; it is not an MCP or A2A
protocol feature. Recovery refreshes the stored task and delivery cursor while holding the
lock, and a completed task stays recorded until the adapter acknowledges delivery after its
final flush. A lock error leaves queued input pending. Recovery has no fixed completion bound:
the 15 s scan follows lock expiry, and store, token or controller failures require retries.
The lock has no fencing token, and Slack calls and cursor writes are separate operations.
Clock drift, loss of lock keys during Valkey failover, process pauses and a crash between a
Slack write and its cursor update can still cause duplicate output. The chart's one-replica
limit remains until shared prompt state and the shared account-link store are ready.
Recovery mints credentials only after refreshing the stored resume identity. If that person
is signed out, their task and later input stay pending; another person's bearer is not substituted.
Remote cancellation requires a recorded A2A Task ID. During the earlier startup window,
`stop` reports that cancellation could not be confirmed and can be retried.

The recovery rides on the thread's routing-store binding, which records the task in flight
while a turn runs, and with it what of the reply has landed (`delivered`: the answer text's
length in bytes and the streamed message and its length, written after every flush). It
therefore needs a routing store that outlives the process
(`routing.store: valkey` or `bolt`); with `memory` the record dies with the pod and
the notice says so ("I cannot bring it into this thread"). The pod's
`terminationGracePeriodSeconds` must leave room for the notice: the shutdown drains the HTTP
servers first (up to 15 s) and stops the Slack adapter after that (up to 15 s more), see
[deployment.md](deployment.md#shutdown-and-restarts).

### Progress configuration

| Flag | Env var | Default |
|------|---------|---------|
| `--slack-working-emoji` | `SLACK_WORKING_EMOJI` | `eyes` |
| `--slack-done-emoji` | `SLACK_DONE_EMOJI` | `white_check_mark` |
| `--slack-failed-emoji` | `SLACK_FAILED_EMOJI` | `x` |
| `--slack-clear-reaction-on-done` | `SLACK_CLEAR_REACTION_ON_DONE` | `true` (remove the working reaction without adding a done reaction) |

### Identity, HITL, and channel behavior

- **Commands and notes.** `help` answers with a header, the commands
  grouped by what the person is doing (Start a conversation: the slash command as typed,
  `/swarmgeist [question]`, and the **Ask an agent here** shortcut by its name; In a thread:
  `stop`, `usage`, `mute`; Agents: `agents`, only
  with agent selection; Account: `login`, `logout`,
  only with sign-in), each command as a code
  label with its effect as text, how the command words reach the bot ("Send a command word
  as the word alone, in a direct message or in a thread @Swarmgeist is in; anywhere else mention
  @Swarmgeist first"), and a context line for the **Inspect agent steps** shortcut. A message
  that found no conversation in its thread gets the same reply, led by one line that says so
  (see [Threads and conversations](#threads-and-conversations)).
  The gateway's own notes (a stop, a failure, a refusal, a busy thread) are one short context
  line in Slack's small muted text, written in the third person without emoji: they name what
  happened and the one thing to do next, apart from the agent's answer.
- **`usage` reads the thread's Session from the controller.** It lists the Session's tasks
  with A2A `ListTasks` (the Session as `contextId`), as the person asking, and sums the
  task-lifetime total each task records under kagent's usage extension
  (`https://kagent.dev/extensions/usage/v1`; reasoning tokens count as output): **Last turn** is the most recently
  updated task that records usage, **Session** every task. It reads up to 20 pages of 100
  tasks. A Session with more shows its total as a lower bound, with how many of its tasks
  were read, and no last turn: A2A lists the most recently updated tasks first (§3.1.4) but
  kagent lists the oldest first (kagent-dev/kagent#3789), so the unread tasks may hold it. The
  gateway keeps no usage of its own, so every replica answers the same and a restart loses
  nothing. A message in a thread with no Session, a top-level DM message among them, is told
  which thread the command reads. Someone with no account link is told, ephemerally, to
  `login`; someone the controller refuses the Session to is told so. A controller that does
  not answer gets a try-again note.
- **Every command is a plain word.** `usage`, `help`, `mute`, `agents`, `login` and `logout` are read
  from a
  message that is that word alone, in any case and with trailing punctuation (`Login.`), so they
  need no slash and no mention wherever the bot reads: a DM, or a thread it is in. The gateway
  owns no in-message slash command: Slack's composer keeps a message that starts with `/` for
  its own commands, so such a message only ever reached the bot after a mention, and one that
  does now goes to the agent like any other text. `stop` is the word with a
  condition: the gateway reads it only in a thread whose turn is still running, and anywhere else
  it stays a message for the agent (see [Restarts and stopping](#restarts-and-stopping)).
  Three messages keep the word instead: a sentence that
  contains it, a caption on an upload, and an answer in a thread paused on a **question** —
  the `ask_user` card, or a question without one, whose typed reply reaches the agent as the
  answer itself — where one word is what the question asked for. There the command is out of
  reach until the question is answered, which is what a question asks for; `mute` alone stays the
  command there, only to refuse (see the muted-thread entry above). A thread paused on an
  **approval card** is not a question: any text beside a
  card is read as a rejection carrying that text, so the word stays the command, the person
  is signed out and the card is left to decide (`slack-hitl-surface.md`). What a gateway serves decides which
  words are commands on it: one without sign-in passes `login` and `logout` to the agent, one
  that lists no agents passes `agents`, and `usage` and `help`, which it answers from itself,
  always work.
- **Per-message branding.** Agent replies and the agent's own confirmation prompts are posted
  under the agent's display name, so they read as the agent speaking
  rather than the app. The name is the `Agent` CR's `ui.giantswarm.io/display-name` annotation
  as the last roster the gateway fetched listed it (no person's token is needed to label a
  reply), falling back to the resource's own name, `sre-agent`. The icon comes from the
  `ui.giantswarm.io/icon-url` annotation the same way, or `a2a.fallbackIconUrlTemplate` keyed
  to the technical name. When no icon is available the app's own icon is kept. An agent whose display
  name is the app's own name (the bot user's profile name, or its handle when `users:read` is
  not granted; compared case-insensitively) is not branded at all: it posts under the app
  identity, so the app and its namesake agent — typically the default agent — never appear as
  two faces with one name in a thread. Swarmgeist's other messages (sign-in, errors, the DM
  redirect, the channel intro) keep the app's default identity. Requires `chat:write.customize`.
- **Inspect agent steps.** The reply does not show the agent's tool calls. To see them,
  invoke the **Inspect agent steps** message shortcut (⋯ menu → Apps) on any message in the
  thread: the gateway opens an **Agent steps** modal for the invoker alone, and posts nothing
  in the thread. Each turn has a header ("Turn 2 · 3 calls"), and each call one short line: a
  status (✅ done, ❌ error, ⏸ asked for approval, ⏳ no result yet), the plain-language title
  with the raw tool name ("via muster" when `call_tool` wrapped it), and a **Show details**
  button. The button redraws the modal (`views.update`, guarded by the view's hash) with that
  call's arguments and result preview open, each in a code block, JSON indented; **Hide**
  closes them. Several calls can be open at once: the modal keeps their entry ids in its
  `private_metadata`, and each redraw reads the log as it is then. A result pairs with its call by
  call id; one the stream gave no id closes the oldest running call of the tool it names (for a
  `call_tool` result, the tool muster reports it dispatched; one that names none closes the
  oldest call muster ran). The log
  is in-memory and bounded: the last 100 calls per thread, kept for up to 24 hours by the
  replica that ran the turn and not surviving its restart. On several replicas the shortcut
  shows the turns the replica that answers it ran; when the thread's row binds a Session but
  that replica holds no log, the modal says the log is with the replica that ran those turns.
  A log of many short turns shows its most recent calls, as
  many as a modal's 100 blocks hold, and says how many it leaves out. When nothing is
  retained the modal says so. Should Slack refuse the modal (its `trigger_id` lives 3
  seconds), the log goes out as ephemeral messages in the thread instead, every call with its
  details, since a message cannot be redrawn like a modal. The shortcut is
  registered in
  `deploy/slack/manifest.yaml`, next to **Ask an agent here** (which starts a
  conversation in the message's thread, see [Agent routing](#agent-routing)); changing the
  manifest requires re-syncing the app config at api.slack.com/apps. Slack lists a shortcut
  under "Connect to apps" in the ⋯ menu only once a person has used it; the first time it is
  behind "More message shortcuts…".
- **HITL follow-up.** A tool-approval card shows Approve / Deny only. A reply in the thread is
  routed to the paused task: a plain "approve"/"deny" decides, and any other text resolves it as
  a reject carrying the text. The Go ADK runtime does not give that text to the model
  (giantswarm/kagent-upstream#71).
- **Channel intro.** When the bot is added to a channel it posts a one-time introduction
  (requires the `member_joined_channel` bot event). It says how a conversation starts — the
  slash command, whose picker preselects the default agent, named by its roster name, and the
  **Ask an agent here** shortcut — and ends with how to reach `help`. The assistant-pane
  greeting does the same for the slash command and also points at `agents`. Both name the bot
  by its mention, so each Slack app shows its own name.
- **Sign-in prompt.** An unlinked user's first message is answered with a "Sign in to Giant
  Swarm" card: the agent runs its tools with the person's permissions, the link lasts 15
  minutes, and a last line that depends on the trigger ("Your message runs as soon as you sign
  in." for a held message, "Sign in, then click the button again." for a button click, nothing
  for `login`). In a channel the prompt is ephemeral, so only that user sees the link. An
  ephemeral reaches only a Slack client that is open when it is sent, so the same card also
  goes to the person's DM with the app, led by a line that links the thread it was asked in;
  it waits there for a client that was closed. A later message of the person's in the thread,
  30 seconds or more after the last prompt, re-issues the ephemeral and refreshes the DM card
  to the fresh link in place, so the DM holds one live card. A
  context line in the thread names who the thread waits for and where the link is ("Waiting
  for @Pau to sign in to Giant Swarm (the sign-in link is in a direct message from the app)";
  the parenthesis is left out when a DM could not be sent), carries no link, and gives the
  ephemeral something to render against. The
  thread has one notice for every unlinked user in it: it adds a second person, drops each
  person who signs in, and once nobody waits it names who signed in ("@Pau signed in to Giant
  Swarm"). Its users and message reference live in the thread row, so another process or
  a restarted gateway can update the notice. In a DM the prompt is a
  real threaded message and lands in the Slack
  Assistant pane. Once the link completes, a DM prompt is rewritten in place to the
  signed-in confirmation; replay is independent of that confirmation. A channel prompt is an ephemeral and has no message id: it is replaced with the
  confirmation through the `response_url` of its **Sign in** click, and when that click did not
  reach this process (or the replace fails) the confirmation is a fresh ephemeral to the same
  user. The sign-in link is per-user and the
  callback also verifies the OAuth identity's email against the Slack profile email. The
  link in the button expires after 15 minutes; a message sent after that gets a fresh
  prompt. A recorded DM prompt is updated in place with a fresh link; a channel prompt cannot be
  updated through `chat.update`, so the fresh ephemeral says the earlier link expired instead, and its DM card
  is refreshed to the fresh link. Messages sent
  before
  signing in are held and replayed after the link completes, unless a `mute` in their thread
  dropped them; only the last 5 per thread are kept, and the user is told when earlier ones
  are dropped.
- **Transient sign-in failures.** When a linked person's token cannot be minted right now —
  muster's token endpoint or the gateway's link store not answering — they get an ephemeral
  "Your Giant Swarm sign-in could not be refreshed" notice and their message is not held;
  the sign-in prompt is reserved for people with no link. `login` answers the same way when the
  link store is not answering. When muster's token endpoint does not renew the sign-in, `login`
  says so and posts the sign-in prompt: a new sign-in issues a new refresh token and does not
  depend on the stored one. `logout` reports a sign-out the link store refused instead of confirming it. The gateway
  keeps a process-local copy of every link it has served, so a store outage does not reach the
  people it already knows and a refresh token the store failed to take is written later rather
  than lost (see `deployment.md`, "OBO link store").
- **One conversation per thread.** A thread is bound to one agent and one Session, which
  its initiator created. A granted collaborator instructs the agent in that conversation under
  their own identity, through the thread's Session share, so their actions are attributed
  to them (see [Threads and conversations](#threads-and-conversations)).
- **Surfaces.** DMs and channels are controlled independently. `SLACK_DM_MODE` selects the DM
  behaviour: `serve` (answer DMs, the default), `redirect` (a polite pointer to channels), or
  `ignore` (drop silently). `SLACK_CHANNEL_MODE` selects the channels served: `all` (every
  channel the bot is invited to, the default), `allowlist` (only the channel IDs in
  `SLACK_CHANNEL_ALLOWLIST`, comma-separated), or `none` (DM-only deployments). A mention in a
  channel outside the allowlist gets a one-time ephemeral notice, and the slash command and
  the shortcut are refused there privately; the channel intro and all
  other activity are suppressed there.

## Egress refusal notices

With `refusals.enabled` (`--refusals-enabled`), the creator of an agent learns by direct message
from the app when the Substrate egress refuses a destination the agent's egress
does not declare: *Outgoing connection to <host> blocked*, how many attempts in how many
Sessions since when, what they can do about it, and the destination and origin under
*Technical details*. There is one
notice per agent and destination within `refusals.window` (24 h): later refusals inside it rewrite
that message with the new count and time, and the first refusal after it posts a new one. A
second destination of the same agent is a second notice. Nothing goes through Alertmanager.

On Substrate 2.0 a hostname outside the agent's egress policy does not resolve in the sandbox
(`NXDOMAIN`), so the connection never reaches the egress and no notice is sent. A connection to
an IP address the policy does not allow is still refused by the egress and noticed
(agent-substrate/substrate#3228).

- **Remedy.** The notice words it as the Dev Portal's Session alert does
  (`plugins/agent-platform/src/lib/egressCopy.ts` in giantswarm/backstage,
  giantswarm/giantswarm#38814), by the runtime of the Agent's Harness (`spec.harnessRef`; the
  runtime is the Harness spec's one key besides `workload`, `env` and `substrate`):

  | Harness runtime | Remedy | Button |
  | --- | --- | --- |
  | `kagent`, http(s) | You can allow it: add `<origin>` to <agent>’s Extra egress origins. | *Edit <agent>* (`refusals.agentURLTemplate`) |
  | any other (`claude`, `codex`, `byo`): a coding agent | <agent> can only reach the addresses the platform allows for <runtime>. Ask your platform team to allow <host>. | none |
  | not known (the Harness is not found, or the gateway may not read it) | If <agent> needs <host>, ask your platform team. | none |
  | any, raw TCP | No egress setting can allow it. If <host> offers HTTPS, have <agent> use that instead. | none |

  A coding agent's egress is the platform's list for its Harness (agent-manager's
  `harness.egress.<harness>`), which refuses any other origin, so no editor can add one. `<runtime>`
  is the Harness's `ui.giantswarm.io/display-name`, else Claude Code, Codex or Custom image. The
  portal's toolchain remedy is not offered: the gateway does not know whether the installation's
  Sessions mount toolchains. Raw TCP is allowed to no agent: kagent's egress declares HTTP and
  HTTPS origins only, so neither the agent's settings nor the platform's list can add it.
- **Source.** Every `refusals.interval` (1 min) the gateway reads
  `agentgateway_atenet_egress_refusals_total` (one series per actor and destination: `ate_atespace`,
  `ate_actor_name`, `scheme`, `host`, `port`) from the stats port of every pod behind
  `refusals.egressService`, found through its EndpointSlices, and counts each series' increase
  since the previous read; a series it sees for the first time counts whole. The egress folds
  destinations and actors beyond its bounds into `other`, which name nothing to notify.
- **Agent and creator.** kagent names a Session's actor `session-<Session id>`; the gateway asks
  the kagent controller (`refusals.kagentTarget`, gRPC `SessionService/GetSession`) which Agent the
  Session runs, as its own ServiceAccount with a token projected for `refusals.kagentAudience`,
  which the controller admits as its session reader. A Session deleted before the read still
  answers, with its tombstone, which names the Agent, so a short-lived Session's refusal counts
  into its Agent's notice (a kagent that reads tombstones for its session reader,
  giantswarm/kagent-upstream#815; an older one answers `NotFound`). A Session a sweep deleted
  (idle, or its Agent deleted) keeps no tombstone. An actor that is no Session kagent knows (a sandbox's) is
  logged once per increase (`atespace`, `actor`, `scheme`, `host`, `port`, `count`, `reason`) and
  counted as `not_session`. The creator is the email in the Agent's
  `agent-platform.giantswarm.io/created-by` annotation (agent-manager records it); an Agent
  without one is counted (`klaus_gateway_egress_refusals_total{outcome="no_creator"}`) and
  nobody is told. The creator is found in Slack by that email (`users:read.email`). For an Agent
  with a creator the gateway reads its Harness, in the Agent's namespace: one that is not found
  leaves the runtime unknown, one it may not read too, logged with the missing grant; any other
  failure is retried on the next read.
- **Record.** The notice is a record in the review store (`refusal-<hash of agent and
  destination>`, the window as its TTL), so on `valkey` and `bolt` a restart keeps the
  deduplication. A notice Slack or kagent could not take is retried on the next read with the
  refusals since; a creator Slack does not know is not.
- **Outcomes** are counted in `klaus_gateway_egress_refusals_total{outcome}`: `noted`, `failed`,
  `no_creator`, `not_session`.

## Required bot OAuth scopes

| Scope            | Purpose                                               |
|------------------|-------------------------------------------------------|
| `chat:write`     | Post messages, update them, and stream agent replies  |
| `chat:write.customize` | Post agent replies under the agent's own name/icon |
| `reactions:write` | Add/remove progress reactions on the triggering message |
| `im:history`     | Read DMs sent to the bot                              |
| `channels:history` | Required for Slack to deliver `message.channels` events (channel messages) to the bot, and to read a public-channel thread when a conversation opens inside it |
| `groups:history` | The same read in a private channel                     |
| `mpim:history`   | The same read in a group DM                            |
| `channels:join`  | Join public channels on invite                        |
| `files:read`     | Download message attachments (`url_private`) to forward to the agent |
| `users:read`     | Name the bot in help text; required beside `users:read.email` |
| `users:read.email` | Find the person a decision or a conversation is for by their email (`users.lookupByEmail`) |

The `member_joined_channel` bot event must also be subscribed for the channel intro.
`groups:history` and `mpim:history` are new: Slack grants a scope only on re-install, so an app
installed before them keeps working and a thread in a private channel or a group DM answers
`missing_scope` — the conversation opens and runs, without the thread's earlier messages.

## Endpoints

The adapter mounts three routes in events mode (none in socketmode, where the same payloads
arrive as Socket Mode envelopes):

```
POST /channels/slack/events        Events API webhook
POST /channels/slack/interactions  Block Kit clicks, the message shortcuts, the agent picker's view_submission
POST /channels/slack/commands      the slash command
```

Every endpoint verifies the `x-slack-signature` HMAC header using the signing secret and acks
within Slack's 3-second window before doing any work. The events endpoint also answers
`url_verification` challenges with the `challenge` value.

## Account-link prompt recovery

Ordinary account-link cards and the shared thread notice are recorded in the thread row.
The gateway can update them after restart, or when another process serves account linking.
Unfinished updates retry at startup and during the 10-minute held-state pass, even after the
parked messages have run. Prompts expire after 24 hours; their nudge timing remains tied to
the sign-in link lifetime, with earlier ephemeral reissues in channel threads.

Account linking and message admission do not depend on these Slack updates succeeding.
The recorded state contains message references and delivery progress, without tokens or
sign-in URLs. A click's short-lived `response_url` stays in the receiving process; ephemeral
replacement is best effort. Real DM cards and the public thread notice provide durable
confirmation, without putting sign-in links in public messages.

The companion DM in a channel is optional: if Slack refuses it, a successful ephemeral
prompt settles delivery and the notice omits the DM hint. Recovery does not repeat that
ephemeral without a new message from the person. Expiry updates the public notice before
discarding its reference; a failed update remains recoverable on another process.

These are application presentation records, separate from OAuth authorization grants,
MCP URL-mode elicitations and A2A task states. `PromptID` identifies a Slack prompt,
not an MCP `elicitationId`. `LinkedUsers` records completed account links, without
asserting that a credential is still valid or that the person has thread access.

A crash after Slack accepts a new post but before its timestamp is recorded can leave a
repeated card. Pending updates retry after transient errors; delivery is not exactly once.
An accepted Slack request can outlast lock ownership and overwrite a newer rendering.
Rejecting its stale acknowledgment protects the stored state, but cannot fence that Slack write.
Session Connect continuations and URL elicitation have their own lifecycle.
