# The kagent integration: A2A v1 over gRPC, Agents, Sessions

klaus-gateway runs its agent conversations on a kagent API v2 controller. This page describes
the carrier under every channel: how the gateway finds agents, how a thread becomes a
conversation the controller holds, how a turn, a tool approval and a stop travel, and how the
gateway authenticates. The channel guide ([Slack](channels-slack.md)) describes what a user
sees; nothing there depends on the carrier.

## Wire

| Concern | Carrier |
|---|---|
| Turns | A2A v1 over gRPC (`lf.a2a.v1.A2AService`: `SendStreamingMessage`, `GetTask`, `SubscribeToTask`, `CancelTask`) through the `a2a-go/v2` client on its gRPC transport |
| Token usage (`usage`) | A2A `ListTasks` with the Session as `contextId`, as the caller: the task-lifetime total each task records under kagent's usage extension (`https://kagent.dev/extensions/usage/v1`) |
| Agent roster | `kagent.api.v1.AgentService/ListAgents`, with `AgentTemplateService/ListAgentTemplates` for what an Agent takes from the template it references; both are paged, and the gateway reads every page |
| Who may instruct an agent | the controller: `CreateSessionShare` refuses a Session whose Harness is not `kagent` (`FailedPrecondition`), and the gateway relays its reason |
| Starting a conversation | agent-manager's `start_session` MCP tool, called through muster as the person (see below); the gateway never calls `CreateSession` itself |
| Conversations | `kagent.api.v1.SessionService` (`GetSession`, `DeleteSession`, `CreateSessionShare`, `RevokeSessionShare`) |
| Model line (`usage`) | `kagent.api.v1.ModelService/GetModelConfig` |

All of it goes to one gRPC target, `a2a.url`, reached through the platform's agentgateway:
`grpc://host:port` for plaintext h2c (the in-cluster agentgateway Service, e.g.
`grpc://agentgateway.agent-platform.svc.cluster.local:8080`) or `grpcs://host:port` for TLS
(the controller route's public hostname, e.g. `grpcs://agentgateway.<domain>:443`, with `a2a.caSecret` or
`a2a.caFile` for a private CA). The route in front of the controller must carry native gRPC
over HTTP/2, match those services, and preserve the `authorization` and `x-share-token`
metadata.

The gateway makes no REST or JSON-RPC call to kagent and never fetches a `/.well-known`
AgentCard; the kagent service stubs it compiles against are generated from the controller's
protos (see `pkg/kagent/gen/README.md`).

## Identity

Every call is made **as the person behind the turn**: the Dex id_token the Slack account link
mints rides as the `authorization` metadata entry. The gateway never presents its own
ServiceAccount to the controller, so the controller route's JWT policy needs no second issuer,
and a turn without a person's token is refused instead of running as a machine identity.

Discovery is a person's call too. The roster is fetched as the caller on every listing, every
picker and every session start (`ListAgents` and `ListAgentTemplates` with no namespace, which
the controller answers with the Agents of every namespace the caller may list), and nothing of
one caller's roster is served to another: with the controller's `kubernetes` authorization
mode each person gets their own Agents. The `usage` model line is looked up as the caller too.
What is kept is how each Agent looked in the last roster any caller fetched, its display name
and icon, by namespace and name. It labels replies and notices where no person's token is at
hand (branding a reply, the channel intro, the assistant greeting, the notes after a restart),
and it decides nothing about which Agents anyone sees or may use.

## Agents: the Agent roster

An agent is an `Agent` (`api.kagent.dev/v1alpha3`) in any namespace the caller may list:
`a2a.namespace` (default `kagent`) is the platform tenant, an Organization's `org-<name>`
parent namespace is that organization's tenant, and an Agent Platform organization's
organization namespace (`agents-<name>-<random>`) is that organization's tenant, and so is its
public namespace (`public-agents-<name>`), where the organization shares agents with every
person on the installation. It is the runnable pairing of an AgentTemplate (referenced by `templateRef`, or embedded as `template`)
and a Harness (`harnessRef`, or embedded). The roster a channel offers is derived from
`ListAgents`, with `ListAgentTemplates` for what an Agent takes from the template it
references:

- technical name and namespace from the Agent's ref, and the tenant from the namespace,
  which the roster, the picker and the refusal of an agent show beside each agent: `platform`
  for `a2a.namespace`, `organization <name>` for `org-<name>`, the organization's name alone
  for an organization namespace (`Cluster Manager (bumblebee)`), and `namespace <namespace>`
  for any other. An agent of an organization's public namespace shows the organization's name
  followed by `· Public` in the roster and the picker (`Cluster Manager (bumblebee · Public)`),
  so it never reads like the organization's own agent of the same name; the roster lists it
  for every person the controller lists it to, with no agent-manager call. The refusal sends the person to an admin of `the organization <name>` for an
  organization namespace, with `(<parent>)` after it when the text shows the parent.
  `a2a.defaultAgent` is a bare name in the platform
  tenant's namespace (or `namespace/name`). An Agent of the platform tenant is referred to in
  the default agent's shape, so the refs live threads carry keep their spelling; an Agent of
  any other namespace is always `namespace/name`;
- the organization of an organization namespace from its labels, which agent-platform-operator
  writes: `<name>` is `agent-platform.giantswarm.io/organization`, `<parent>` is
  `agent-platform.giantswarm.io/parent`, and a public namespace also carries
  `agent-platform.giantswarm.io/space: public`. A public namespace is its organization's
  second namespace, not a second organization of the same name. An organization's name is unique only in its parent
  namespace: when two organizations the gateway knows have the same name, the parent follows
  the name without its `org-` prefix (`Cluster Manager (bumblebee, giantswarm)`), and so it
  does for an organization named `platform`, which would otherwise read like the platform
  tenant. An organization without the parent label shows its name alone. The text of an
  agent can change on the day a second organization of its name appears. The gateway
  watches the namespaces that carry the organization label with its ServiceAccount (list and watch on namespaces, rendered with `a2a.enabled`) and never
  parses a namespace's name. Until its first list completes, or without a Kubernetes client,
  an organization namespace reads `namespace <namespace>`;
- display name from the `ui.giantswarm.io/display-name` annotation, icon from
  `ui.giantswarm.io/icon-url`, read on the Agent first and on its AgentTemplate when the Agent
  carries none (falling back to `a2a.fallbackIconUrlTemplate` with `{agent}` replaced by the
  technical name); description and `modelConfig` from the referenced template, or from the
  embedded one;
- readiness from the Agent's status: an Agent is offered once it has a
  `status.latestSuccessfulRevision`, the revision the controller creates new Sessions from. It
  stays offered while a newer revision prepares (`Ready=False`, `ActorTemplatePending`, after an
  Agent spec or EgressPolicy edit), as the kagent UI shows it "updating". An Agent without one is
  offered when its `Ready` condition is `True`. An Agent that never had a ready revision is not
  offered; selecting it by name is refused
  with the condition's message (`Agent <name> is not ready: <message>`) in the gateway's log,
  and the channel shows its unknown-agent notice with the roster.

An Agent the caller's roster does not list is refused to them as
`*a2a.AgentNotPermittedError`, which names the Agent and its tenant, and nothing is started:
the controller lists every Agent a caller may use, so one it leaves out does not exist or is
not theirs, and the two are not told apart. The controller's own `PermissionDenied` maps the
same way: on a turn (it reviews every turn's sender against the Agent, a thread collaborator
who reaches the Session through its share included) and on a session start, which
agent-manager answers as `forbidden`. The channel refuses the turn or the picked agent with a
note that names the agent and its tenant; no other agent is put in its place.

The template's `modelConfig` reference backs the `usage` model line through `GetModelConfig`
(`spec.provider/spec.model`).

The gateway reads no Harness. Whether anyone but a Session's creator may instruct an agent is
the controller's answer to `CreateSessionShare`: a `FailedPrecondition` refusal is
`*a2a.ShareRefusedError`, whose reason the channel shows (`ShareRefusal` in
`pkg/a2a/sessions.go`).

## Conversations: one Session per thread

A conversation is a `Session` the controller creates and owns. The gateway binds each channel
thread to exactly one session:

1. The thread's first turn starts the session through agent-manager's `start_session` tool,
   called through muster (`/mcp`, its `call_tool` meta-tool) with the person's own token, the
   same way the gateway calls every muster tool as a linked person. agent-manager runs the
   checks every surface shares — a workspace grant must name its caller — and creates the
   session at the controller as that person, so the gateway has one way to start a session and
   no surface can skip those checks. The call names the Agent (`namespace`, `name`; for an
   organization's Agent, `organization`, `name`, see below), the
   `requestId` = the gateway's synthesized context id (a SHA-256 hex over `channel,
   channelID, "", threadID, agentRef`, followed by the workspace's namespace and name when the
   thread chose one; after a start an older agent-manager spent, or after the thread's Session
   was deleted, a later generation of it, below) and the `sessionName`, for a thread that chose a workspace the
   `workspaceGrant` `authorize_workspace` answered the initiator (a Session keyed to a
   workspace is never started without it), `noWorkspace: true` for every other (agent-manager
   would otherwise start it in the Agent's default workspace, which the gateway chooses itself,
   as the person, with a grant), and no `message`: without one `start_session`
   only creates the session and answers `{session}`, and the gateway sends the turn itself,
   attachments included, over A2A as on every later turn. The tool is
   `<a2a.agentManagerToolsPrefix>start_session`, `x_agent-manager_start_session` by default.
   The controller's create is idempotent per `(creator, request_id)`, so a retried first turn
   — the binding was not written, the process died in between — gets the same session back
   instead of a second one. The answer's session id is what the thread binds, and the gateway
   polls `GetSession` until the session is READY. The controller pins the Agent's latest
   successful revision to the session. An Agent the roster already shows without one is
   refused before anything is started; the controller's own refusal (agent-manager's
   `conflict`) is reported the same way, as the agent being unavailable. A caller muster or
   agent-manager cannot act as (an HTTP 401 or 403 from muster, agent-manager's
   `unauthenticated`, or an `auth_required` without a sign-in link) is a caller without an
   identity, the condition a channel answers with its sign-in prompt. The gateway's muster
   client declares URL mode elicitation on protocol 2026-07-28. A browser interaction muster
   requires, such as a sign-in or a tool approval, comes as an `input_required` result:
   `ConnectRequiredError.URLElicitation` carries muster's message, URL and retry state.
   A muster session on 2025-11-25 sends the same elicitation as the JSON-RPC error `-32042`;
   the client reads both, and a `-32042` retry is the plain call. A tool approval (an `Ask`
   setting) comes the same way. The person is signed in, so the channel answers with its
   Connect prompt, never the sign-in prompt; *Done* (or muster's return) accepts the
   elicitation and the turn runs again.
   A muster that refuses 2026-07-28 and lists 2025-11-25 among its versions is called on
   2025-11-25 through the `initialize` handshake.

   **An organization's Agent.** agent-manager's `start_session` (4.0.0 and later) takes an
   organization's Agent by the organization's name (`organization`) and refuses its namespace
   given as `namespace`; `namespace` is for the installation's platform namespaces only. For an
   Agent outside `a2a.namespace`, except one of a public namespace (below), the gateway asks agent-manager's `list_organizations`, as the
   person, which organization's namespace the Agent is in, and the entry whose `namespace` is
   the Agent's names the organization. A lookup that does not answer (no organizations on the
   installation, the tool not behind muster, an answer that is no listing), or whose answer
   has no entry with the Agent's namespace (the person is in no organization there, or the
   organization is not listed), fails the start before anything is started: the thread gets
   "The conversation did not start: <reason>. Nothing was sent to the agent." The gateway never
   starts an Agent outside `a2a.namespace` by `namespace`, so an Agent in a namespace that
   agent-manager manages besides it (its `kagent.additionalNamespaces`) does not start from
   the gateway. The lookup runs once for each start, and the start's unnamed retry (below)
   names the Agent by its answer; nothing of it is kept between starts, so a first turn costs
   one more muster call for an organization's Agent, and none more for an Agent of
   `a2a.namespace`. A refused token (muster's, or agent-manager's `unauthenticated` or
   `auth_required`) or a URL elicitation muster asks for on the lookup is answered as on the start. A
   start by `organization` whose answer does not name that organization (an
   agent-manager older than 4.0.0 answered it, which drops the argument) is refused: nothing is
   sent to that Session. agent-manager's refusal of the organization (not found, its Agent
   Platform not enabled, or not ready yet) and of an Agent it cannot run is shown to the person
   in agent-manager's own words. So is its refusal of a start for a cause of its own that no
   other error names (`StartRefusedError`): a caller it cannot act as, such as muster refusing
   to bind the Session's sandbox to the person (agent-manager then deletes the Session it had
   created), a start it cannot make or takes as invalid. That refusal stays a caller without
   an identity for the callers that ask (`unauthenticated`), and a Slack turn fails with it as
   `session_start` ([channels-slack.md](channels-slack.md)). A `backend_error` (a backend
   agent-manager could not reach) is a failure classified by its text.

   **An organization's public Agent.** An Agent of an organization's public namespace
   (`agent-platform.giantswarm.io/space: public`; Slack and the A2A server offer it) is
   started by the organization's name and
   `public: true` (`organization`, `public`, `name`), which agent-manager v4.2.0-rc.2 and later
   take. `list_organizations` names no public namespace and lists only the person's own
   organizations, so the gateway does not ask it: the organization is the one the gateway's
   directory of organization namespaces reads from the namespace's labels (the same directory
   that names the roster's tenants), and a person who is no member of the organization starts
   the Agent as every other person does. A first turn costs no muster call besides the start.
   Without the directory (no Kubernetes client, or before its first list) the public namespace
   is not known as one, and the start fails as the lookup above does. An agent-manager older
   than v4.2.0-rc.2 does not take `public`: it drops it and starts the Agent of that name in the
   organization's own namespace, answering without `public: true`, or it refuses the person
   who is no member as not found. An answer without `public: true`, or a refusal of the
   argument itself (`invalid_request: start_session does not take public…`), fails the start
   with "The conversation did not start: starting a public agent needs agent-manager
   v4.2.0-rc.2 or later, and this installation runs an older one. Nothing was sent to the
   agent.", and nothing is sent to a Session it started. Such a Session stays until the
   controller's idle sweep deletes it (`KAGENT_SESSION_IDLE_TTL`; agent-platform sets
   `kagent.controller.sessionIdleTTL` to 336h), and until then the controller keeps the
   start's request id for it and refuses it for the public Agent (agent-manager's `conflict`,
   "request_id was already used for a different Session"; the sweep releases the request id
   with the Session). So the gateway records in the
   thread's row that the request id is spent (`store.Entry.RequestGenerations`, JSON
   `request_generations`: by the start's base request id, the generation the next start takes),
   and the thread's next start of that Agent and workspace takes the next generation: the
   SHA-256 hex over the base request id and the generation, both length-prefixed. After
   agent-manager's upgrade the same thread starts the public Agent. Each try before the upgrade
   spends one more request id, and leaves one more such Session for the sweep. A Session
   deleted from under the thread's binding spends its request id the same way ("Starting fresh
   and resets", below). Every other start keeps the base request id, so no thread without such
   a refusal or a deleted Session changes its Session.
   The record survives a gateway restart on the bolt and Valkey stores, a rebind, a reset and
   the end of the conversation, and goes when the store drops the row (twice the thread's
   lifetime). A refusal by gateway 4.21.0, which kept
   no record, holds the thread's request id until the sweep has deleted that Session. An older
   agent-manager's not-found refusal is shown in agent-manager's own words, as above.

   The start also carries `sessionName`, the conversation's display name: the message that opened the
   thread, rendered on one line and cut at the controller's 200-character limit on a word
   boundary: the line Slack titles its own session with, the mention and the command
   stripped. A message with nothing to name a conversation after — an upload with no caption —
   starts it unnamed, and a name agent-manager refuses (`invalid_request`) is dropped and the
   start retried unnamed, with the same request id and the Agent named as the refused start
   named it, rather than failing the turn. agent-manager refuses a bind muster takes as invalid
   as `invalid_request` too, after it deleted the Session the start created: the unnamed retry
   then meets that Session's deleted request id, and the start ends with the first refusal,
   whose cause the thread shows (`session_start`), and with its request id recorded as spent.
2. The session id and the agent it belongs to are persisted as fields of the thread's row in
   the routing store (`store.Entry.AgentInstanceID` and `.AgentRef`, the field keeping the
   name it is stored under; key
   `slack|<channelID>|<threadID>`, one row for the thread, which its participants share) — the
   same row a channel's own facts about the thread live in, so the binding is written through
   the store's `Update`, an atomic read-modify-write per key against every other writer of
   the row, other gateway processes included. It survives a gateway restart on the bolt and Valkey stores and
   slides with the thread's lifetime (`--thread-ttl`, 90 days by default): every turn refreshes
   the row, and after that long of silence the conversation has ended and the binding reads as
   absent. The row itself is kept for twice the lifetime, so a reply in a thread that ended gets
   a notice rather than silence, and the store drops it after that. The controller keeps the
   session until it is deleted or its idle timeout passes, so a later mention by the same
   person in that thread gets it back through the idempotent create — the request id has no
   per-conversation part — while another person gets a new session and the old one stays in
   the controller unreferenced.

   The thread's workspace choice is part of the binding (`store.Entry.Workspace`, JSON
   `workspace`): a workspace by namespace and name, `none: true` for an explicit "no
   workspace", absent when the thread was not asked. A turn that makes no choice keeps the
   recorded one and its session; a turn whose choice differs starts a new session and records
   it. A thread without a workspace, or with an explicit none, keeps the request id it always
   had, so its session survives the field's introduction.
3. Every later turn of the thread routes to that session. An A2A call names the Agent as the
   request's tenant (`namespace/name`) and the session as the message's `contextId`: the
   controller reports the session's `context_id`, equal to its id, and rejects a message whose
   context id names another session. There is no routing header. The controller assigns the
   task id of a fresh turn; a `GetTask`, `CancelTask` or `SubscribeToTask` names the task and
   the tenant, and the controller finds the session from the task.

The controller runs one task per session at a time. A send it refuses because a turn is still
open carries the ErrorInfo metadata reason `KAGENT_TURN_ACTIVE`, and surfaces to the channel as
the "still working" notice; the gateway goes by that reason, never by the refusal's text. A send
refused with `KAGENT_SEND_NOT_ACCEPTED` never reached the runtime, which was busy with idle work
or had crashed: the gateway sends the same message, with the same message id, again for up to
30 seconds, waiting the refusal's `retryAfterMs` first and doubling the wait up to two seconds.
Any other refusal of the send is the turn's failure, sent once. An idle Session stays `READY`: the
controller suspends its runtime underneath it, and the next send resumes it, so the gateway
never resumes a Session. A Session whose runtime crashed is recovered by the controller on the
next send, answered `KAGENT_SEND_NOT_ACCEPTED` until the runtime is back, when the installation
turns on kagent's `config.sessions.automaticRecovery`; one that
reads `FAILED` is the end of that conversation for the gateway.

**"Starting fresh" and resets.** The controller answers a new task's send into a conversation
it no longer has with A2A `TaskNotFound`, which also covers a Session the caller cannot see and
an Agent that is gone. On that answer the gateway asks for the Session it sent to
(`GetSession`, under the Session creator's token or the thread's share): when the controller no
longer has it (not found, or a Session in `DELETING`) the binding is cleared, and the message is
sent once more, on a fresh Session; the reply whose write cleared the binding gets the
channel's starting-fresh notice first. The clear is the row's compare-and-set, so one reply
clears a lost session's binding across the processes sharing the store; a reply that finds the
thread already bound elsewhere goes on that binding without the notice. A `TaskNotFound` for a
Session the controller still has, or one the gateway cannot ask about, is the turn's failure,
and the binding stays. The answer to a paused task is never sent on a fresh Session. The
controller itself recovers a send it accepted whose runtime stream ended (it returns the
task's waiting or terminal state, or fails the turn), so the gateway adds nothing there. A reply in a thread with no
binding, such as a thread from before the cut-over to Sessions, starts a new session without
the notice. The corrupt-session recovery (`ResetSession`, which also calls `DeleteSession`)
clears the binding too, with its own notice. Both clear only the row's binding fields (`agent_instance_id`, `task_id`,
`resume`, `share`, `instance_creator`, `workspace`) rather than the whole row: the thread keeps its agent,
and any channel-owned facts on the row survive (a Slack thread's initiator and grants), so the
next turn creates a fresh session.

The controller keeps the request id of a Session deleted on request, and refuses a start under
it (kagent's `request_id belongs to a deleted Session`, agent-manager's `conflict`), and
nothing releases it: kagent's sweeps release only the request ids of the Sessions they delete
themselves. So the write that clears
the binding also records the deleted Session's request id as spent, as for a start an older
agent-manager spent (`request_generations`, above): the base request id of the binding's own
agent and workspace moves to its next generation, and the thread's next start of that agent
takes it and gets a fresh Session, also after a gateway restart on the bolt and Valkey stores.
Another agent of the thread keeps its request id and its session.

A Session can also be deleted where the thread keeps no record of it: agent-manager deletes
the Session of a start it refuses after kagent created it (muster refused to bind its sandbox
to the person, the controller mounted no toolchains), a gateway before the record reset the
thread's Session or found it deleted (`UPGRADE.md`), the store dropped the thread's row with
its record (twice the thread's lifetime), or the Session was deleted on another surface while
no reply found it gone. The thread's next start then goes out under that Session's request
id, and agent-manager refuses it (`conflict: requestId … belongs to a session that no longer
exists`; kagent's `request_id belongs to a deleted Session` through an agent-manager older
than 4.1.0). The gateway records that request id as spent too and starts once more under the
next generation, in the same turn, so the turn runs on a fresh Session; the message a
workspace prompt held, replayed after the person's choice, is such a turn. It starts once
more only: a start whose next generation is refused the same way fails, its request id is
recorded as spent as well, and the person's next message starts under the generation after
it (`failure_class` `session_deleted`, [channels-slack.md](channels-slack.md)).

**Shares.** A granted collaborator's turn reaches the initiator's session through a read-write
`SessionShare` the gateway mints under the creator's token (`CreateSessionShare`, with `ttl` =
the thread lifetime) and presents as `x-share-token` next to the collaborator's own bearer on
every call, the session reads and the resume included. The share is revoked
(`RevokeSessionShare`) when the thread leaves the session. How the share is stored and renewed
is in [channels-slack.md](channels-slack.md).

## Human-in-the-loop

A tool bound with `requireApproval: true` (and the agent's built-in `ask_user` question tool)
pauses the task at `input-required`. The pause only carries a decidable request when the
client asked for kagent's HITL extension, so the gateway requests
`https://kagent.dev/extensions/hitl/v1` on every A2A call of a channel (the `A2A-Extensions`
service parameter, gRPC metadata `a2a-extensions`), beside the usage extension
`https://kagent.dev/extensions/usage/v1` it reads. A call of the A2A server requests the
extensions its client requests instead ([a2a-server.md](a2a-server.md), "Extensions"). The paused task's status message then carries a
typed payload under the extension URI in its metadata:

- `tool_approval_request` — `hint`, `tools[]` (`id`, `call_id`, `name`, `args`), optionally
  `nested` (a request propagated from a sub-agent, decided on the child's tools);
- `ask_user_request` — `id`, `questions[]` (`question`, `choices`, `multiple`);
- `url_elicitation_request` — `id`, `server`, `message`, `url`, `elicitation_id`: an MCP
  server's URL elicitation, such as muster's sign-in link for a server the person has not
  connected or muster's approval page for a tool call that asks (kagent relays muster's
  `-32042`). The gateway keeps `elicitation_id` to check it against muster's return
  (`docs/slack-hitl-surface.md` section 7).

`pkg/channels` parses that payload into the `HitlPrompt` the channels render (Approve/Deny,
a choice widget, a form), and the message's text part is the agent's hint. The channel's
answer is a `HitlDecision`; the gateway turns it into the matching response — one approval per
requested tool (all approved or all rejected together, the reason on a rejection), or the
positional `ask_user_response` under the request's correlation id, or a
`url_elicitation_response` with `accept` (the person consents to the interaction) or `decline`, by reading the paused task
(`GetTask`) and building the payload against the request it is paused on. The decision travels
as the HITL payload of a message that **carries the paused task's id**, so the task resumes in
place and nothing is left waiting at `input-required` or `auth-required`.

For URL elicitation, `accept` does not prove that the browser interaction completed. The
MCP server checks its own state when the original request is retried and may request input
again, as defined by [MCP URL mode elicitation](https://modelcontextprotocol.io/specification/2026-07-28/client/elicitation#url-mode-elicitation-requests).

Another client can answer the same task first (Backstage shows the same request). The decision
therefore names the request it answers (`HitlDecision.RequestID`, taken from the prompt: the
URL elicitation's id, the `ask_user` correlation id, or the approval ids). A decision that
reaches a task no longer paused, or paused again on another request, is refused with
`ErrNoPendingPrompt`: nothing is sent, and the late answer cannot decide a request it never
saw. The Slack turn then ends as `prompt_answered`, and the thread reads "This was already
answered elsewhere, so this answer was not sent to the agent."

Slack controls carry both the task ID and the HITL request ID. Task IDs remain unchanged
across repeated interruptions. The request ID is checked before accepting a control and
again when taking its prompt from the thread row. Legacy public controls use the recorded
Slack message timestamp; URL elicitation continuations also check the elicitation ID when
the server supplied one.

## A stream that breaks

A turn's stream can break while its task runs on at the controller: a connection reset, an
agentgateway or controller rollout, an HTTP/2 stream reset. The message is never sent again: a
second message would start a second task beside the first. When the stream fails, or closes
before the task came to rest, and the turn was not stopped, the gateway is not shutting down and
the turn's deadline has not passed, the gateway picks the task up again, as the person the turn
ran as (a collaborator through the thread's share):

1. `GetTask` reads the task. A task still working is resubscribed to (`SubscribeToTask`). A task
   that came to rest meanwhile is rendered from the read: a completed task delivers what the
   channel has not received of its answer, a paused one its prompt, a failed or canceled one its
   failure, with the note of that failure. A subscription to a task that reached a terminal state
   between the read and the subscription is refused (`UnsupportedOperation`), so the task is read
   once more.
2. A resubscription joins the task's stream midway, so its answer text is not streamed: the
   answer is read back when the task completes, and only the text after what the channel already
   received is delivered. Tool activity and narration stream live. The reply goes on in the same
   message.
3. The first attempt runs at once. A failed attempt, a stream that breaks again, or a read of
   the answer that fails, is tried again after 10 s, doubling up to 2 min, for as long as the turn
   may run (30 min); each read is bounded by 10 s. A read that cannot succeed ends the turn: a
   task the controller no longer has, the person's token or access refused, a task larger than a
   gRPC message may be. Before the pick-up the turn ends with the stream's failure, as before; at
   the answer's read, with that read's failure, rather than as a reply that lacks its end.

A runtime that crashed during the turn leaves the task open at the controller, and the thread's
next message waits behind it. So every attempt after the first calls `RevertSession` before it
reads the task: where Substrate reports the runtime crashed, the controller restores it to its
last snapshot and fails the interrupted task, which ends the turn with its failure note. It
leaves any other Session unchanged. A caller who may not update the Session is refused, and the
attempts go on.

A lost worker pod is not such a crash: Substrate restores the runtime on another worker from its
last snapshot, without the running task, and the controller keeps that task working. The thread
then waits until someone stops the turn (`stop`), which cancels the task, or until the turn's
deadline (30 min).

Each attempt to pick the task up logs `record=turn_retry` with `reason=stream_lost` and the
`task_id`, and counts in `turn_complete`'s `retries`. The thread's record of the task in flight stays meanwhile, so a
restart during the pick-up still delivers the turn. A turn a restarted gateway resubscribed to
is picked up the same way when its stream breaks; only its `turn_retry` records show the
attempts, as the timeline of such a delivery begins after the resubscription.

## Stop

`stop` cancels the gateway-side turn and requests server-side cancellation with
[`CancelTask`](https://a2a-protocol.org/latest/specification/#315-cancel-task).
A stop on another gateway process makes that call as the person the turn runs for and
reports success only when the returned Task is `canceled`. Cancellation can be refused.
kagent's Session-creator and Session-share rules determine who may access the task;
those are kagent policy, while [A2A authorization scoping](https://a2a-protocol.org/latest/specification/#131-data-access-and-authorization-scoping)
requires each call to respect the authenticated caller's permissions.
A task paused on a prompt is resolved by a rejection rather than canceled.

Losing the local turn lock closes this process's subscription and preserves its delivery
record. It does not cancel the A2A task: [task and stream lifetimes are independent](https://a2a-protocol.org/latest/specification/#352-streaming-event-delivery).
Recovery uses `GetTask` for finished or waiting tasks and `SubscribeToTask` for active work;
a task that finishes between those calls is read again after the subscription refusal.
`AcknowledgeDelivery` retires the local delivery record after rendering, persisted prompt handoff,
explicit cancellation or a permanent channel refusal. Transient rendering failures retain the record.
Acknowledgment does not change A2A task state. The [glossary](../GLOSSARY.md) defines these local delivery terms.

## Configuration

| Value | Flag / env | Meaning |
|---|---|---|
| `a2a.enabled` | `--a2a-enabled` / `KLAUS_GATEWAY_A2A_ENABLED` | Turn the kagent client on |
| `a2a.url` | `--a2a-url` / `KLAUS_GATEWAY_A2A_URL` | `grpc://host:port` (h2c) or `grpcs://host:port` (TLS) — the controller through agentgateway |
| `a2a.namespace` | `--a2a-namespace` / `KLAUS_GATEWAY_A2A_NAMESPACE` | Namespace whose Agents are served (default `kagent`) |
| `a2a.defaultAgent` | `--a2a-default-agent` / `KLAUS_GATEWAY_A2A_DEFAULT_AGENT` | Agent a turn runs on when the channel names none |
| `a2a.caSecret`, `a2a.caFile` | `--a2a-ca-file` / `KLAUS_GATEWAY_A2A_CA_FILE` | CA bundle trusted for a `grpcs://` target besides the system roots (`caSecret`: a Secret with `ca.crt`, mounted by the chart) |
| `a2a.fallbackIconUrlTemplate` | `--a2a-fallback-icon-url-template` | Icon when neither the Agent nor its template has an icon annotation; `{agent}` = technical name |

Requirements: a kagent API v2 controller serving `api.kagent.dev/v1alpha3` Agents (the
`lf.a2a.v1` and `kagent.api.v1` gRPC services on one port; the generated stubs' pin is in
`pkg/kagent/gen/README.md`) behind a gRPC-capable route that matches `A2AService`,
`AgentService`, `AgentTemplateService`, `SessionService` and `ModelService`, validates the
person's token and preserves the `authorization` and `x-share-token` metadata. Conversations
from before the cut-over are not migrated: the first reply in such a thread gets the
starting-fresh notice.

## Verification

The headless proof runs the gateway from a branch build against a lab controller with a lab
user's Dex id_token forwarded: roster discovery, one streamed turn attributed to the person at
the MCP gateway, one HITL round trip on a template whose
tool binding carries `requireApproval: true` (the task reaches `input-required`, the decision
resumes it, `GetTask` shows nothing left waiting), a stop that `GetTask` reports as canceled
followed by a further turn, and a gateway restart on the bolt store that continues the same
`Session`. Slack itself is verified on a platform installation.
