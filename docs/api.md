# klaus-gateway API

klaus-gateway exposes the Slack adapter's own routes, the muster account-linking routes and the
team-review endpoint on its public mux, and health, readiness and metrics on the admin mux. The
Slack surface is documented in [channels-slack.md](channels-slack.md); this page covers the rest.

## Team-review endpoint

Through this surface a manager posts an ask into a team's Slack channel — the change spelled out,
the pull requests it lands as, an *Approve* button, a *Deny* button when the manager names a deny
tool, a link — or a notice that asks for nothing, and later the outcome of the action into the
review's thread. It is the inbound side of the [team review](slack-hitl-surface.md#10-team-review-a-managers-ask-to-a-team)
prompt. Mounted when `--reviews-enabled` is set (chart: `reviews.enabled`); requires the Slack
adapter and OBO account linking, since a click runs as the linked person.

### Authentication: the caller's own ServiceAccount

The caller sends the projected Kubernetes ServiceAccount token it already has:

```http
Authorization: Bearer <projected ServiceAccount token, audience klaus-gateway>
```

The gateway verifies it through the `TokenReview` API for its audience (`--reviews-audience`,
default `klaus-gateway`) and admits only the ServiceAccounts listed in
`--reviews-allowed-callers` (`system:serviceaccount:<namespace>:<name>`). No personal token, no
shared secret: the API server is the verifier. The caller projects its token for the audience:

```yaml
volumes:
- name: klaus-gateway-token
  projected:
    sources:
    - serviceAccountToken:
        audience: klaus-gateway
        expirationSeconds: 600
        path: token
```

| Situation | Status |
|---|---|
| No bearer token, or one the API server does not vouch for | 401 (`WWW-Authenticate: Bearer`) |
| ServiceAccount not in the allow-list | 403 |
| API server unreachable for the review | 503 |
| Invalid body (see below), or an invalid `Idempotency-Key` (see below) | 400 |
| A result for a review the gateway does not hold (unknown, or past its seven days) | 404 |
| The request with this `Idempotency-Key` is still running (see below) | 409 (`Retry-After`) |
| An `Idempotency-Key` sent before with another request (see below) | 422 |
| Slack refused the post | 502 |
| The `Idempotency-Key` could not be checked: the routing store did not answer | 503 |

A body is one JSON object: an unknown field, or anything but whitespace after the object, is an
invalid body.

### Retries: `Idempotency-Key`

Every POST of this page (the team reviews, the decisions and the conversations) takes an
`Idempotency-Key` header as defined by
[draft-ietf-httpapi-idempotency-key-header](https://datatracker.ietf.org/doc/draft-ietf-httpapi-idempotency-key-header/):
a Structured Field String ([RFC 9651](https://www.rfc-editor.org/rfc/rfc9651#section-3.3.3)),
so in double quotes, of the caller's choosing and new for every request (a UUID does). The key
is 1 to 128 bytes of printable ASCII, with no parameters; anything else, a bare unquoted value
included, is refused with `400`.

```http
Idempotency-Key: "<a new UUID for every request>"
```

With a key, a request can be sent again after a timeout, a lost connection or a restart of the
caller without posting twice:

- The first request with a key runs, and when it succeeds its answer is kept for **seven days**
  (the draft's expiration policy, section 2.3). The same request sent again with the key in that
  time posts nothing and gets that answer, the same status and body byte for byte.
- A request is the same when its method and path match and its body sets the same fields to the
  same values, as the gateway reads them (the draft's idempotency fingerprint, section 2.4, by
  field value match). Field order, whitespace and how a string is escaped do not matter; array
  order, string contents and every value do. The key on another request answers `422` and posts
  nothing; a body the gateway cannot read answers `400` and leaves the key free. A key is its
  caller's own: two ServiceAccounts never share one, nor do two ServiceAccounts of one name that
  were deleted and created again in between.
- The same request sent while the first is still running answers `409` with `Retry-After: 1`
  and posts nothing; send it again after that.
- Only a success is kept. Any other answer frees the key, and the request sent again runs again,
  as it does without one. A `502` says the gateway could not confirm the post: Slack's
  `chat.postMessage` takes no idempotency key, so when the connection to Slack failed after Slack
  accepted the message, or a review's notice was posted before the review failed, the retry posts
  again.
- A request with a key keeps running when its caller hangs up, so the retry finds its answer. A
  gateway that stops between reserving the key and answering (a restart, a crash), or cannot save
  the answer, leaves the key reserved: for five minutes the same request answers `409`, then it
  runs again, although the first attempt may have reached Slack.

Every refusal of a key (`400`, `409`, `422`, and `503` when the store did not answer) is an
[RFC 9457](https://www.rfc-editor.org/rfc/rfc9457) problem detail, `application/problem+json`,
whose `type` links this section:

```json
{"type": "https://github.com/giantswarm/klaus-gateway/blob/main/docs/api.md#retries-idempotency-key", "title": "Idempotency-Key is already used", "status": 422, "detail": "…"}
```

A request without the header runs every time it is sent. The idempotency records live in the
routing store (`--store`, chart `routing.store`) beside the reviews: on `valkey` one key per request,
`klaus-gateway:idempotency:<hash>`, with the seven days as its expiry; on `bolt` in its file; on `memory` they die with the
process.

### `POST /reviews`

```json
{
  "team": "team-bumblebee",
  "channel": "C0123ABCDE",
  "text": "*Enable* `agent-platform` on two installations for <@U…>: …",
  "summary": "*alex* asks to enable *agent-platform* on *a*, *b*",
  "actor": "alex@example.com",
  "pullRequests": [
    "https://github.com/giantswarm/a-configs/pull/12",
    "https://github.com/giantswarm/b-management-clusters/pull/7"
  ],
  "link": "https://github.com/giantswarm/platform-manager/actions/runs/4242",
  "approve": {
    "tool": "x_giantswarm-platform-manager_approve_action",
    "arguments": {"action": "a1"}
  },
  "deny": {
    "tool": "x_giantswarm-platform-manager_deny_action",
    "arguments": {"action": "a1"}
  },
  "noticeChannel": "C0456FGHIJ"
}
```

- `team` — the GitHub team (slug) whose linked members may decide. Required.
- `channel` — the Slack channel **ID** (`C…`), not a name: the message is rewritten in place after
  the decision and `chat.update` needs the ID. Required.
- `text` — the change spelled out, Slack mrkdwn, at most 3000 characters. The caller is a trusted
  service, so the text is rendered as written. Required.
- `summary` — the ask in one line, Slack mrkdwn, at most 300 characters and no line break (`\r`,
  `\n`, U+2028 or U+2029). Once the review is decided, the message in the channel is shortened to
  the outcome, the decider and this line, and `text`, the pull requests, the link and what the tool
  said move into a reply in its thread. Without it, the first line of `text` stands in when it
  fits in 300 characters. Optional.
- `actor` — the person whose action the review decides, as the gateway knows linked people: the
  **email** of the identity their Slack account was linked to (the gateway verifies the Slack
  profile's email against it at link time; it holds no GitHub login). Their own *Approve* is
  refused with a status line under the buttons — a second person decides; their *Deny* withdraws
  the action. The manager's own author check under the person's GitHub grant stands regardless.
  Optional.
- `pullRequests` — the pull requests the change lands as, one http(s) URL each, at most 25,
  rendered as one link per line named `owner/repo#n` for GitHub's URL shape. Optional.
- `link` — an http(s) URL, rendered as a button for anything the decision buttons do not cover,
  labelled by what it points to: *Open PR* (`/pull/<n>`), *Open run* (`/actions/runs/<id>`),
  *Open issue* (`/issues/<n>`), *Open repository* (a bare repository page), *Open link* otherwise.
  Optional.
- `approve.tool`, `approve.arguments` — the muster tool a member's click calls, verbatim, under
  that member's identity (their own token; muster and the tool see the person). `tool` required.
  The gateway reaches it through muster's `call_tool` meta-tool — the way every aggregated
  `x_<server>_<tool>` is exposed — and reads the tool's own `isError` verdict out of the envelope
  the meta-tool returns.
- `deny.tool`, `deny.arguments` — when given, the message carries a *Deny* button. The click opens
  a modal with one required box; the tool is called as the member with the arguments plus
  `"reason": "<what they typed>"` (up to 500 characters). Optional; `arguments` without a `tool`
  is refused.
- `noticeChannel` — a second Slack channel ID that receives the same text, the pull requests and
  the link as a notice without buttons — the Account Engineers' channel when a customer
  installation is a target. Posted before the review, so a channel Slack refuses fails the request
  before anything with buttons is up. Must differ from `channel`. Optional.

Unknown fields are refused. Response `201`:

```json
{"id": "8f3c2d…", "channel": "C0123ABCDE", "ts": "1726512345.000100", "notice_ts": "1726512344.000200"}
```

`notice_ts` locates the notice when `noticeChannel` was given.
`id` is the gateway's handle on the review; a click on the message is resolved against it, and
`POST /reviews/{id}/results` posts into its thread. The
review — the ask, its message, the decision state and the status line — is a record in the
gateway's routing store (`--store`, chart `routing.store`) for seven days, so on `valkey` (what
installations run; one key per review, `klaus-gateway:review:<id>`, the seven days as the key's
expiry) and on `bolt` a review posted before a gateway restart is approved by a click after it,
and a click on a review somebody approved before the restart is told who decided. On `memory`
the records die with the process, and a click on a dropped review rewrites the message to say it
expired. A review past its seven days reads the same, and the manager posts the ask again. A
store that does not answer a click is not an expiry: the clicker is told to click again in a
moment, and the message keeps its buttons.

One decision closes a review across replicas too: the click's claim on the record is a
compare-and-set on the Valkey store, so of two clicks only one calls the tool and the other is
told who decided (and how: approved or denied). A claim left without an outcome for seven minutes
— a gateway that died during the tool call, which the muster client bounds to a minute, or to six
while muster waits for an accepted sign-in — is
taken over by the next click instead of holding the review for the rest of its seven days. A
*Deny* click holds nothing: the modal it opens claims the review on submission.

The tool's answer decides what the click did. A success closes the review; what the tool said is
shown to the team in the thread reply that carries the ask — a plain text as written, a JSON object by its `message`
field (a tool that answers agents with structured data puts the sentence for the channel there),
nothing of structured data without one; a denial also shows the typed reason. An error result is
a refusal (the manager finding the person outside the team, or the author of the change) and is
written once, as a status line under the buttons naming the clicker, the decision and the reason,
where the clicker and the team both read it; the review stays open.
A URL mode elicitation muster asks for, such as signing in or approving a tool call, is not a refusal: the clicker gets a Connect prompt with muster's message and URL. Opening the URL decides nothing. *Done* or the elicitation return requests a retry with `accept`; muster determines whether the interaction succeeded, then runs the call or asks again. A successful retry submits the decision as the person without a second click on the review.

### `POST /reviews/{id}/results`

The outcome of the action the review approved — the pull requests merged, the rollout, the probes
green or the one that failed — posted as a reply in the review message's thread, so one thread
carries the whole action. Post as many as the action has stages.

```json
{"text": "✅ Merged and rolled out on both installations; every probe green.", "link": "https://github.com/giantswarm/platform-manager/actions/runs/4242"}
```

- `text` — Slack mrkdwn, at most 3000 characters, rendered as written. Required.
- `link` — an http(s) URL, rendered as a context line labelled by its kind (see `link` above).
  Optional.
- `outcome` — closes a review nobody decided, when the result makes it moot: its pull requests
  were merged or closed outside the manager. Plain text, at most 150 characters, one line.
  Optional. The buttons go and the message is shortened like a decided one, to
  `*<outcome>* for <team>: <summary>`; the ask, the pull requests and the link go into a reply in
  its thread ahead of the result. A later click is told the review is closed and why. A review
  already decided or closed keeps its message, and the result is only posted. While a click's
  decision is in flight the outcome waits for it: a decision that goes through keeps its own
  line, one that does not closes the review instead of reopening it. A store that cannot record
  the close answers `502` and posts nothing.

```json
{"text": "Merged outside the manager by sam: <https://github.com/giantswarm/a-configs/pull/12|giantswarm/a-configs#12>. *rowan* is rolling out.", "outcome": "Merged outside the manager by sam"}
```

`{id}` is the `id` `POST /reviews` returned. Response `201` with `id`, `channel` and the reply's
`ts`; `404` for a review the gateway does not hold — unknown, or past its seven days (on
`routing.store: memory`, a gateway restart).

### `POST /notices`

Same authentication and fields as `POST /reviews` except `actor`, `approve`, `deny` and
`noticeChannel`; renders without buttons, the pull requests as links and the link as a context
line. Response `201` with `channel` and `ts`.

## Decisions

Through the same surface, with the same authentication and `Idempotency-Key`, a service puts a
decision to a person or a team: one Slack message with the question, the status quo, a *Choose* button per option and an
*Answer in my own words* button, answered by a click, the modal or a reply in its thread. Every
answer calls the decision's answer tool through muster as the person who answered. What it looks
like and how an answer goes: [slack-hitl-surface.md](slack-hitl-surface.md#13-decision-a-question-to-a-person-or-a-team).

### `POST /decisions`

```json
{
  "person": "alex@example.com",
  "note": "614",
  "question": "Roll kagent v1.1.1 onto gazelle tonight?",
  "statusQuo": "graveler and glean run v1.1.1 since Tuesday without a restart.",
  "options": [
    {"label": "Roll tonight", "consequence": "The lane clears at 22:00."},
    {"label": "Wait for Monday", "consequence": "Nothing rolls before Monday."}
  ],
  "recommend": 2,
  "due": "2026-10-01T08:00:00Z",
  "default": "Wait for Monday.",
  "askedBy": "the platform supervisor on gazelle",
  "answer": {"tool": "x_beekeeper_note_answer", "arguments": {"note": "614"}}
}
```

- `person` — the email of the person it is for: a direct message from the app. Or `team` (shown
  in the message) with `channel`, the Slack channel ID it is posted to. Exactly one addressee.
- `question` — one line, at most 150 characters: the message's header. Required.
- `statusQuo` — what is true now and why the question arises, Slack mrkdwn, at most 3000
  characters. Required.
- `options` — 0 to 10, each a `label` (one line, at most 75 characters) and an optional
  `consequence` (mrkdwn). Without options the decision is answered in the person's own words.
- `recommend` — the recommended option, 1-based; 0 or absent recommends none.
- `due` — RFC 3339, in the future. Required; `default` — what the asker applies then, at most 1000
  characters. Required.
- `askedBy` — who asks, one line. Required; `note` — the asker's reference, shown as `note #<note>`.
- `answer` — the muster tool every answer calls as the person, with `arguments` plus `choice`
  (1-based) and `text` when the answer has them. Required.

Unknown fields are refused. Response `201` with `id` (`<channel>-<ts>`), `channel` (a person's
direct message conversation) and `ts`; `422` when no member of the Slack workspace has the
person's email.

### `POST /decisions/{id}/close`

```json
{"outcome": "defaulted", "text": ""}
```

`outcome` is `answered`, `defaulted` or `withdrawn`; `text`, at most 3000 characters, is shown
with an answer given elsewhere or a withdrawal. The message loses its buttons and says how the
decision closed; a later click is refused. Call it on every path the decision closes by,
including an answer given through the message, which keeps the answer and who gave it. Response
`200` with `id`, `channel` and `ts`; `404` for a decision the gateway does not hold — unknown, or
past its due time plus seven days.

## Conversations

Through the same surface, with the same authentication and `Idempotency-Key`, a service holds a
conversation with one person on behalf of an agent the gateway does not run, such as the person's guide on their own
machine: a direct message from the app whose thread is bound to the conversation. A reply of the
person's in that thread calls the conversation's reply tool through muster as the person; the
service posts the agent's answers back into the thread. What it looks like:
[slack-hitl-surface.md](slack-hitl-surface.md#14-conversation-a-persons-thread-with-an-agent-the-gateway-does-not-run).

### `POST /conversations`

```json
{
  "person": "alex@example.com",
  "from": "Your guide",
  "text": "The supervisor asks whether the rollout goes ahead **tonight**.",
  "reply": {"tool": "x_beekeeper_send_message", "arguments": {"to": "local:<machine>/<guide>"}}
}
```

- `person` — the email of the person the conversation is with. Required.
- `from` — the agent the person talks to, one line of at most 200 characters, shown under the
  opening message. Required.
- `text` — the opening message, Slack markdown, at most 12000 characters. Required.
- `reply` — the muster tool a reply of the person's calls as the person, with `arguments` plus
  `message`: the reply as an A2A Message (`messageId`, `role`, `contextId` — the conversation's
  id —, `parts`, `metadata.source` `slack`). `arguments` must not carry `message`. Required.

Unknown fields are refused. Response `201` with `id` (`<channel>-<ts>`), `channel` (the person's
direct message conversation) and `ts`; `422` when no member of the Slack workspace has the
person's email.

### `POST /conversations/{id}/messages`

```json
{"text": "Noted; I hand it to the supervisor."}
```

`text`, Slack markdown of at most 12000 characters, is posted into the conversation's thread.
Response `201` with `id`, `channel` and the message's `ts`; `404` for a conversation the gateway
does not hold — unknown, or quiet for 30 days. Each message, and each reply delivered, keeps the
conversation another 30 days.

### `GET /groups/{group}/members/{email}`

Whether the person with `email` is in the workspace's enabled user group whose handle is `group`
(`team-bumblebee` for `@team-bumblebee`): a service that lets a team decide asks it who is on the
team. Response `200` with `{"member": true}` or `{"member": false}` (also for a person the
workspace does not know); `404` when no enabled group has the handle; `502` when Slack cannot be
asked. Needs the app's `usergroups:read` scope.

## Admin surface

Served on the admin port (default `:8081`):

- `GET /healthz` -- liveness
- `GET /readyz`  -- readiness (probes the routing store)
- `GET /metrics` -- Prometheus scrape endpoint: the public mux's request counter and latency,
  `klaus_gateway_turn_total{channel,outcome,failure_class}` and `klaus_gateway_turn_phase_seconds{channel,phase}`
  for the channel turns (see [deployment.md](deployment.md#observability))
