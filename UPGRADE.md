# Upgrade notes

Breaking or operator-visible changes between releases, newest first. The
`CHANGELOG.md` lists every change; this file covers what an operator has to
do or decide.

A section is headed with the version that ships it (`## 4.4.0 — <title>`). A PR
that adds notes heads them `## Next — <title>`; the change that prepares a release
renames each `Next` to that version, and `make check-upgrade-notes` refuses a
stable release tag while a `Next` section with content is left.

## Next — kagent 2.0 (`kagent.api.v1`) (breaking)

The gateway now calls kagent 2.0's `kagent.api.v1` services, generated from
giantswarm/kagent-upstream at the commit `Makefile.custom.mk` pins, in place of
`kagent.api.v1alpha1`. It works only against a kagent 2.0 controller: a 1.x controller answers
every roster and Session call as unimplemented. It ships with agent-platform 2.0; an
installation on agent-platform 4.x stays on the previous gateway line.

- The route in front of the controller must match `kagent.api.v1.SessionService`,
  `kagent.api.v1.AgentService`, `kagent.api.v1.AgentTemplateService` and
  `kagent.api.v1.ModelService` beside `lf.a2a.v1.A2AService` (agent-platform 2.0's controller
  route does), and still preserve the `authorization` and `x-share-token` metadata. It does not
  need `HarnessService`: the gateway has not called `ListHarnesses` since 4.6.2, whatever the
  4.2.0 note below says.
- A crashed Session is recovered by the controller on the next send only with kagent's
  `config.sessions.automaticRecovery` on (agent-platform 2.0 turns it on). The gateway sends a
  message the controller did not accept (`KAGENT_SEND_NOT_ACCEPTED`) again for up to 30 seconds,
  so the person's message survives the recovery. Without the setting the
  Session reads `FAILED` and the thread's turns fail until the person resets the conversation.
  The gateway no longer resumes Sessions: an idle Session stays `READY` and the next send
  resumes its runtime.
- A reply into a thread whose Session the controller no longer has gets the starting-fresh
  notice and runs on a fresh Session in the same turn, as before, but the check now runs only
  when the controller refuses the send with `TaskNotFound`, not as a `GetSession` before every
  reply. The routing store needs no migration.
- Token counts (`usage`, the turn record's `input_tokens`, `output_tokens` and `total_tokens`)
  come from kagent's usage extension (`https://kagent.dev/extensions/usage/v1`), which the
  kagent, claude and codex runtimes write; a BYO runtime reports no usage unless it implements
  the extension. Output tokens now include reasoning tokens, so dashboards on the turn's output
  tokens may read higher for reasoning models.
- The log record of a thread's Session check is `binding_checked`, in place of
  `binding_reconciled`.
- With Substrate 2.0, the egress refusal notices (`refusals.enabled`) no longer cover hostnames:
  the sandbox does not resolve a hostname outside the agent's egress policy, so the egress sees
  no connection to refuse. Refused IP addresses are still noticed.

## 4.24.0 - gateway replicas spread across nodes

The chart now sets `topologySpreadConstraints` on the gateway pods: one constraint on
`kubernetes.io/hostname` with `whenUnsatisfiable: ScheduleAnyway` and
`matchLabelKeys: [pod-template-hash]`, selecting the release's pods. With several replicas the
scheduler places them on different nodes when it can, so losing one node no longer takes every
gateway pod down; a one-node cluster still schedules them all. Pods already running stay where
they are until the next rollout. An installation that spreads the gateway through `affinity`
sets `topologySpreadConstraints: []` to keep only its own rule, or sets its own list to replace
the default.

## 4.23.0 - several Slack replicas

With `slack.enabled`, `replicaCount` above 1 is now allowed on `routing.store: valkey` with
`obo.store: secret`, and the Deployment rolls with `RollingUpdate` on those stores. The chart
refuses more than one Slack replica on any other combination, and keeps `Recreate` there and
while `obo.persistence.enabled` mounts the link-store claim for the import from bolt: drop it
once the links are in the Secret.

On Valkey with the Secret link store, the next upgrade already rolls instead of recreating,
even at one replica: two pods briefly run side by side, and either may handle a message, a
click or muster's return. Check the Valkey user's prefixes first: `klaus-gateway:route:`,
`review:`, `dedup:`, `elicitation:` and `lock:`, with `GET`, `SET`, `DEL`, `EVAL`, `EVALSHA` and
`PEXPIREAT`. Socket Mode no longer warns when the app has more than one connection.

## 4.23.0 - elicitation prompt keys renamed

The routing store's URL elicitation prompt records, added in 4.22.4, move from
`klaus-gateway:prompt:` to `klaus-gateway:elicitation:` on `valkey` (the routing prefix with
`route:` swapped for `elicitation:`) and from the `prompts` to the `elicitations` bucket on
`bolt`; the gateway drops the old bucket when it opens the database. Records live 30 minutes,
so nothing is moved: a prompt posted in the 30 minutes before the upgrade continues nothing
after it, and its *Done* says to ask again. A Valkey ACL that names `klaus-gateway:prompt:*`
needs `klaus-gateway:elicitation:*` instead, with the same commands; one granting
`klaus-gateway:*` needs no change.

## 4.22.4 - URL elicitation prompt persistence

A URL elicitation prompt (a sign-in or an approval at muster's link, before a Session starts, on
a paused task, a team review, a decision or a conversation reply) now keeps what its *Done*,
*Not now* or muster's return continues in the routing store instead of process memory, for its
30 minutes. On `valkey` each prompt adds a key under `klaus-gateway:prompt:` (the routing prefix
with `route:` swapped for `prompt:`); the Valkey user needs the commands it has on
`klaus-gateway:dedup:` (`GET`, `EVAL`, and `SET` and `DEL` from the update script) on those keys. On `bolt` the prompts go into a new `prompts` bucket. The
record keeps the SHA-256 of the prompt link's return key, never the key.

Valkey shares prompts across replicas; Bolt preserves them for the next process opening the
same file. Memory remains local to one process. A recorded answer permits one continuation
attempt; a crash during that attempt does not automatically retry arbitrary tool calls.

The return link's `prompt` parameter now carries the prompt's id and its key. A prompt posted
by an older gateway continues nothing after the upgrade: its *Done* says the prompt can no
longer continue and the person asks again. The chart still runs the Slack adapter as one
replica.

## 4.22.2 - account-link prompt recovery

Ordinary account-link cards and thread notices now persist in the routing row and retry
unfinished Slack updates after restart. Existing rows need no migration; cards posted by an
older gateway have no recoverable message reference. Rolling back can discard the new
presentation sections, while existing parked-message sections retain their encoding.
The chart still requires one Slack replica with Recreate updates.

## 4.22.2 - Slack prompt request binding

Approval and question controls identify the exact HITL request, including repeated
interruptions of one A2A task. Older public controls are accepted only from their recorded
Slack message. An older URL elicitation's **Not now** control may be rejected because it
cannot identify its request; reply `Not now` in the thread or use a newly posted prompt.

## 4.22.1 - canonical Muster metadata keys

Run Muster 5.68.1 or later, or 6.0.0-rc.25 or later on the 6.0 candidate line.
The gateway reads tool identity from `io.giantswarm.muster/tool` only.

## 4.22.0 - Muster metadata keys

The gateway accepts both `io.giantswarm.muster/tool` and the legacy
`muster.giantswarm.io/tool` key when identifying a dispatched tool. Upgrade the
gateway before deploying a Muster release that emits the canonical prefix.

## 4.22.0 - a Slack thread's turn is held through a lock on Valkey

On the `valkey` routing store, a Slack thread's turn now takes a lock under
`klaus-gateway:lock:` (the routing prefix with `route:` swapped for `lock`), held for 5 s and
extended while the turn runs. A process that finds the thread held by another one treats it as
busy; a lock error also leaves queued input pending. A `stop` or `mute` on another process
requests cancellation through the controller. Recovery scans every 15 s and can resume a
recorded task after its lock expires; token, store and controller failures delay recovery.
The Valkey user needs `EVAL`, `EVALSHA`, `SET`,
`GET`, `DEL` and `PEXPIREAT` on those keys. The chart still runs
the Slack adapter as one replica. The new `lock_lost` outcome of `klaus_gateway_turn_total`
counts turns a process gave up after losing the lock.
The lifecycle log record remains `task_left_running` for a running task preserved through
shutdown or lock loss. A waiting or terminal task whose delivery journal is preserved uses
`task_delivery_preserved`.

This coordinates delivery through one Valkey primary; it does not provide fencing or
exactly-once Slack delivery. Keep pod clocks synchronized and the Valkey lock keys intact.
The shared `secret` account-link store and the remaining prompt-state work are required
before lifting the chart's replica limit.

## 4.22.0 - Slack events are deduplicated in the routing store

The Slack adapter now keeps the event ids and message timestamps it deduplicates on in the
routing store instead of in process memory, so a gateway process sharing a `valkey` store with
another one can suppress a delivery the other has accepted. On `valkey` each Slack
event adds a key under `klaus-gateway:dedup:` (the routing prefix with `route:` swapped for
`dedup:`) that expires after two hours once accepted, covering Slack's default delivery window.
The app manifest does not enable Slack's Delayed Events setting; enabling it requires longer
retention for its hourly retries over 24 hours.
On `bolt` the keys go into a new `dedup` bucket. Deduplication is best effort during store
outages and crashes; acceptance does not guarantee a command executed after acknowledgement.
Nothing needs to be done; the chart still runs the Slack adapter as one replica.

## 4.22.0 - a Slack thread starts a fresh Session after its Session was deleted

When the gateway resets a thread's Session (the recovery from a corrupt history) or finds it
deleted from another surface, the thread's next turn now starts a fresh Session. Before, kagent
refused that start, because it keeps the request id of a Session deleted on request, and every
later turn in the thread failed as the agent being unavailable. The gateway now records the
deleted Session's request id as spent in the thread's routing row (`request_generations`), and
the thread's next start of that agent takes a new request id. Every other agent of the thread
keeps its request id and its Session.

- A thread whose Session an older gateway reset, or found deleted, has no such record. Its
  next start meets kagent's refusal, and the gateway then records the request id as spent and
  starts once more under a new one (below).

## 4.22.0 - a Slack thread starts again after a Session deleted without a record

A start whose request id belongs to a Session deleted where the thread keeps no record of it
now records that request id as spent and starts once more, in the same turn, under a new one.
This covers the Session agent-manager deletes after a start it refused (muster refused to bind
its sandbox to the person), so the message a workspace prompt held runs once the person
chooses, a thread an older gateway reset, and a thread whose row the store dropped after
twice `--thread-ttl`. Before, every later start of that agent in the thread failed.

`klaus_gateway_turn_total` and the `turn_complete` record have two new `failure_class` values
for turns that were `unknown` before: `session_start` (agent-manager refused to start the
Session for a cause it names, which the thread now shows instead of "Send the message again
to retry") and `session_deleted` (the start under the new request id was refused the same
way; the person's next message starts under another one). Nothing needs to be done.

## 4.22.0 - a Slack thread starts the public agent after agent-manager's upgrade

When an agent-manager older than v4.2.0-rc.2 answers a public agent's start in a Slack thread
with a Session of the organization's own agent of that name, the gateway still refuses it and
sends nothing to that Session. It now also records the start's request id as spent in the
thread's routing row (`request_generations`), and the thread's next start of that agent takes
a new request id. After agent-manager is upgraded to v4.2.0-rc.2 or later, the person starts
the public agent in the same thread. Every other thread keeps its request id and its Session.

- Each try before agent-manager's upgrade leaves one Session of the organization's own agent
  that gets no message. kagent's idle sweep deletes it (`kagent.controller.sessionIdleTTL`,
  336h in agent-platform).
- A thread whose start gateway 4.21.0 refused has no such record: its request id is free
  again once the sweep has deleted that Session.
- A downgrade to 4.21.0 drops the record from a row the older gateway writes.

## 4.21.0 - the A2A server offers platform and public agents

The A2A server now addresses every agent agent-manager can start: `<agent>` for an agent of
the platform namespace (`a2a.namespace`, the default agent among them) and
`<organization>/public/<agent>` for an agent of an organization's public namespace, beside
`<organization>/<agent>` (docs/a2a-server.md, "Addresses"). Which of them an application's
identity reaches is its RBAC. With agent-platform's default `tenants.platform.users`
(`system:authenticated`), every identity whose token the Kubernetes API accepts, an
application acting as itself included, may use the platform namespace's agents and every
public namespace's agents. Before enabling the A2A server for applications, set
`tenants.platform.users` to the identity provider's group of the installation's people.
Public agents need agent-manager v4.2.0-rc.2 or later (below). Without organizations the
A2A server offers the platform namespace's agents only.

The A2A server requests only the extensions its client requests (`A2A-Extensions`). A client
that reads kagent's typed approval and sign-in payloads requests
`https://kagent.dev/extensions/hitl/v1` itself; without it a sign-in during a turn reaches
the client as the URL in the text part. The agent cards keep the agent's `provider`,
`iconUrl` and `documentationUrl` when the agent's card has them.

## 4.21.0 - public agents start with agent-manager v4.2.0-rc.2 or later

The roster lists the agents of every organization's public namespace
(`agent-platform.giantswarm.io/space: public`) for every person, and their start sends
`organization` and `public: true` to agent-manager's `start_session`. Run agent-manager
v4.2.0-rc.2 or later beside this release: an older one ignores `public`, and a public agent
then does not start. When the organization also has its own agent of that name, an older
agent-manager starts a Session of that agent for a member who tries; the gateway sends nothing
to it, and the Session stays until the controller ends it. That Slack thread keeps the request
id of the start until kagent's idle sweep deletes the Session; the next release starts the
public agent in the same thread (above).

## 4.21.0 - drain Slack inboxes before downgrading

Conversation messages waiting for a turn are stored in the routing row's `held.inbox`.
Before downgrading to a version without inbox support, stop new Slack input and let every
queue drain. An older gateway can discard this field when it rewrites held state, losing
acknowledged input. Keep the Slack deployment at one replica with `Recreate`; overlapping
gateways are unsupported.

## 4.20.1 - the Slack adapter runs as one instance

- With `slack.enabled` the chart refuses `replicaCount` above 1 and always uses the `Recreate`
  strategy, not only when the bolt link-store volume is mounted. The adapter keeps turn slots,
  recovery ownership and prompts inside one process; overlapping pods can run or recover the
  same turn. A rollout now has a few
  seconds without a gateway pod: Slack retries the Events API deliveries it makes meanwhile, and
  a button clicked in that window shows Slack's error and is clicked again.
- The note in 1.3.0 that a second replica works once the routing store is Valkey no longer
  holds for Slack: atomic Valkey row updates, the Secret link store and team reviews do not
  coordinate turn ownership or prompts. Without Slack (the A2A server alone) the pods hold no
  thread state and may scale.

## 4.20.0 — one Slack prompt for every URL elicitation

- Sign-ins, tool approvals muster asks for and any later URL elicitation get one Slack prompt:
  muster's message, *Open ↗ <host>*, *Done*, *Not now*. Opening the link no longer continues the
  conversation; the person chooses *Done* or muster's return does. This is the client side of
  muster's tool approval: roll it out with or before the muster release that asks for approvals.
- Links on muster's origin get `redirect=<obo.callbackBaseUrl>/auth/slack/return?prompt=<key>`.
  To bring the browser back automatically, add `<obo.callbackBaseUrl>/auth/slack/return` to
  muster's `oauth.mcpClient.postLoginRedirectAllowlist`. Without it muster drops the redirect
  (a warning per link) and *Done* is the one way back.
- `obo.musterUrl` must be muster's public origin (`aggregator.oauth.mcpClient.publicUrl`); an
  in-cluster address gets no return.
- What *Done* and the return continue lives in the posting process's memory for 30 minutes.
  After a restart, or on another replica, *Done* says the prompt can no longer continue. Run
  one replica (the chart's default).
- A prompt posted before the upgrade continues nothing; the person sends their message again.

## 4.20.0 - A2A server issuer configuration

The single-issuer flags `--a2a-server-issuer`, `--a2a-server-jwks-url`,
`--a2a-server-audience`, `--a2a-server-allowed-clients`, `--a2a-server-token-url`,
`--a2a-server-exchange-connector-id` and `--a2a-server-allow-private-ip-jwks-hosts`
are removed. They shipped in 4.20.0 release candidates only. Move their values to one
entry in the YAML list named by `--a2a-server-issuers-file`: `issuer`, `jwksUrl`,
`audience`, `allowedClients`, `tokenUrl`, `connectorId` and `allowPrivateIpJwksHosts`.
Every entry needs a nonempty `allowedClients` list. The chart's `a2aServer.issuers`
already uses this list format.

`a2aServer.minTokenLifetime` is a minimum remaining lifetime at admission, not a
turn timeout or renewal mechanism. Set Dex's `expiry.idTokens` above that floor.
A turn that outlasts its token can still fail; the runtime does not refresh it.

## 4.20.0 — an organization's agent starts by the organization's name only

- Run agent-manager 4.0.0 or later before this release. The gateway starts an organization's
  agent only with `start_session`'s `organization`, and an older agent-manager does not take
  it: there, a conversation with an organization's agent does not start.
- A first message to an agent outside `a2a.namespace` needs agent-manager's
  `list_organizations` to name the agent's organization for the person. When it does not
  answer, or lists no organization of the person's with the agent's namespace, the
  conversation does not start and the thread says why; the gateway no longer tries a start by
  namespace.
- An agent in a namespace that agent-manager manages besides `a2a.namespace`
  (`kagent.additionalNamespaces`) does not start from the gateway.

## 4.20.0 - agentgateway checks and exchanges A2A client tokens

- The A2A server accepts only the platform token agentgateway's exchange issues. Before enabling
  `a2aServer`, render agentgateway's JWT authentication, authorization rule and
  `oauthTokenExchange` backend auth on the `/a2a` route (agent-platform does this), as
  described in `docs/a2a-server.md`.
- New: `a2aServer.token.{issuer, jwksUrl, audience, allowedClients, allowPrivateIpJwksHosts}`
  (flags `--a2a-server-token-*`). `allowedClients` lists agentgateway's exchange client.
- Removed, shipped only in 4.20.0 release candidates: `a2aServer.exchange.*` and its Secret,
  and the `a2aServer.issuers[]` fields `jwksUrl`, `allowedClients`, `connectorId`,
  `subjectTokenType`, `caFile` and `allowPrivateIpJwksHosts` (they move to agentgateway's
  policy). The flags `--a2a-server-exchange-token-url`, `--a2a-server-exchange-client-id`,
  `--a2a-server-exchange-client-secret-file` and `--a2a-server-exchange-audiences` are gone.
  An issuer entry with a removed field fails the values schema and the gateway's start.
- `a2aServer.caSecret` and `caFile` now trust a CA for `a2aServer.token.jwksUrl`.
  `a2aServer.caSecretKey` selects the CA bundle's key in that Secret and defaults
  to `ca.crt`.
- Run muster 5.67.0-rc.18 or later to identify caller-token refusals through
  `structuredContent.status: unauthenticated`. Older versions do not supply that
  status, so the gateway cannot classify their refusal text as `UNAUTHENTICATED`.
- Configure each application's Agent Card URL as
  `/a2a/<organization>/<agent>/.well-known/agent-card.json`. The root card no longer
  offers a tenantless extended card listing different agents as interfaces.
  `/a2a` requests with an explicit tenant keep working, including `GetExtendedAgentCard`
  for that agent. Per-agent cards advertise streaming and extended cards, with push
  notification configuration disabled.

## 4.16.32 — sign-in links open unchanged

- The gateway's muster client declares URL mode elicitation on MCP protocol 2026-07-28 and no
  longer reads `auth_required` text. Run muster 5.55.0 or later (mcp-go 1.5.0, which answers
  that protocol) before or with this release; against an older muster a call that needs a
  sign-in fails instead of offering one.
- Sign-in links are opened exactly as the server gave them: the gateway no longer adds
  `redirect=` and no longer serves `/connectors/complete`. The click on a prompt's *Sign in*
  button continues the conversation; the person closes the browser tab after signing in.
  `<obo.callbackBaseURL>/connectors/complete` can be removed from muster's
  `oauth.mcpClient.postLoginRedirectAllowlist`. A link posted before the upgrade still signs
  the person in, then ends on a not-found page; the prompt's button continues nothing, and the
  person sends their message or clicks again.

## 4.16.16 — a sign-in in a turn is the runtime's URL elicitation

- The gateway no longer turns an agent's `core_auth_login` answer into a Connect button. A
  runtime that does not relay MCP URL elicitations (an omp Harness image older than kagent
  1.29.0, the Python ADK, another BYO image) leaves its sign-in link in the agent's prose only.
  Run kagent 1.29.0 or later first. A BYO Harness does not follow the kagent release: an omp
  entry in `kagent.harnesses` pins its own `omp-harness` image by digest, so move that pin to
  the `runtimeImages.ompHarness.digest` of a 1.29.0 or later release as well.

## 4.15.0 — a team's members from its Slack user group

- `GET /groups/{group}/members/{email}` needs the app's `usergroups:read` scope, which `deploy/slack/manifest.yaml` now lists: update the installed app's manifest and re-install it once. Until then the endpoint answers `502` (`missing_scope`) and nothing else changes.

## 4.13.1 — a mention or a new chat starts no conversation

- A conversation starts only through the agent picker: the app's slash command (`/swarmgeist`
  in the manifest) and the **Ask an agent here** message shortcut. A mention of the bot outside a
  conversation, and the first message of a new chat in the assistant pane, are answered with the
  help, which says so. Every installation's Slack app must therefore carry the slash command and
  the shortcut of `deploy/slack/manifest.yaml`; an app created from a manifest older than 1.2.0
  has neither, and people there have no way to start a conversation until the manifest is
  re-synced at api.slack.com/apps (the `commands` scope is added on re-install).
- The help, the intro, the greeting and the notices name the slash command as the gateway is
  told it: `slack.slashCommand`, `/swarmgeist` by default. An app whose command is named
  differently sets it, or the help names a command Slack does not run. agent-platform forwards
  the `klausGateway` block verbatim, so an installation that needs the key sets it there once
  agent-platform's schema admits it.
- The manifest's suggested prompts now carry the slash command (`/swarmgeist How are my clusters
  doing right now?`): re-sync the manifest, or a click on an old prompt sends a plain message
  and gets the help. Slack runs a prompt that starts with `/` as a command, as `docs/invariants.md`
  records from a live test; the opened picker with the question filled in is to be confirmed on
  the first installation that re-syncs.
- Nothing else to configure: `a2a.defaultAgent` is still the agent the picker preselects,
  `slack.channelMode`, `slack.channelAllowlist` and `slack.dmMode` still gate where the command
  and the shortcut work, and `slack.contextBotIDs` and `slack.contextBotNames` still decide
  which bots' posts the shortcut's thread read hands to the agent.

## 4.10.0 — the sign-in asks for `groups`

- The muster sign-in asks for `openid profile email groups offline_access`; the gateway's client
  metadata document (`/auth/slack/client.json`) lists the same scopes. The kagent controller reads
  the `groups` claim of the id_token the gateway forwards; without it, the controller reviews only
  `system:authenticated` and the person sees only the platform tenant's agents. Nothing to configure:
  the scopes are not a setting.
- Existing links keep working, and nobody has to sign in again because of this release. A refresh
  sends no scope: muster refreshes the Dex token of the original sign-in, and Dex keeps that
  sign-in's scopes. A link carries `groups` from its next sign-in on. Links made through a muster
  whose Dex scopes already include `groups` (muster's own default) carry it today.
- A person whose link lacks `groups` sees only the platform tenant's agents in the roster, or the
  refusal "You cannot use *X* (organization …)" on an agent of their organization. They mention the
  bot with `logout`, then sign in again.
- muster caches the client metadata document (5 minutes by default). While the rollout runs and up to
  that cache's lifetime after it, a sign-in can be refused with `invalid_scope`, because muster still
  holds the old document without `groups`. Signing in again after the cache expired works.

## 4.10.0 — the roster spans every namespace the caller may list

- The Slack roster and the agent picker list the Agents of every namespace the kagent
  controller lets the person list, not only `a2a.namespace`. With the controller's
  `kubernetes` authorization mode (giantswarm/kagent-upstream#571, kagent 1.14.0) that is the
  platform tenant and the person's organizations. With its `noop` mode, the default, it is
  every namespace for everyone: an installation with Agents outside `a2a.namespace` (an
  Organization's `org-<name>` namespace) turns the controller's `kubernetes` mode on before or
  with this release, or those Agents are offered to every person in Slack.
- The roster is read with no namespace, which kagent accepts from 1.11.4 on: kagent 1.11.1 to
  1.11.3 refuse it, and no roster, picker or new conversation works there. The agent-platform
  meta chart's kagent range is already above that.
- Nothing of the roster is kept between calls: every listing, picker and session start asks
  the controller as the person, so the controller sees one roster read per `agents` command,
  picker and new conversation.

## 4.9.0 — workspace provider sign-in through muster

- A workspace provider's Connect button opens muster's sign-in link: the gateway reads the
  workspace-manager's `signIn` and asks muster's `core_auth_login` for the link, as the person.
  Roll out workspace-manager v0.10.0 or later with this release; an older one answers a connect link,
  which the gateway no longer reads, so its Connect prompts would come without a button.

## 4.8.1 — alert bots matched by profile name

- `slack.contextBotNames` admits a bot's posts to the thread context by its Slack profile name
  (the app's own bot name, `path.Match` patterns, case-insensitive) beside `slack.contextBotIDs`.
  An installation whose conversations open under Alertmanager posts can replace the per-installation
  Alertmanager bot_ids with `contextBotNames: ["*-alertmanager"]`; listed bot_ids keep working.
- The gateway reads only threads in channels its bot is a member of: for alert posts to reach an
  agent, the gateway's bot is invited to the alert channels it should serve.

## 4.7.0 — the authorize modal needs muster's core_auth_status

- With `obo.connectorsEnabled`, Slack offers the authorize modal (every server waiting for the
  person's grant, in one place) after sign-in, on `/<command> connect` and beside every Connect
  prompt. It reads muster's `core_auth_status`: roll out the muster release that has it
  (giantswarm/muster#1507) before or with this one. Against an older muster the first read is
  refused as an unknown tool, the gateway logs it once and stops offering the modal until it
  restarts; the Connect prompts work as before.
- Nothing to configure: the modal's links land on `/connectors/complete`, which muster's
  `oauth.mcpClient.postLoginRedirectAllowlist` already admits where the Connect prompts land.

## 4.6.2 — kagent decides which Sessions are shared

- A Slack collaborator is refused on an agent only when kagent's `CreateSessionShare` refuses to
  share its Session; the gateway no longer refuses by the Harness runtime itself. kagent refuses
  those shares from 1.11.1 on. Install kagent 1.11.1 or later before this release: on an older
  kagent, a collaborator in a coding agent's thread gets the thread's share and instructs the
  agent.

## 4.4.0 — a new thread asks for its workspace

- With `workspaces.toolsPrefix` set, every new Slack thread of a person who has workspaces asks
  them which workspace its Session runs in before the agent answers. The Session is started
  with the workspace's grant as `start_session`'s `workspaceGrant`, which needs agent-manager
  v1.12.0 or later and a kagent that admits workspace grants. Leave the value empty until
  both are installed: the threads then start without a workspace, as before.

## 4.3.0 — every Session starts through agent-manager

- A thread's Session is started through agent-manager's `start_session`, called through muster
  as the linked person, in place of the controller's `CreateSession`. The installation needs an
  agent-manager whose `start_session` accepts a call without `message` (it then only creates
  the Session), its tools reachable through the gateway's muster (`obo.musterUrl`) to every
  person who uses the gateway, and `obo.enabled`: without it no Session starts.
- `a2a.agentManagerToolsPrefix` names agent-manager's tools behind muster; empty keeps
  `x_agent-manager_`, the Agent Platform's server name. An installation that registers
  agent-manager in muster under another name sets it.

## 4.2.0 — collaborators on coding agents, bot posts in the thread context

- The route in front of the kagent controller must match `kagent.api.v1alpha1.HarnessService`
  beside the services listed below. The gateway reads an agent's Harness runtime through
  `ListHarnesses` on every turn by someone other than the Session's creator, and refuses that
  turn when the read fails, so without the route no collaborator's turn runs on any agent.
  The roster and the owner's own turns do not need it.
- Bot posts reach the agent only from the bot_ids `slack.contextBotIDs` lists. An installation
  whose conversations are opened under alerts (Alertmanager, PagerDuty) lists those
  integrations' bot_ids (the `bot_id` of one of their posts, from `conversations.replies` or
  the message's JSON in Slack); until then the agent sees the people's messages under an alert
  but not the alert.

## 4.1.0 — kagent Sessions and Agents (breaking)

The gateway now calls kagent's `SessionService` and `AgentService` in place of
`AgentInstanceService` and the AgentTemplate roster, generated from giantswarm/kagent-upstream
at the commit `Makefile.custom.mk` pins. It needs a controller that serves them, and a route in front of it
that matches them:

- the controller must serve `api.kagent.dev/v1alpha3` `Agent` objects, `SessionService`,
  `AgentService`, `AgentTemplateService` and `ModelService` beside `lf.a2a.v1.A2AService`;
- the GRPCRoute (or the agentgateway policy) in front of the controller must match
  `kagent.api.v1alpha1.SessionService` and `kagent.api.v1alpha1.AgentService`, and may drop
  `AgentInstanceService`; it must still preserve the `authorization` and `x-share-token`
  metadata. There is no `x-kagent-agent-instance-id` header any more: an A2A call names the
  Agent as its tenant and the Session as the message's context id.

The routing store needs no migration: the thread rows keep their shape, and the fields that
held the AgentInstance id, its creator and the share's target now hold the Session's. A
binding written before the upgrade names a conversation the Session controller does not have,
so the first reply in each such thread gets the starting-fresh notice and starts a new
Session; the thread keeps its agent, its initiator and its grants. A share stored before the
upgrade is dropped with that binding.

Alerting and dashboards keyed on the turn phase `create_instance` move to `create_session`
(`turn_complete` reports `create_session_ms`, the `klaus_gateway_turn_phase_seconds` label is
`create_session`), and log searches on the `instance_bound` and `instance_shared` records move
to `session_bound` and `session_shared`.

## 4.0.0 — `slack.progress.mode` is deleted (breaking)

The values key the chart has accepted and ignored since 3.13.0 is removed from `values.yaml`
and from the values schema, and the binary drops `--slack-progress-mode` and
`SLACK_PROGRESS_MODE`. Behaviour does not change: every turn already tries the progress
reactions.

A values file that still sets the key fails the upgrade before anything is installed:
`at '/slack/progress': additional properties 'mode' not allowed`. A deployment that starts the
binary with `--slack-progress-mode` fails to start (unknown flag); a set
`KLAUS_GATEWAY_SLACK_PROGRESS_MODE` is ignored. No installation sets any of them: agent-platform,
shared-configs and the installation patches in giantswarm-configs were checked.

The release reaches an installation only through an agent-platform that admits the 4.x line
(`components.klaus-gateway.versionRange`): 4.105.0 and later (agent-platform#767).

## 3.13.0 — decisions for people (`POST /decisions`)

`POST /decisions` is mounted with the team-review endpoint (`reviews.enabled`) and admits the
same callers (`reviews.allowedCallers`); add the ServiceAccount of the service that puts
decisions there. A decision for a person finds them by their email, which needs two bot scopes
the Slack app did not ask for: add `users:read` and `users:read.email` (in
`deploy/slack/manifest.yaml`) and **re-install the app**. Until then a person's decision answers
`502` and the log says `missing_scope`; a team's decision needs no new scope.

## 4.0.0 — the in-message slash commands are gone

The gateway no longer reads `/login`, `/logout`, `/usage`, `/help`, `/stop` or `/agent` from a
message. Every command is the word alone: `login`, `logout`, `usage`, `help`, `agents`, and
`stop` while a turn runs. A conversation with a chosen agent starts from the `agents` listing,
from the app's own `/swarmgeist` command, or from the **Ask an agent here** shortcut.

Nothing to configure, and no values key changes. What an operator has to decide is whether to
tell their users: a person who types `@bot /usage` or `@bot /agent "SRE" …` out of habit now
sends that text to the agent, which answers it as a question instead of running the command.
`help` lists the words. One habit still lands softly: `/login` from a signed-out person is read
as a request to sign in, like the word, and is not passed on to the agent afterwards.

The app's own slash command (`/swarmgeist`) is untouched, and so is the message shortcut.

## 3.13.0 — the Slack progress mode has no effect (`slack.progress.mode`)

Every turn tries the progress reactions on its triggering message, and no turn posts the
`Working…` placeholder any more. `slack.progress.mode` (`SLACK_PROGRESS_MODE`,
`--slack-progress-mode`) is still accepted but does nothing; a set value logs
`slack: the progress mode setting has no effect` at start. No installation sets it. **Remove it
from your values now:** the key goes in the next major release, and the schema then refuses a
values file that still sets it.

What people see: a turn that continues after a click (Approve, Deny, a form) or after a sign-in
has no message to react on, and before this release posted `Working…`. It now shows only
Slack's working indicator until the answer streams. The same holds for every turn on an
installation whose Slack app lacks `reactions:write`, which used to fall back to the
placeholder. Such a turn still posts its failure, empty-output and restart notes; a stop or a
pause on a prompt posts nothing of its own. The indicator needs the agent session status
(`agents.sessions.setStatus`: an Agent-type app with `chat:write`). Where Slack refuses it, the
log says `agent session status unavailable` and such a turn shows nothing until its answer
streams. Rollback is the previous image.

## 3.12.0 — the agent's tool calls leave the Slack reply

A reply no longer shows the agent's tool calls as a step list. It carries the agent's narration
and its answer. Nothing to configure — no chart value, no flag, no scope — and no way to turn
it back on: **rollback is the previous image**.

What people see: while the agent runs tools and has written nothing, the thread shows only
Slack's working indicator. A tool call
that fails is no longer marked in the thread; the agent's answer is what says so. The
**Inspect agent steps** shortcut (⋯ menu → Apps) is now the only place that shows the calls. It
opens an "Agent steps" modal for the person who uses it, with one line per call and its status;
**Show details** on a call opens its arguments and result.

A rolling upgrade needs no care: the old pod closes the steps of a turn in flight when it shuts
down. Only a turn whose old pod is killed without a graceful shutdown can keep one step shown as
running on its reply, because the new pod does not close steps any more. That reply is otherwise
complete.

## 3.9.2 — a turn's token covers the turn (`obo.minTokenLifetime`)

A turn is dispatched with a human token that has at least `obo.minTokenLifetime` left (25m by
default), since the agent keeps it for the whole turn. With muster's 30-minute tokens this
moves more token refreshes ahead of the turn: the refresher refreshes a person who spoke in the
last 48 hours about every five minutes instead of once per token lifetime, and a turn whose
cached token has less than the minimum left refreshes on its own path. Set the value above the
longest turn an installation runs; `id_token refreshed below the turn minimum` in the log means
muster did not return a token that long-lived.

## 3.0.0 — the ignored Slack-only values keys are deleted (breaking)

Nine values keys the chart has accepted and ignored since the Slack-only release are removed from
`values.yaml` and from the values schema: `web`, `cli`, `lifecycle`, `upstream`, `agentgateway`,
`routing.defaultTTL`, `routing.autoCreate`, `a2a.saToken` and `a2a.tokenPath`. Nothing in the
chart ever read them; what changes is that the schema no longer accepts them.

**A values file that still sets one fails the upgrade.** The schema refuses unknown keys, so
`helm upgrade` (and Flux's helm-controller, which reconciles the HelmRelease with the same
check) stops before it installs anything:

```
Error: values don't meet the specifications of the schema(s) in the following chart(s):
klaus-gateway:
- at '': additional properties 'cli' not allowed
```

A nested key is named by its parent: `at '/routing': additional properties 'defaultTTL' not
allowed`, `at '/a2a': additional properties 'saToken' not allowed`. That wording is Helm 3.19 and
later (and Helm 4, which the helm-controller on `main` builds on); an older Helm writes
`(root): Additional property cli is not allowed` for the same refusal.

**What to do.** Delete the keys from the values you set for this chart. On a Giant Swarm
installation there is most likely nothing to do: the `agent-platform` umbrella stopped
forwarding them in 4.62.0 and the shared defaults stopped setting them, so an installation on
that umbrella or later already sends a `klausGateway` block without them. An installation that
pins an older umbrella, or that sets one of the keys in its own
`installations/<installation>/apps/agent-platform` patch, removes it there first — the umbrella
forwards its `klausGateway` block verbatim, so a key left in the patch reaches this chart and
fails the release.

The keys the umbrella does forward — `enabled`, `agentgatewayRoute`, `fullnameOverride` (the
shared defaults set it), `image`, `podAnnotations`, `podDisruptionBudget`, `routing.store` and
`routing.valkey`, `observability.otlpEndpoint` and `.otlpHeaders`, `serviceMonitor`, `slack.*`,
`obo.*`, `a2a` without `saToken` and `tokenPath`, `reviews` (set in the gazelle and graveler
patches), `nodeSelector`, `tolerations` and `global` — are all still declared here and unchanged.

**When the release reaches an installation.** This is chart 3.0.0. agent-platform admits the
3.x line from 4.63.0 (`components.klaus-gateway.versionRange: ">=2.0.0 <4.0.0"`,
giantswarm/agent-platform#643), so Flux pulls chart 3.0.0 at once on an installation whose
umbrella is 4.63.0 or later; an installation on an older umbrella keeps the release it runs.

## 1.21.0 — the agent's steps move inside the Slack reply

A turn's tool calls are now steps of Slack's native task list, attached to the reply message
itself, instead of the gateway's own progress messages. Nothing to configure — no chart value,
no flag, no new scope — and no way to turn it off: **rollback is the previous image**.

What goes away from the thread: the separate hourglass message (`⏳ filter_tools… · step 3`)
that was edited on every tool call, and the one-line receipt it collapsed into
(`🛠️ 8 steps · x_kubernetes_list, …`). What replaces them: a step list inside the reply, with
one entry per call — "Listing the available tools", "Kubernetes list" — that turns from running
to done, or to an error when the tool failed, and that Slack collapses once the answer is
complete. One message per answer instead of two, in plain language rather than API names.

The `/details` command and its per-thread verbosity setting are removed: there is no `off`, `on`,
or `full` to choose any more, and a user who had set `/details off` can no longer hide the agent's
tool activity — every step now shows the tool's arguments and a result preview. The separate JSON
activity messages are gone; **Inspect agent steps** (⋯ menu → Apps) is the audit view, with the
fuller retained payloads.

**This widens what a thread shows by default.** Until now a thread showed step titles alone
unless someone set `/details full` in it; every step now carries up to 256 characters of the
tool's arguments and of its result, unredacted, to everyone who can read the channel. With
on-behalf-of sign-in the tool ran as the person who started the thread, so a call that reads a
Secret or a private repository puts that data in the thread. Weigh that where a channel's
readership is wider than what the agent can reach. **Inspect agent steps** stays invoker-only.

What to watch: nothing new. The steps ride the same `chat.appendStream` calls as the answer
text, so a tool-heavy turn no longer costs one `chat.update` per call, and
`klaus_gateway_slack_stream_total` and `klaus_gateway_slack_rate_limited_total` keep their
meaning. A turn is capped at 100 steps; past it one line in the reply says the rest are not shown
and the calls still reach the **Inspect agent steps** log, which keeps the most recent 100 per
thread.

## 2.0.0 — Slack only

The gateway serves Slack and nothing else. This release removes the web and CLI channels, the
OpenAI-compatible `/v1` front door and the whole Klaus instance path. klausctl, the only client
of the CLI channel, is being archived.

**What disappears.** The HTTP endpoints `POST /web/messages`, `GET /web/messages`,
`GET /web/healthz`, `POST /cli/v1/{instance}/run`, `POST /cli/v1/{instance}/messages`,
`GET /cli/v1/healthz`, `POST /v1/{instance}/chat/completions` and
`POST /v1/{instance}/chat/messages` now answer 404. The flags `--web-enabled`, `--cli-enabled`,
`--driver`, `--klausctl-bin`, `--operator-mcp-url`, `--operator-mcp-token`,
`--static-instances`, `--agentgateway-url`, `--auto-create`, `--default-ttl` and
`--a2a-token-path`, and the matching `KLAUS_GATEWAY_*` variables, are gone: the binary refuses
to start on an unknown flag. The chart no longer renders a `Gateway`, `HTTPRoute`,
`AgentgatewayPolicy` or `AgentgatewayBackend` of its own — they were disabled on every
installation, and the routes that carry `/channels/slack` and `/auth/slack/` belong to the
agent-platform-connectivity chart — nor the projected ServiceAccount token the pod mounted for
the Klaus-instance paths.

**Nothing to do now.** The removed values keys — `web`, `cli`, `lifecycle`, `upstream`,
`agentgateway`, `routing.defaultTTL`, `routing.autoCreate`, `a2a.saToken`, `a2a.tokenPath` —
are still accepted and documented as ignored, because the agent-platform umbrella forwards its
whole `klausGateway` block verbatim and the values schema refuses keys it does not know. An
installation that sets any of them keeps installing; nothing in the chart reads them. A
companion agent-platform pull request stops forwarding them, and the next klaus-gateway **major
release** deletes them from `values.yaml` and the schema — from then on a values file that still
sets one fails the upgrade. That deletion is itself a breaking change, which is why it is a major
and not a minor. **Remove them from your values before it lands.**

**The routing-store key changed.** It is now three parts, `<channel>|<channelID>|<threadID>`;
the user slot existed for the per-user web and CLI routes and is gone. A row written with the
old four-part key no longer parses: every store skips it when listing, and a lookup misses it.

What a thread loses is the row, not its conversation. The row held the thread's initiator, the
people that initiator had allowed in, the agent the thread was bound to, and the record of a
turn in flight. So after the upgrade the thread's next mention starts a new row: the person who
writes it becomes the initiator, nobody else is allowed in until they are let in again, and a
turn that was running across the upgrade is not resubscribed — its result is lost rather than
posted late.

The agent's memory survives, because the conversation was never keyed by the store key. The
idempotency key of the AgentInstance the gateway asks the controller for is
`SynthesizeContextID(channel, channelID, "", threadID, agentRef)` — the user slot was already
empty there for Slack — so the next turn asks for the same instance and the controller hands
back the one it still holds, with the thread's history in it. The exception is a thread that had
been switched to a non-default agent: the switch lived in the lost row, so the turn runs on the
default agent again, and that is a different conversation. Switch it back with `/agent` and the
earlier one returns.

The stale rows expire on their own TTL (180 days by default) and can be deleted at any time; on
Valkey they are the `klaus-gateway:route:` keys with four pipe-separated parts.

## 1.17.0 — Slack replies are streamed (chat.startStream)

Agent replies are written with Slack's streaming API instead of a message edited every 250 ms:
`chat.startStream` opens the answer on the turn's first text, `chat.appendStream` adds what has
accumulated once a second, and `chat.stopStream` closes it. The working indicator is still cleared
by the `agents.sessions.setStatus` call every turn ends with, as on the previous release.
Nothing to configure — no chart value, no flag, no new scope (`chat:write` already covers the
three methods) — and no way to turn it off: **rollback is the previous image**.

What people see change: the answer grows in place while Slack animates it; text lands on word
boundaries, so half-written words no longer flicker; an answer over 12,000 characters still
continues in a follow-up message; the working indicator clears together with the answer's last
words; and in text-progress mode the `_thinking…_` placeholder is deleted once the answer has a
message of its own. Two continuation cases read differently: a turn continued after a hard
restart goes on in the message the previous process left open (after a graceful restart that
message was already closed, so the continuation opens a new one), and a turn that resumes after
an approval prompt writes its continuation as a **second message** instead of editing the first.

What to watch: `chat.startStream` and `chat.stopStream` are **tier 2**, about 20 calls a minute
for the whole app, which bounds a workspace to roughly 20 turn starts a minute — the appends are
tier 4 and have plenty of headroom, and the two session-status calls per turn are unchanged. `/metrics` exposes `klaus_gateway_slack_stream_total{event}`
with `started`, `stopped`, `stopped_by_user` and `recovered`; the `started` rate against that
ceiling is the number to alert on, and a rising `recovered` means Slack is closing streams under
the gateway. Expect `stopped_by_user` to stay at zero: it is defensive, and a Stop press was
observed to leave the gateway's own `chat.stopStream` succeeding normally rather than answering
with that code. A 429 is still paced by `Retry-After`: one mid-answer costs nothing, since the
text it did not deliver rides the next flush, and only a call given up after the retries — on
the flush that closes the answer — can leave the reply incomplete. Those 429s are now counted
as `klaus_gateway_slack_rate_limited_total{method,outcome}`, `retried` when the pause absorbed
one and `exhausted` when the call was given up, so throttling that used to leave no trace can
be alerted on.

## 1.16.0 — a Slack thread's row lives twice as long

A Slack thread's conversation still ends after `routing.threadTTL` (`--thread-ttl`, 90 days by
default): the agent, the initiator, the grants and the AgentInstance binding all read as absent
from then on, and the next mention starts the thread over. What changed is the row's own expiry,
which is now **twice** the lifetime (180 days by default; `0` still never expires). The gateway
uses that second half to tell a thread whose conversation ended from a thread it was never in, so
a reply without a mention in one of the former gets one private line instead of silence.

**No action needed.** One thing to know if you size the store: on Valkey the row is one key whose
expiry is that lifetime, so the keys of threads nobody writes in are held twice as long as before
— the row is a few hundred bytes, and the count is the number of Slack threads the gateway has
ever answered in, not a per-message growth. Set `routing.threadTTL` lower if that matters; the
notice then names the lifetime you set. A thread's row adopts the configured lifetime on its next
message, so a change to `routing.threadTTL` reaches the threads people keep using.

**`routing.defaultTTL` no longer governs a Slack thread's row.** A Slack thread's row is the same
row as its Klaus-instance route (the key's user slot is empty, because a thread is shared by its
participants), and until now a write to it kept the TTL the router had stamped —
`routing.defaultTTL`, 24 hours by default. It is now stamped with twice the thread lifetime like
every other thread row, so on the Klaus (non-kagent) path a Slack row that lived 24 hours lives
180 days. That also corrects a fault of its own: the thread's initiator and the grants they gave
died after 24 hours, and the thread then asked for consent again while people were still talking
in it. `routing.defaultTTL` still governs the web and CLI routes, which are keyed per user.

## 1.15.0 — two new Slack scopes for the thread a conversation opens in

A conversation that opens inside an existing thread now hands that thread's earlier messages to
the agent, which means reading the thread: `channels:history` (already granted) covers public
channels, and the two new scopes in `deploy/slack/manifest.yaml` — `groups:history` and
`mpim:history` — private channels and group DMs. A 1:1 DM is never read this way, so nothing
changes for the assistant pane. Slack applies added scopes to an existing install only on
re-install, so **re-install the three Swarmgeist apps** (api.slack.com/apps → the app → OAuth &
Permissions, or re-import the manifest and then Install App) once this release is out. Nothing
breaks in the meantime: a thread in a private channel or a group DM answers `missing_scope`, the
conversation opens and runs as before, and the person who opened it gets one ephemeral saying the
agent only sees their question. Public channels need no re-install.

There is no opt-out per channel. The person starting the session decides: the picker's checkbox is
ticked by default and one click clears it, the transcript is labelled with who shared it, and the
echo is posted in the thread in the open, as before.

## 1.13.0 — the "Ask an agent here" Slack shortcut

The Slack app gains a second message shortcut, `ask_agent_here`, which starts a conversation with
a chosen agent inside any message's thread. Slack does not apply manifests by itself, so an
existing app needs it added by hand at api.slack.com/apps (Features → Interactivity & Shortcuts →
Shortcuts → Create New Shortcut → On messages) with callback ID `ask_agent_here`; re-importing
`deploy/slack/manifest.yaml` does the same. No reinstall and no new scope: `commands` is already
granted on any install that carries the existing shortcut. The display name is per app — the
gateway routes on the callback ID alone — so name it whatever suits your workspace. Slack lists a
shortcut under "Connect to apps" in a message's ⋯ menu only after a person has used it once;
until then it sits behind "More message shortcuts…".

## 1.12.0 — Slack thread state lives in the routing store

Every Slack thread now has one row in the routing store: its agent, its initiator, the
collaborators the initiator allowed, its AgentInstance binding, and the task in flight on it. Run
`routing.store: valkey` (see 1.6.0): on `memory` the state is lost on every restart and the
gateway logs a warning at start. Nothing is migrated: a thread that exists at the upgrade gets one
fresh start on its next reply, and its initiator is whoever replies first. The row has one sliding
lifetime, `routing.threadTTL` (`--thread-ttl`), 90 days by default and `0` to never expire,
refreshed by every turn; after it the thread is forgotten and the next mention starts it over:
its author becomes the initiator and no grant carries over. The agent's session is the
controller's: its create is idempotent per person and thread, so the same person may get the
earlier session back while the controller still holds it. Decide whether 90 days suits your
workspace before upgrading. The 24-hour
access window is gone with it: while a thread lives, the initiator and the people they allowed
keep replying without mentioning the bot again, and their grants no longer lapse after a day of
silence.
`/agent <name> <question>` now also opens a conversation as a reply inside an existing thread.
The "🚀 Bringing in *Agent* to help…" launch announcement is gone: it was posted under the
agent's own name and read as the agent introducing itself. The agent's first reply, under the
agent's name, is now the first message of a conversation; the progress reaction or the working
indicator still shows at once that the message was heard.

The AgentInstance itself is unaffected by any of this: the kagent request id is derived from the
channel, the thread and the agent, never from the store key, so a thread that exists at the
upgrade gets its AgentInstance back — the same conversation — on its first turn afterwards; only
its initiator resets, as above. What does not carry over is the old binding row: a 1.10.0 gateway
wrote it at a five-part routing key (`…|<agentRef>`), and this release reads and writes only the
four-part key above, so those old keys are never looked at again. They carry no TTL of their own,
so Valkey keeps them until removed by hand; they are harmless, and doing so is optional, for
example `valkey-cli --scan --pattern 'klaus-gateway:route:*' | awk -F'|' 'NF==5' | xargs -r
valkey-cli del` (adapt to the installation's Valkey auth).

## 1.10.3 — the crd and configmap routing stores are gone

`routing.store: crd` and `routing.store: configmap` no longer exist; the gateway refuses to start
with `invalid --store`. The `controller.enabled` and `crd.install` values are gone too; a values
file that still sets them fails the chart's schema. Switch to `routing.store: valkey` (see 1.6.0)
before upgrading. The ChannelRoute CRD was a chart template: the upgrade deletes the
CustomResourceDefinition and with it every `ChannelRoute` object. No installation ran these stores.

## 1.10.0 — turn records, turn metrics, one trace per turn, the token refresh off the turn

Nothing to do for the metrics and the records: `/metrics` gains
`klaus_gateway_turn_total` and `klaus_gateway_turn_phase_seconds` (a handful
of series per channel; a ServiceMonitor already scraping the admin port picks
them up), and every turn logs a `turn_complete` record next to the
`turn_dispatch` it already logged.

Traces are exported when `observability.otlpEndpoint` is set, as before —
but the shape of a trace changed: the gateway's `<channel>.turn` span is now
the root and the kagent controller's `SendStreamingMessage` trace continues
it, so a Tempo search for `service.name=klaus-gateway` finds the whole turn
down to the actor. Two knobs are new: the endpoint may be a URL (its scheme
decides TLS; a bare `host:port` stays plaintext as before) and
`observability.otlpHeaders` adds headers to every export. On the agent
platform the meta chart sets both to the platform's OTLP gateway and its
tenant header by default, following its observability answer the way
kagent's exporters do; an installation that must not export sets
`klausGateway.observability.enabled: false` there.

The proactive token refresh changes the gateway's traffic to muster: one
`POST /oauth/token` per linked person who spoke in the last 48 hours, per
id_token lifetime, a few minutes before expiry — instead of the same call on
that person's first message after expiry. The count is the same, the
timing moves off the person's turn. A gateway that is restarted forgets whom
it served; the first message after a restart refreshes on the turn once, as
before.

## 1.6.0 — a routing store for installations (`routing.store: valkey`)

Every installation so far ran `routing.store: memory`: a gateway restart
dropped every thread's binding to its agent instance (the next reply started
a fresh conversation) and, since 1.5.0, the record of the turn in flight
whose result the restarted gateway would otherwise deliver. The chart's
cluster-backed stores were not a way out — `configmap` holds the whole table
in one object the chart grants no access to, `crd` needs the embedded
controller and cluster-scoped RBAC.

1.6.0 adds Valkey as a routing store: one key per thread, the entry's TTL as
the key's expiry, no volume, no API-server access. The agent platform already
runs a Valkey for muster's token store, so the switch is a values change:

```yaml
routing:
  store: valkey
  valkey:
    url: muster-valkey:6379
    existingSecret: agent-platform-secrets   # holds valkey-password
```

The gateway pod needs egress to the Valkey pods on 6379; on a Cilium
installation that is a connectivity-chart rule, not a gateway value. Every
Valkey call is bounded by `routing.valkey.timeout` (2 s): an outage fails the
turn with an error in the thread and fails readiness, both recover with the
server. Existing bindings are not migrated — the first reply in each thread
after the switch starts a fresh conversation once, as every restart did before.

`values.yaml` now states which stores are meant for installations (`valkey`,
`crd`) and what `bolt` needs to be durable (a mounted volume, which the chart
does not provide).

## 1.3.0 — the OBO link store moves off the volume (`obo.store: secret`)

The Slack on-behalf-of link store (`obo.storePath`, the encrypted bolt file)
so far lived on a ReadWriteOnce PersistentVolumeClaim (`obo.persistence`).
That binds the single gateway pod to one node: when the node is lost, the
replacement pod waits in `ContainerCreating` on `Multi-Attach error … Volume
is already exclusively attached to one node` until the node object is gone
(about four minutes on EBS), and a second replica is impossible.

1.3.0 adds a Kubernetes Secret as link-store backend. Every linked Slack user
is one entry of a single Secret in the release namespace, sealed with
`store-key` exactly as the bolt file sealed it, so nothing about the
encryption or the keys changes. The Deployment then needs no volume and no
`Recreate` strategy: a replacement pod is Ready on any node the moment it is
scheduled.

### The switch

```yaml
obo:
  store: secret          # default: bolt
  # storeSecretName: ""  # default <release>-obo-links, created by the chart
```

`store: bolt` (the default) leaves everything as it was; `obo.persistence`,
`existingClaim` and `storePath` keep their meaning.

### RBAC the Secret backend needs

The chart renders the link Secret (empty, `helm.sh/resource-policy: keep` so
an uninstall or reinstall never drops people's sign-ins) plus a `Role` and
`RoleBinding` that grant the gateway's ServiceAccount `get`, `update` and
`patch` on exactly that one Secret. Nothing else in the namespace becomes
readable. If you name a Secret you manage yourself (`obo.storeSecretName`),
the chart renders only the Role and RoleBinding for it; create the Secret
(type `Opaque`, no data) before the rollout, the gateway does not create it.

The gateway checks the Secret once at start and refuses to run when it is
missing or unreadable (log: `obo secret store: read secret …: forbidden`),
rather than treating every user as unlinked. With `serviceAccount.create:
false` bind the Role to your own ServiceAccount.

### Migration from the bolt file

The gateway imports the bolt file on the first start with the Secret backend
when `obo.storePath` is set and the file is mounted: every link the Secret
does not hold yet is copied in one write, the file is opened read-only and
left untouched, and only counts are logged (`imported links from bolt file
… imported=N total=N`). An entry already in the Secret wins, so the import
is safe to repeat and never overwrites a refresh token rotated after the
file was last written. Nobody has to sign in again.

Two rollouts, so the volume is still there for the import:

1. Set `obo.store: secret`; keep `obo.storePath` and `obo.persistence` as
   they are. The chart keeps mounting the claim (read-only now) and the
   `Recreate` strategy for this rollout; the gateway imports the links and
   serves from the Secret from then on. Check the log line and
   `kubectl get secret <release>-obo-links -o jsonpath='{.data}' | jq 'keys'`
   (the keys are Slack user IDs; the values are sealed).
2. Set `obo.persistence.enabled: false` and drop `obo.storePath`. The chart
   stops rendering the claim and the `Recreate` strategy; Helm deletes the
   `PersistentVolumeClaim` (`existingClaim` users keep theirs) and the pod
   rolls without a volume.

A fresh installation sets `store: secret` with no `storePath` and skips the
import. Rolling back to `store: bolt` before step 2 finds every link where
it was; after step 2 the file is gone with the claim and users link again.

### Multiple replicas

Writers use the Secret's `resourceVersion` for optimistic concurrency, so a
second replica can share the link store. The routing store still has to be
cluster-backed too (`routing.store: valkey`) before
`replicaCount` goes above one.
