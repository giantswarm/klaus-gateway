// Package channels defines the surface channel adapters share with the rest
// of klaus-gateway.
//
// Adapters receive a Gateway facade from the server wiring and call into it to
// stream a completion. They never depend on the routing store or the kagent
// client directly -- that wiring lives in the facade implementation.
package channels

import (
	"context"
	"errors"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// ErrShutdown is the cancellation cause of a turn the gateway's own shutdown
// cut short. A channel adapter cancels its lifecycle context with it (see
// context.WithCancelCause), so everything downstream can tell a restart from a
// user's stop: the facade leaves such a task running at the controller — its
// result is delivered after the restart — where a plain cancellation cancels
// the task server-side.
var ErrShutdown = errors.New("channels: the gateway is shutting down")

// ErrTurnLockLost is the cancellation cause of a turn whose process lost its
// thread's lock: another process may hold the thread now. As on ErrShutdown,
// the facade leaves the task running and its record in place, for the process
// that takes the lock next to resubscribe to.
var ErrTurnLockLost = errors.New("channels: thread turn lock lost")

// PreserveTurnRecord reports whether shutdown or lock loss requires keeping
// the task's delivery record for recovery without requesting cancellation.
func PreserveTurnRecord(ctx context.Context) bool {
	cause := context.Cause(ctx)
	return errors.Is(cause, ErrShutdown) || errors.Is(cause, ErrTurnLockLost)
}

// ErrShareUnavailable refuses a collaborator's turn on a thread whose
// Session holds no share yet while its creator's token cannot be minted:
// without either, the controller refuses the collaborator on a session that
// is not theirs.
var ErrShareUnavailable = errors.New("channels: the thread's session is not shared yet and its creator is signed out")

// ErrNoWorkspaceGrant refuses the start of a Session in a chosen workspace
// whose turn carries no grant for it: the Session would run without the
// workspace under its key.
var ErrNoWorkspaceGrant = errors.New("channels: no workspace grant for the Session's workspace")

// Gateway is the server-side surface adapters call back into. The wiring in
// main.go provides the concrete implementation (Facade).
type Gateway interface {
	// SendCompletion runs msg's turn on the thread's Session and streams
	// its reply. The adapter acknowledges settled delivery with CompleteDelivery.
	SendCompletion(ctx context.Context, msg InboundMessage) (<-chan OutboundDelta, error)

	// ResumesTurns reports whether a turn cut short by a shutdown is delivered
	// after the restart (the record must outlive the process).
	ResumesTurns() bool
	// InFlightTurns lists channel's turns with unsettled delivery records;
	// InFlightTurn is the one on msg's thread, if any.
	InFlightTurns(ctx context.Context, channel string) ([]InFlightTurn, error)
	InFlightTurn(ctx context.Context, msg InboundMessage) (InFlightTurn, bool, error)
	// ResumeTurn reads taskID on msg's thread and subscribes if it is still working,
	// yielding its remaining result. CompleteDelivery acknowledges rendering.
	ResumeTurn(ctx context.Context, msg InboundMessage, taskID string) (<-chan OutboundDelta, error)
	// CancelTurn cancels taskID, a turn on msg's thread that another process
	// streams, under msg's identity: that process sees the task end.
	CancelTurn(ctx context.Context, msg InboundMessage, taskID string) error
	// CompleteDelivery clears taskID's recovery record after the adapter has
	// delivered its result or persisted its pending prompt. This is local
	// delivery bookkeeping, not an A2A task-state transition.
	CompleteDelivery(ctx context.Context, msg InboundMessage, taskID string) error

	// SessionResumable reports whether msg's thread is bound to an
	// Session the controller still knows; checked is false when that
	// could not be told.
	SessionResumable(ctx context.Context, msg InboundMessage) (exists, checked bool)
	// ResetSession deletes the thread's Session, so the next message
	// starts a fresh one under a new request id; it reports whether one was
	// deleted.
	ResetSession(ctx context.Context, msg InboundMessage) (bool, error)

	// ThreadRecord and UpdateThreadRecord read and read-modify-write the
	// thread's row in the routing store.
	ThreadRecord(ctx context.Context, channel, channelID, threadID string) (store.Entry, bool, error)
	UpdateThreadRecord(ctx context.Context, channel, channelID, threadID string, mutate func(e *store.Entry, found bool) bool) error
	// ThreadState is one read that answers both questions the inactive-thread
	// gate asks of a row: what a live record holds, and — when the row is
	// still in the store but its conversation has ended (ThreadRecord reads
	// it as absent) — the lifetime it ended after. The one use of a closed
	// row: telling the author of a reply that the conversation is over.
	ThreadState(ctx context.Context, channel, channelID, threadID string) (ThreadState, error)
	// ThreadRecords lists channel's live thread rows, for the state an
	// adapter keeps in them to read back after a restart.
	ThreadRecords(ctx context.Context, channel string) ([]store.KeyEntry, error)
}

// InboundMessage is the normalised shape each adapter hands to the gateway.
type InboundMessage struct {
	// UpdateTaskRecord applies the channel's queued input transition in the
	// transaction that records the task. It may run again on a store conflict.
	// It must only mutate the entry and perform no I/O.
	UpdateTaskRecord func(*store.Entry) error `json:"-"`

	Channel   string
	ChannelID string
	ThreadID  string
	// MessageID is the platform-specific ID of the triggering message (the Slack
	// message ts). Used as the target for progress reactions. May be empty.
	MessageID   string
	Text        string
	Attachments []Attachment
	// Context, when non-empty, is shared material the channel gathered for
	// this turn alone — the Slack adapter renders the messages a thread
	// already held when a conversation opened inside it, or what was written
	// in a thread while it was muted. It reaches the agent as a labelled
	// leading part, so the model can tell what other people wrote from what
	// the user is asking. It is never thread state: only the turn that opens a
	// conversation, or the turn that ends a mute, carries it.
	Context string
	// Subject identifies the sender within the channel. Slack supplies its user
	// ID, then resolves it to an email for attribution when possible. The
	// authenticated identity comes from BearerToken's claims.
	Subject string
	// BearerToken is the person's token (the Slack user's Dex id_token),
	// forwarded on the A2A request so kagent sees the end-user identity. A turn
	// without one is refused.
	BearerToken string
	// Author, when non-empty, names the person who wrote this turn in a
	// conversation several people take part in, such as a Slack thread its
	// initiator granted others into. Surfaced to the agent as attribution.
	Author string
	// SenderID is the channel's own id of the person who sent the turn (the
	// raw Slack user id). The facade records it as the Session's
	// creator when the turn creates one under BearerToken.
	SenderID string
	// Collaborator marks a turn whose sender is not the creator of the
	// thread's Session. Its calls on the session carry the thread's
	// Session share next to BearerToken, so the turn runs as the sender
	// on a conversation that is not theirs.
	Collaborator bool
	// OwnerID is, on a collaborator turn, the channel's id of the person who
	// created the thread's Session (the initiator when none is
	// recorded), and OwnerToken their token, when it can be minted. The
	// session's lifecycle runs under OwnerToken (creating the session,
	// minting and revoking its share); the turn itself never does. Empty
	// elsewhere.
	OwnerID    string
	OwnerToken string
	// AgentRef is the target agent name: the agent the turn runs on.
	AgentRef string
	// Workspace is the workspace choice this turn makes for its thread's
	// Session. nil makes none: the thread's recorded choice stands. A choice
	// that differs from the recorded one starts a new Session.
	Workspace *store.WorkspaceChoice
	// WorkspaceGrant is the grant authorize_workspace answered the person for
	// Workspace, which the start of a Session in it takes. It never leaves the
	// process: a parked copy of the message drops it.
	WorkspaceGrant workspaces.Grant `json:"-"`
	// Opener is set by a channel adapter when this message starts its
	// thread's conversation (no agent recorded for the thread before it): the
	// session title keys on it.
	Opener bool
	// Title, when set, is this message as a one-line title, from an adapter
	// that renders one itself — Slack drops the mention and the command a user
	// typed to address the bot. It names the kagent conversation a turn
	// creates. Empty means "not supplied", and the title is derived from Text
	// instead: an adapter with nothing to name a conversation after leaves Text
	// with nothing in it either, so the two agree on saying nothing.
	Title string
	// TaskID, when set, continues an existing A2A task rather than starting a
	// new one. Populated by the Slack adapter when a pending input-required task
	// exists for the thread.
	TaskID string
	// Decision, when set, resumes a paused input-required task with a structured
	// HITL answer (approve/reject or ask_user answers) sent as an A2A DataPart.
	// When nil the Text is sent as a plain text part.
	Decision *HitlDecision
	// Resume is what the adapter needs to deliver this turn's result should the
	// gateway restart while the turn runs: channel-private keys (the Slack
	// channel and user, the message to react on) the facade stores next to the
	// thread's binding and hands back on InFlightTurn.
	Resume map[string]string
	// ReceivedAt is when the channel received the message (the events POST,
	// the Socket Mode frame, the HTTP request): the start of the turn's
	// timeline (TurnTimer). Zero means "when the turn began".
	ReceivedAt time.Time
}

// InFlightTurn records a turn whose channel delivery is unsettled. Its A2A
// task may be running, waiting for input, or terminal. Msg
// carries the thread's identity (Channel, ChannelID, ThreadID, AgentRef) and
// the Resume data the turn was dispatched with; Delivered is what the
// previous process had already rendered of the reply, for the adapter to
// continue from rather than repeat.
type InFlightTurn struct {
	Msg       InboundMessage
	TaskID    string
	Delivered store.Delivered
}

// DeltaKind classifies the content of an OutboundDelta. The zero value is
// DeltaText so existing callers that leave Kind unset are unaffected.
type DeltaKind int

const (
	DeltaText         DeltaKind = iota // regular assistant text
	DeltaPrompt                        // agent is waiting for user input (input-required / auth-required)
	DeltaToolActivity                  // agent invoked or received a tool result
	DeltaNarration                     // interim prose the agent wrote before firing its tool calls
)

// TurnUsage holds the token counts reported for a turn, in provider-neutral
// terms aligned with the OpenTelemetry GenAI semantic conventions
// (gen_ai.usage.input_tokens / gen_ai.usage.output_tokens). Each producer maps
// its own vocabulary in (kagent/genai candidatesTokenCount, OpenAI
// completion_tokens, ...). Any field the provider does not report stays zero.
type TurnUsage struct {
	InputTokens  int // gen_ai.usage.input_tokens
	OutputTokens int // gen_ai.usage.output_tokens
	TotalTokens  int // provider-reported total; no OTel semconv key (usually input+output)
}

// ToolActivityKind distinguishes a tool call from its result.
type ToolActivityKind int

const (
	ToolCall ToolActivityKind = iota
	ToolResult
)

// ToolActivity is the provider-neutral shape of a tool call or its result,
// surfaced on a DeltaToolActivity. Adapters render it without knowing the
// upstream (kagent/ADK) metadata layout; the translation lives in hitl_parse.go.
type ToolActivity struct {
	Name     string           // tool name
	Kind     ToolActivityKind // call or result
	CallID   string           // correlates a call with its response
	Args     map[string]any   // call arguments; nil for a result
	Response map[string]any   // result payload; nil for a call
	// AwaitsApproval marks a result that is not the tool's output: the runtime
	// answered the call with its request for the person's approval, and the
	// tool runs only once the approval prompt is decided.
	AwaitsApproval bool
}

// OutboundDelta is one chunk streamed from a session back through an
// adapter. Content may be empty on the terminal delta. Err, when non-nil,
// signals an upstream or gateway failure; the channel is closed after.
type OutboundDelta struct {
	Kind    DeltaKind
	Content string // assistant text, or the prompt body for DeltaPrompt
	Done    bool   // terminal: no more deltas follow
	Err     error  // upstream/gateway failure; channel is closed after
	// TaskID identifies the A2A task producing this delta. The adapter uses it
	// to scope delivery records and to resume a task paused for input.
	TaskID string
	// Prompt is populated on DeltaPrompt deltas when the input-required status
	// carried a structured adk_request_confirmation DataPart (tool approval or
	// ask_user). Nil for a plain-text prompt.
	Prompt *HitlPrompt
	// Usage is set on a usage-only delta, one for each LLM call whose artifact
	// carries usage; nil otherwise.
	Usage *TurnUsage
	// Tool is populated on DeltaToolActivity deltas with the tool call or result;
	// nil otherwise.
	Tool *ToolActivity
}

// isZero reports whether the delta carries no channel-visible payload. Used
// instead of `delta == OutboundDelta{}` because the struct embeds an error
// interface, and == panics when the concrete error type is not comparable.
func (d OutboundDelta) isZero() bool {
	return d.Kind == DeltaText && d.Content == "" && !d.Done && d.Err == nil &&
		d.TaskID == "" && d.Prompt == nil && d.Usage == nil && d.Tool == nil
}

// shows reports whether the delta puts something in front of the person.
func (d OutboundDelta) shows() bool {
	return d.Content != "" || d.Tool != nil || d.Prompt != nil || d.Kind == DeltaPrompt
}

// Attachment is an inbound file/image payload.
type Attachment struct {
	Filename    string
	ContentType string
	// SourceURL is where the raw bytes are fetched from when they are not
	// inlined at parse time (e.g. a Slack url_private needing the bot token).
	// A channel adapter downloads it and fills Bytes before the turn dispatches.
	SourceURL string
	// Size is the source's declared byte size, 0 when unknown. It bounds the
	// download as a memory guard; it is not a product limit.
	Size  int
	Bytes []byte
}
