// Package store defines the interface for the klaus-gateway routing table and
// the other records the gateway must not lose while their Slack message is
// live: the team reviews.
//
// A routing entry maps (channel, channel-id, thread) to everything the gateway
// holds for that conversation: the agent and the kagent Session its
// turns are routed to. A review record is one posted team review and its
// decision state (Review). Stores persist both across restarts where possible
// (bolt, valkey) or keep them in memory.
package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"
)

// Key identifies a conversation thread. A thread is shared by its
// participants, so every participant reaches the same row.
type Key struct {
	Channel   string
	ChannelID string
	ThreadID  string
}

// String returns the canonical serialised form used as a storage key: three
// pipe-separated parts. The format is stable: stores rely on it for on-disk
// keys.
func (k Key) String() string {
	return strings.Join([]string{
		escape(k.Channel),
		escape(k.ChannelID),
		escape(k.ThreadID),
	}, "|")
}

// ParseKey inverts Key.String. A key written by a gateway older than the
// Slack-only release carried a fourth (user) part; it no longer parses, and a
// store that lists its keys skips the row — the thread's next message writes
// it afresh.
func ParseKey(s string) (Key, error) {
	parts := strings.Split(s, "|")
	if len(parts) != 3 {
		return Key{}, fmt.Errorf("invalid key %q: expected 3 parts", s)
	}
	return Key{
		Channel:   unescape(parts[0]),
		ChannelID: unescape(parts[1]),
		ThreadID:  unescape(parts[2]),
	}, nil
}

// ErrConflict reports that an update exhausted its compare-and-set attempts.
var ErrConflict = errors.New("store: entry kept changing under concurrent writers")

// skippedKeysOnce guards the one Info line per process. Readiness lists on
// every probe for the memory and bolt stores, so the per-call record has to
// stay at Debug; the first skip is also the evidence an operator needs for the
// upgrade, and installations run at info.
var skippedKeysOnce sync.Once

// LogSkippedKeys reports the rows a List had to leave out because their key is
// of an older layout — every row written before the key lost its user slot.
// The first such List in the process logs once at Info, so the upgrade leaves
// evidence at the level installations run at; every List after it records the
// count at Debug. Nothing is logged when none were skipped.
func LogSkippedKeys(backend string, skipped int) {
	if skipped == 0 {
		return
	}
	skippedKeysOnce.Do(func() {
		slog.Info("routing store: rows written before the Slack-only release were skipped, their key carries the old user slot; the threads they belong to start over on their next message",
			"record", "store_keys_skipped", "backend", backend, "skipped", skipped)
	})
	slog.Debug("routing store: rows skipped, their key is of an older layout",
		"backend", backend, "skipped", skipped)
}

// ResetSkippedKeysOnce re-arms the one-per-process Info line. For tests only.
func ResetSkippedKeysOnce() { skippedKeysOnce = sync.Once{} }

func escape(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	return strings.ReplaceAll(s, "|", `\p`)
}

func unescape(s string) string {
	s = strings.ReplaceAll(s, `\p`, "|")
	return strings.ReplaceAll(s, `\\`, `\`)
}

// Entry is the one row a conversation thread has: everything the gateway must
// not lose across a restart. The agent the thread is bound to and its
// Session plus the task in flight on it, and the channel's own facts
// about the thread, its initiator and the users it granted.
//
// Several writers read-modify-write this row (a channel's grant, the facade's
// task record, the binding), so they write through Store.Update, and each
// keeps the fields it does not own.
type Entry struct {
	// AgentRef is the agent the thread is bound to, in the shape the
	// deployment spells it. Never "" standing for the default: a changed
	// default must not fork the conversation.
	AgentRef string `json:"agent_ref,omitempty"`
	// AgentInstanceID is the kagent Session (a controller-assigned UUID)
	// the conversation's A2A turns are routed to. The field, its JSON name
	// and InstanceCreator's keep the names rows are stored under.
	AgentInstanceID string `json:"agent_instance_id,omitempty"`
	// TaskID identifies the A2A task whose channel delivery is unacknowledged.
	TaskID string `json:"task_id,omitempty"`
	// Recovery and DeliveryProgress belong to TaskID and are cleared with it.
	Recovery         map[string]string `json:"resume,omitempty"`
	DeliveryProgress DeliveryProgress  `json:"delivered,omitzero"`
	// Share is the Session share the thread's granted users run their
	// turns through: the session belongs to its creator, and the share lets
	// another person act on it as themselves. Bound to AgentInstanceID and
	// dropped with the binding.
	Share *Share `json:"share,omitempty"`
	// ShareRefusal is the controller's refusal to share AgentInstanceID, met
	// by a collaborator's turn: nobody but the session's creator may instruct
	// it, so a newcomer is refused at once instead of asking the initiator to
	// let them in. Bound to AgentInstanceID and dropped with the binding.
	ShareRefusal *ShareRefusal `json:"share_refusal,omitempty"`
	// InstanceCreator is the channel user whose token created
	// AgentInstanceID: the session is theirs, so their turns need no share
	// and its lifecycle (minting and revoking the share, a reset) runs under
	// their token. Usually the initiator; a collaborator when their turn
	// opened the binding while the initiator was signed out. Empty on a row
	// written before it was recorded, which reads as the initiator. Dropped
	// with the binding.
	InstanceCreator string `json:"instance_creator,omitempty"`
	// Workspace is the workspace the thread's Session runs in: a chosen one,
	// or None for an explicit "no workspace". nil means the thread was not
	// asked yet. Written with the binding and dropped with it, like Share and
	// InstanceCreator.
	Workspace *WorkspaceChoice `json:"workspace,omitempty"`
	// WorkspaceReaders are the users besides the initiator the workspace-manager
	// found able to read every repository of Workspace: their turns on the
	// Session pass without asking again. Names only, never a grant. Dropped
	// with the binding, and whenever Workspace changes.
	WorkspaceReaders []string `json:"workspace_readers,omitempty"`
	// RequestGenerations holds, for the base request id of a Session start
	// (the thread, its agent and its workspace hashed), the generation the
	// thread's next start under it takes. A start spends its request id when
	// agent-manager answers it with a Session of another Agent (one older than
	// v4.2.0-rc.2 drops public): the controller keeps that request id for that
	// Session, so the next start takes the generation after it, a request id of
	// its own. The binding's request id is spent the same way when its Session
	// is deleted (a reset, or a Session the controller no longer has): the
	// controller keeps a deleted Session's request id too. A base no start
	// spent has no entry and starts under the base id itself. Kept across a
	// rebind, a reset and the end of a conversation; it goes when the store
	// drops the row.
	RequestGenerations map[string]int `json:"request_generations,omitempty"`
	// Initiator is the user whose mention launched the thread, and Granted the
	// users that initiator allowed into it. Written by the channel adapter:
	// the facts it cannot recover after a restart.
	Initiator string   `json:"initiator,omitempty"`
	Granted   []string `json:"granted,omitempty"`
	// Held is what the channel adapter holds for the thread between turns
	// and must not lose across a restart: the messages it parked while their
	// sender signs in or the initiator decides on them, and the prompt a
	// paused task waits on. The adapter owns its shape and the expiry of what
	// it holds.
	Held json.RawMessage `json:"held,omitempty"`
	// MutedAt is the channel's timestamp of the message that muted the
	// thread, "" while it is not muted: the agent then answers only messages
	// that mention it, and the first one to reach a turn ends the mute. Its
	// own field, not part of Held: it lives only in the row, and the gate that
	// reads it on every thread reply does not decode Held.
	MutedAt string `json:"muted_at,omitempty"`

	CreatedAt time.Time     `json:"created_at"`
	LastSeen  time.Time     `json:"last_seen"`
	TTL       time.Duration `json:"ttl"`
}

// Share is a thread's Session share. The token is held sealed: it is a
// bearer capability on the session, so a copy of the row must not be enough
// to use it.
type Share struct {
	// ID names the share at the controller, for a revoke.
	ID string `json:"id"`
	// InstanceID is the Session the share was minted for.
	InstanceID string `json:"instance_id"`
	// Sealed is the share token, encrypted and bound to the thread and the
	// session.
	Sealed []byte `json:"sealed"`
	// ExpiresAt is when the controller stops honouring the token; zero means
	// never.
	ExpiresAt time.Time `json:"expires_at,omitzero"`
}

// ShareRefusal records the controller's refusal to share a Session.
type ShareRefusal struct {
	// InstanceID is the Session the controller refused to share.
	InstanceID string `json:"instance_id"`
	// Reason is the controller's text, shown to whoever the refusal stops.
	Reason string `json:"reason"`
}

// WorkspaceChoice is what a thread chose for its Session's workspace: the
// workspace by namespace and name, or None for "no workspace". The Slack
// prompt records the name alone: the workspace-manager names a workspace
// uniquely in the installation.
type WorkspaceChoice struct {
	Namespace string `json:"namespace,omitempty"`
	Name      string `json:"name,omitempty"`
	None      bool   `json:"none,omitempty"`
}

// Chosen reports whether w names a workspace: false for nil (not asked yet)
// and for None.
func (w *WorkspaceChoice) Chosen() bool {
	return w != nil && !w.None
}

// Equal reports whether w and o are the same choice; nil equals only nil.
func (w *WorkspaceChoice) Equal(o *WorkspaceChoice) bool {
	if w == nil || o == nil {
		return w == o
	}
	return *w == *o
}

// String renders the choice for logs: "" for nil, "none", "name", or
// "namespace/name".
func (w *WorkspaceChoice) String() string {
	switch {
	case w == nil:
		return ""
	case w.None:
		return "none"
	case w.Namespace == "":
		return w.Name
	default:
		return w.Namespace + "/" + w.Name
	}
}

// DeliveryProgress identifies rendered output so recovery can skip its prefix.
type DeliveryProgress struct {
	// TextLen is the length, in bytes, of the answer text posted so far.
	TextLen int `json:"text_len,omitempty"`
	// StreamTS is the streamed message the answer is landing in, empty when
	// none is open, and StreamLen how many bytes of it that message carries.
	// A process continuing the turn appends to that message instead of opening
	// a second one, and counts on toward the per-message text cap.
	StreamTS  string `json:"stream_ts,omitempty"`
	StreamLen int    `json:"stream_len,omitempty"`
}

// IsZero reports whether nothing has been delivered; encoding/json's omitzero
// drops the field then.
func (d DeliveryProgress) IsZero() bool {
	return d.TextLen == 0 && d.StreamTS == ""
}

// Expired reports whether the entry has aged past its TTL relative to now.
// A zero TTL means never expire.
func (e Entry) Expired(now time.Time) bool {
	if e.TTL <= 0 {
		return false
	}
	return now.Sub(e.LastSeen) > e.TTL
}

// KeyEntry pairs a Key with its Entry for listing.
type KeyEntry struct {
	Key   Key
	Entry Entry
}

// Review is one team review — the ask a manager posted into a team's channel
// through POST /reviews — and its decision state: everything the Slack
// adapter needs to resolve a click on the message's Approve button, kept for
// as long as the button is live (TTL from PostedAt) so a gateway restart does
// not turn an open review into an expired one.
type Review struct {
	// ID is the gateway's handle on the review; the Approve button carries it.
	ID string `json:"id"`
	// Channel is the Slack channel the review was posted to and TS the message
	// it is: the decision rewrites that message in place.
	Channel string `json:"channel"`
	TS      string `json:"ts"`
	// Team, Text and Link are the ask as posted: the team whose linked members
	// may decide, the change spelled out, the link for anything else.
	Team string `json:"team"`
	Text string `json:"text"`
	Link string `json:"link,omitempty"`
	// Summary is the ask in one line, what the message is shortened to once
	// the review is decided; "" for the first line of Text.
	Summary string `json:"summary,omitempty"`
	// Actor is the email of the person whose action the review decides; ""
	// for a review without one. Their own approval is refused.
	Actor string `json:"actor,omitempty"`
	// PullRequests are the pull requests the change lands as, as URLs.
	PullRequests []string `json:"pull_requests,omitempty"`
	// Tool and Arguments are the muster tool call a member's approval makes,
	// verbatim, under that member's identity.
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments,omitempty"`
	// DenyTool and DenyArguments are the call a member's denial makes, with
	// the typed reason added; "" for a review without a Deny button.
	DenyTool      string         `json:"deny_tool,omitempty"`
	DenyArguments map[string]any `json:"deny_arguments,omitempty"`

	// DecidedBy is the user whose decision is in flight or done; "" while the
	// review is open. ClaimedAt is when that user's click took the review.
	DecidedBy string    `json:"decided_by,omitempty"`
	ClaimedAt time.Time `json:"claimed_at,omitzero"`
	// Done is set once the decision went through; the record then stays until
	// its TTL so a late click is told who decided. Denied says the decision
	// in flight or done is a denial.
	Done   bool `json:"done,omitempty"`
	Denied bool `json:"denied,omitempty"`
	// Status is the line the team reads under the buttons: the latest attempt
	// that did not decide the review. "" shows none.
	Status string `json:"status,omitempty"`
	// Closed is the outcome a manager's result closed the review with, nobody
	// having decided it; Done is set with it.
	Closed string `json:"closed,omitempty"`

	// Decision is set on a decision — a question put to a person or a team
	// through POST /decisions — and nil on a team review. A decision keeps the
	// review's fields for what they are there: Channel and TS its message,
	// Team the team it went to ("" for a person), Text the question, Tool and
	// Arguments the answer tool, and the claim (DecidedBy, ClaimedAt, Done,
	// Status) as for a review.
	Decision *Decision `json:"decision,omitempty"`
	// Conversation is set on a conversation — a thread a service holds with
	// one person through POST /conversations — and nil otherwise. It keeps
	// the review's fields for what they are there: Channel and TS its opening
	// message, Text the opening text, Tool and Arguments the tool a reply of
	// the person's calls. Its TTL slides with every message.
	Conversation *Conversation `json:"conversation,omitempty"`
	// Refusal is set on an egress refusal notice — the direct message that
	// tells an agent's creator about a destination its egress refused — and
	// nil otherwise. Channel and TS are the message, rewritten in place as
	// refusals within the window are counted into it; the TTL is the window,
	// so the next refusal after it is a new notice.
	Refusal *Refusal `json:"refusal,omitempty"`

	PostedAt time.Time     `json:"posted_at"`
	TTL      time.Duration `json:"ttl"`
}

// Expired reports whether the review has aged past its TTL relative to now.
// A zero TTL means never expire.
func (r Review) Expired(now time.Time) bool {
	if r.TTL <= 0 {
		return false
	}
	return now.Sub(r.PostedAt) > r.TTL
}

// Decision is what a decision adds to its record: the question's context,
// the options, the due time with its default, and how it closed.
type Decision struct {
	// Note names the asker's note the decision is, for the message's context
	// line.
	Note      string           `json:"note,omitempty"`
	StatusQuo string           `json:"status_quo"`
	Options   []DecisionOption `json:"options,omitempty"`
	// Recommend is the recommended option, 1-based; 0 recommends none.
	Recommend int       `json:"recommend,omitempty"`
	Due       time.Time `json:"due"`
	Default   string    `json:"default"`
	AskedBy   string    `json:"asked_by"`

	// Outcome is how the decision closed (DecisionAnswered, DecisionDefaulted,
	// DecisionWithdrawn); "" while it is open. Choice (1-based, 0 for none)
	// and Answer are what the person answered here, ClosedAt when it closed,
	// and CloseText the text its close carried.
	Outcome   string    `json:"outcome,omitempty"`
	Choice    int       `json:"choice,omitempty"`
	Answer    string    `json:"answer,omitempty"`
	CloseText string    `json:"close_text,omitempty"`
	ClosedAt  time.Time `json:"closed_at,omitzero"`
}

// Conversation is what a conversation adds to its record: whom it is with
// and who talks to them.
type Conversation struct {
	// Person is the email of the person the conversation is with, and
	// SlackUser their Slack user: only their replies are delivered.
	Person    string `json:"person"`
	SlackUser string `json:"slack_user"`
	// From names the agent the person talks to.
	From string `json:"from"`
}

// Refusal is what an egress refusal notice adds to its record: the agent
// and destination it is about, and what was refused since it was posted.
type Refusal struct {
	Namespace   string `json:"namespace"`
	Agent       string `json:"agent"`
	DisplayName string `json:"display_name,omitempty"`
	Creator     string `json:"creator"`
	// Runtime and HarnessTitle are channels.EgressRefusal's.
	Runtime      string `json:"runtime,omitempty"`
	HarnessTitle string `json:"harness_title,omitempty"`
	Scheme       string `json:"scheme"`
	Host         string `json:"host"`
	Port         int    `json:"port"`
	AgentURL     string `json:"agent_url,omitempty"`
	// Count is the requests refused since the notice; Sessions the distinct
	// Sessions they came from, at most RefusalSessionsMax kept, and
	// MoreSessions how many beyond those.
	Count        int      `json:"count"`
	Sessions     []string `json:"sessions,omitempty"`
	MoreSessions int      `json:"more_sessions,omitempty"`
	// FirstAt and LastAt are when the first and the latest of them were
	// observed.
	FirstAt time.Time `json:"first_at"`
	LastAt  time.Time `json:"last_at"`
}

// RefusalSessionsMax bounds the Sessions a refusal record names.
const RefusalSessionsMax = 50

// DecisionOption is one answer a decision offers: a short label and what
// choosing it does.
type DecisionOption struct {
	Label       string `json:"label"`
	Consequence string `json:"consequence,omitempty"`
}

// The outcomes a decision closes with.
const (
	DecisionAnswered  = "answered"
	DecisionDefaulted = "defaulted"
	DecisionWithdrawn = "withdrawn"
)

// ReviewStore keeps team-review records (Review), decisions among them, by id.
type ReviewStore interface {
	// PutReview upserts a review record; one that has already expired is
	// removed instead.
	PutReview(ctx context.Context, r Review) error
	// GetReview returns the record for id, or (_, false, nil) when it is
	// unknown or expired.
	GetReview(ctx context.Context, id string) (Review, bool, error)
	// UpdateReview applies mutate to the record at id and writes the result
	// when mutate returns true. found is false for an unknown or expired
	// review; mutate is not called then. The read-modify-write is atomic
	// against every other writer of the record, replicas included: a backend
	// shared by processes writes only when the record is unchanged since it
	// was read and re-reads otherwise, so mutate may run more than once and
	// must derive what it reports from the record it is given.
	UpdateReview(ctx context.Context, id string, mutate func(r *Review) bool) (found bool, err error)
}

// DedupRecord tracks an inbound delivery by its event ID or message key, or
// marks a once-per-window notice as posted. This is application state, not a protocol authorization decision.
type DedupRecord struct {
	// Holder identifies the delivery holding the reservation; empty once accepted.
	Holder string `json:"holder,omitempty"`
	// Accepted means preparation before acknowledgement succeeded, not execution.
	Accepted bool `json:"accepted,omitempty"`
	// ExpiresAt ends the reservation, the accepted delivery's retention or
	// the notice's window.
	ExpiresAt time.Time `json:"expires_at"`
}

// Expired reports whether the record has expired; the zero record is expired.
func (a DedupRecord) Expired(now time.Time) bool {
	return !now.Before(a.ExpiresAt)
}

// DedupStore keeps delivery reservations, accepted delivery markers and
// once-per-window notice marks by key.
type DedupStore interface {
	// UpdateDedup applies mutate to the record at key, the zero
	// DedupRecord when none is live, and writes the result when mutate
	// returns true; a record mutate leaves expired is removed. The
	// read-modify-write is atomic against every other writer of the key,
	// replicas included, as Update's is: mutate may run more than once and
	// must derive what it reports from the record it is given.
	UpdateDedup(ctx context.Context, key string, mutate func(record *DedupRecord, found bool) bool) error
}

// ElicitationPromptRecord is a URL elicitation prompt a channel adapter posted
// and the person it asked: what answering it continues, and whether it was
// answered. It is application state, not an OAuth grant or an MCP
// elicitation: the adapter's continuation carries those as it got them.
type ElicitationPromptRecord struct {
	// UserID is the channel user the prompt asks; only their answer counts.
	UserID string `json:"user_id"`
	// Answered is set by the first answer that counts. The record stays until
	// it expires so a later answer is told the prompt was answered.
	Answered bool `json:"answered,omitempty"`
	// ReturnKeySHA256 is the SHA-256 of the random key the prompt's link
	// carries back to the gateway; empty when the link carries none. The key
	// itself is never stored.
	ReturnKeySHA256 []byte `json:"return_key_sha256,omitempty"`
	// Continuation is what answering the prompt runs, in the adapter's own
	// encoding.
	Continuation json.RawMessage `json:"continuation,omitempty"`
	// ExpiresAt ends the prompt: after it no answer continues anything.
	ExpiresAt time.Time `json:"expires_at"`
}

// Expired reports whether the record has expired; the zero record is expired.
func (p ElicitationPromptRecord) Expired(now time.Time) bool {
	return !now.Before(p.ExpiresAt)
}

// ElicitationPromptStore keeps elicitation prompt records by the prompt's id.
type ElicitationPromptStore interface {
	// UpdateElicitationPrompt applies mutate to the record at id, the zero
	// ElicitationPromptRecord when none is live, and writes the result when mutate returns true; a
	// record mutate leaves expired is removed. The read-modify-write is
	// atomic against every other writer of the id, replicas included, as
	// UpdateDedup's is: mutate may run more than once and must derive what it
	// reports from the record it is given.
	UpdateElicitationPrompt(ctx context.Context, id string, mutate func(record *ElicitationPromptRecord, found bool) bool) error
}

// IdempotencyRecord is the result of a service request sent with an
// Idempotency-Key (draft-ietf-httpapi-idempotency-key-header, which leaves
// the stored result unnamed): the same request sent again is answered from it
// instead of running a second time. While Status is 0 the request that
// reserved the key has not answered. It is application state, not an OAuth
// grant or a token.
type IdempotencyRecord struct {
	// Fingerprint is the draft's idempotency fingerprint (section 2.4) of the
	// request the key was first sent with.
	Fingerprint string `json:"fingerprint"`
	// ReservedAt is when that request reserved the key.
	ReservedAt time.Time `json:"reserved_at"`
	// Status and Body are the answer to keep.
	Status int    `json:"status,omitempty"`
	Body   string `json:"body,omitempty"`
	// ExpiresAt ends the record; the key is free again after it.
	ExpiresAt time.Time `json:"expires_at"`
}

// Expired reports whether the record has expired; the zero record is expired.
func (r IdempotencyRecord) Expired(now time.Time) bool {
	return !now.Before(r.ExpiresAt)
}

// IdempotencyStore keeps idempotency records by id.
type IdempotencyStore interface {
	// UpdateIdempotencyRecord applies mutate to the record at id, the zero
	// IdempotencyRecord when none is live, and writes the result when mutate
	// returns true; a record mutate leaves expired is removed. The
	// read-modify-write is atomic against every other writer of the id,
	// replicas included, as UpdateDedup's is: mutate may run more than once
	// and must derive what it reports from the record it is given.
	UpdateIdempotencyRecord(ctx context.Context, id string, mutate func(record *IdempotencyRecord, found bool) bool) error
}

// Store is the routing-table backend, and the review, deduplication,
// elicitation prompt and idempotency stores with it: one durable state for
// the gateway.
type Store interface {
	Get(ctx context.Context, k Key) (Entry, bool, error)
	List(ctx context.Context) ([]KeyEntry, error)
	// Update applies mutate to the entry at k — the zero Entry when none is
	// live — and writes the result when mutate returns true. The
	// read-modify-write is atomic against every other writer of the entry
	// (a channel's grant, the facade's task record, the binding), replicas
	// included: a backend shared by processes writes only when the entry is
	// unchanged since it was read and re-reads otherwise, so mutate may run
	// more than once and must derive what it reports from the entry it is
	// given. A backend that keeps losing that race fails with ErrConflict.
	Update(ctx context.Context, k Key, mutate func(e *Entry, found bool) bool) error
	ReviewStore
	DedupStore
	ElicitationPromptStore
	IdempotencyStore
	Close() error
}
