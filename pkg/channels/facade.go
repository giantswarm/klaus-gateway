package channels

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/seal"
	"github.com/giantswarm/klaus-gateway/pkg/workspaces"
)

// AgentClient is the slice of pkg/a2a.Client the Facade needs to run a
// conversation on a kagent API v2 controller: the A2A v1 calls on a Session,
// the session lifecycle, and the Agent roster. Every call is addressed to the
// agent the context names (pkga2a.WithAgentRef): the A2A calls name it as
// their tenant.
type AgentClient interface {
	// Stream sends msg to the session and yields the task's events.
	Stream(ctx context.Context, sessionID string, msg *a2apkg.Message) iter.Seq2[a2apkg.Event, error]
	// Subscribe yields updates for a nonterminal task. Terminal tasks must be
	// read with GetTask instead.
	Subscribe(ctx context.Context, taskID a2apkg.TaskID) iter.Seq2[a2apkg.Event, error]
	// GetTask returns one task of the agent's session.
	GetTask(ctx context.Context, taskID a2apkg.TaskID) (*a2apkg.Task, error)
	// CancelTask requests cancellation and returns the task's updated state.
	CancelTask(ctx context.Context, taskID a2apkg.TaskID) (*a2apkg.Task, error)
	// ListTasks lists the agent's tasks the caller may read, filtered and
	// paged as req asks.
	ListTasks(ctx context.Context, req *a2apkg.ListTasksRequest) (*a2apkg.ListTasksResponse, error)
	// StartSession starts (idempotently per requestID) the session for a
	// conversation with agentRef, named name, through agent-manager's
	// start_session as the caller, and returns it once it is ready. An empty
	// name leaves the conversation unnamed; a non-zero grant starts it in
	// the workspace the grant admits the caller to.
	StartSession(ctx context.Context, agentRef, requestID, name string, grant workspaces.Grant) (pkga2a.Session, error)
	// GetSession returns a session; pkga2a.ErrSessionNotFound when gone.
	GetSession(ctx context.Context, id string) (pkga2a.Session, error)
	// RevertSession restores a session whose runtime crashed, which fails the
	// turn the crash interrupted; any other session stays unchanged.
	RevertSession(ctx context.Context, id string) error
	// DeleteSession removes a session; a missing one is not an error.
	DeleteSession(ctx context.Context, id string) error
	// CreateShare mints a read-write share of a session, which only its
	// creator may do, expiring ttl after its creation (0 never).
	CreateShare(ctx context.Context, sessionID string, ttl time.Duration) (pkga2a.Share, error)
	// RevokeShare revokes a share; a missing one is not an error.
	RevokeShare(ctx context.Context, shareID string) error
}

var _ Gateway = (*Facade)(nil)

// Facade wires the kagent client and the routing store together into the
// Gateway surface used by channel adapters.
type Facade struct {
	// Agent runs a channel turn on the thread's kagent Session.
	Agent AgentClient
	// Routes persists the thread -> Session binding across restarts.
	// Required when Agent is set.
	Routes store.Store
	// Durable reports whether Routes outlives the process. A turn a shutdown
	// cuts short is delivered afterwards only when its record survives; when it
	// cannot, channels tell the user where the result is instead of promising
	// to post it.
	Durable bool
	// ThreadTTL is the sliding lifetime of a thread's record and of its
	// Session binding: every turn refreshes it, and after it the
	// conversation has ended — routing, the binding and the grants read the
	// row as absent and the next mention starts the thread over. The row
	// itself stays for twice as long (storeTTL) so a reply in a thread that
	// ended can be told so; after that the store has forgotten the thread.
	// 0 never expires. main.go sets it from --thread-ttl.
	ThreadTTL time.Duration
	// Sealer encrypts the Session share a thread's collaborators run
	// their turns through before it is stored in the thread's row. Nil turns
	// shares off: a collaborator's turn then goes out under their own token
	// alone.
	Sealer *seal.Sealer

	// now is the clock the facade stamps rows with; nil means time.Now.
	now func() time.Time
}

// SetNowFunc is a test hook: the clock the facade stamps rows with, so a test
// that ages a store's rows moves the facade's clock along with the store's.
func (f *Facade) SetNowFunc(fn func() time.Time) { f.now = fn }

func (f *Facade) clock() time.Time {
	if f.now != nil {
		return f.now()
	}
	return time.Now()
}

// bindingResult is what clearGoneBinding found of a thread's binding to a
// Session.
type bindingResult int

const (
	// bindingUnverified: the controller could not be asked or did not answer,
	// or the caller cannot see the Session; the binding is left as it was.
	bindingUnverified bindingResult = iota
	// bindingConfirmed: the controller still has the bound Session, in any
	// state but DELETING.
	bindingConfirmed
	// bindingCleared: the controller no longer has the bound Session, and this
	// call cleared the binding.
	bindingCleared
	// bindingAbsent: the thread is no longer bound to the Session: another
	// call cleared the binding first, or bound the thread to another Session.
	bindingAbsent
)

func (r bindingResult) String() string {
	switch r {
	case bindingConfirmed:
		return "confirmed"
	case bindingCleared:
		return "cleared"
	case bindingAbsent:
		return "absent"
	default:
		return "unverified"
	}
}

// clearGoneBinding asks the controller for sessionID, the Session msg's
// thread was bound to when the turn was sent, and clears the binding when the
// controller no longer has it: the thread keeps its agent, its initiator and
// its grants, and its next start gets a fresh Session under a new request id
// (clearBinding). The clear is the row's compare-and-set, so of the callers
// that find the same Session gone, on any process sharing the store, one gets
// bindingCleared and the others bindingAbsent. A collaborator's turn that
// holds neither the Session creator's token nor a usable share cannot see the
// Session, so its binding stays unverified rather than cleared.
func (f *Facade) clearGoneBinding(ctx context.Context, msg InboundMessage, sessionID string) (result bindingResult) {
	defer func() {
		level := slog.LevelDebug
		if result == bindingCleared {
			level = slog.LevelInfo
		}
		slog.Log(ctx, level, "channels: thread's Session binding checked", "record", "binding_checked",
			"channel", msg.Channel, "channel_id", msg.ChannelID, "thread", msg.ThreadID, "subject", cmp.Or(msg.SenderEmail, msg.SenderID), "session", sessionID, "result", result)
	}()
	checkCtx, cancel := context.WithTimeout(withOwnerAuth(ctx, msg), sessionCheckTimeout)
	defer cancel()
	key := threadKey(msg.Channel, msg.ChannelID, msg.ThreadID)
	entry, ok, err := f.Routes.Get(checkCtx, key)
	if err != nil {
		return bindingUnverified
	}
	entry, ok = f.liveEntry(entry, ok)
	if !ok || entry.AgentInstanceID != sessionID {
		return bindingAbsent
	}
	checkCtx, ok = f.withSessionAuth(checkCtx, msg, entry)
	if !ok {
		return bindingUnverified
	}
	_, err = f.Agent.GetSession(checkCtx, sessionID)
	if err == nil {
		return bindingConfirmed
	}
	if !pkga2a.IsNotFound(err) {
		return bindingUnverified
	}
	cleared := bindingAbsent
	clearSession := clearBinding(key, sessionID)
	if err := f.Routes.Update(checkCtx, key, func(e *store.Entry, found bool) bool {
		cleared = bindingAbsent
		if found && e.AgentInstanceID == sessionID {
			cleared = bindingCleared
		}
		return clearSession(e, found)
	}); err != nil {
		return bindingUnverified
	}
	return cleared
}

// sessionCheckTimeout bounds the controller lookup of clearGoneBinding and
// ResetSession, which run on the turn's critical path.
const sessionCheckTimeout = 3 * time.Second

// ResetSession deletes the Session bound to msg's thread and clears the
// binding — the thread keeps its agent, its initiator and its grants — so the
// next turn starts a fresh session, under a new request id (clearBinding).
// Used when the conversation's history has become unusable (the model API
// rejects it on every turn). Returns false when no kagent client is configured
// or the thread has no binding, and ErrShareUnavailable on a collaborator's
// turn that holds neither the session creator's token nor a usable share.
func (f *Facade) ResetSession(ctx context.Context, msg InboundMessage) (bool, error) {
	if f == nil || f.Agent == nil || f.Routes == nil {
		return false, nil
	}
	ctx = withOwnerAuth(ctx, msg)
	ctx, cancel := context.WithTimeout(ctx, sessionCheckTimeout)
	defer cancel()
	key := threadKey(msg.Channel, msg.ChannelID, msg.ThreadID)
	entry, ok, err := f.Routes.Get(ctx, key)
	if err != nil {
		return false, err
	}
	if !ok || entry.AgentInstanceID == "" {
		return false, nil
	}
	// A read-write share may delete the session, which takes its shares with
	// it at the controller.
	ctx, ok = f.withSessionAuth(ctx, msg, entry)
	if !ok {
		return false, ErrShareUnavailable
	}
	if err := f.Agent.DeleteSession(ctx, entry.AgentInstanceID); err != nil {
		return false, err
	}
	if err := f.Routes.Update(ctx, key, clearBinding(key, entry.AgentInstanceID)); err != nil {
		return false, err
	}
	return true, nil
}

// SendCompletion streams a completion for msg: the turn runs on the
// Session msg's thread is bound to. A fresh turn that fails before it
// showed anything, on a failure a second attempt may get past
// (FailureClass.Retryable), is sent once more on the same session and the
// channel sees only the second attempt: the runtime sets up its tool set and
// its MCP sessions again for every run, and a new session would start the
// conversation over. A resume is sent once: the paused task it answers is
// gone once it failed.
//
// The caller must receive from the returned channel until it closes.
func (f *Facade) SendCompletion(ctx context.Context, msg InboundMessage) (<-chan OutboundDelta, error) {
	if f == nil || f.Agent == nil {
		return nil, errors.New("channels: no agent client configured")
	}
	deltas, err := f.sendViaA2A(ctx, msg)
	if msg.TaskID != "" {
		return deltas, err
	}
	if err != nil {
		if ctx.Err() != nil || !ClassifyFailure(err).Retryable() {
			return nil, err
		}
		noteRetry(ctx, msg, err)
		return f.sendViaA2A(ctx, msg)
	}
	return f.retryUnshown(ctx, msg, deltas), nil
}

// retryUnshown forwards a turn's deltas. When the task failed before any of it
// reached the channel — no text, narration, tool activity or prompt — on a
// retryable failure, the message is sent once more and that attempt's deltas
// are forwarded instead. Only a task the controller reports failed is sent
// again: it is over, where a stream that broke may leave a task running that
// a second message would run beside. Should the second send be refused, the
// first failure is what the turn reports: it names what broke.
func (f *Facade) retryUnshown(ctx context.Context, msg InboundMessage, deltas <-chan OutboundDelta) <-chan OutboundDelta {
	out := make(chan OutboundDelta, cap(deltas))
	go func() {
		defer close(out)
		retried, shown := false, false
		for d := range deltas {
			if !shown && !retried && ctx.Err() == nil && isTaskFailure(d.Err) && ClassifyFailure(d.Err).Retryable() {
				retried = true
				drainDeltas(deltas)
				if err := f.AcknowledgeDelivery(ctx, msg, d.TaskID); err != nil {
					f.emit(ctx, out, d)
					return
				}
				noteRetry(ctx, msg, d.Err)
				next, err := f.sendViaA2A(ctx, msg)
				if err == nil {
					f.forward(ctx, out, next)
					return
				}
				slog.Warn("channels: the turn's second attempt was refused", "channel", msg.Channel, "thread", msg.ThreadID, "error", err)
			}
			shown = shown || d.shows()
			if !f.emit(ctx, out, d) {
				drainDeltas(deltas)
				return
			}
		}
	}()
	return out
}

// forward copies deltas to out until deltas closes, draining the rest once
// out's reader is gone.
func (f *Facade) forward(ctx context.Context, out chan<- OutboundDelta, deltas <-chan OutboundDelta) {
	for d := range deltas {
		if !f.emit(ctx, out, d) {
			drainDeltas(deltas)
			return
		}
	}
}

// taskEnded is a task's terminal state other than completed, with the
// runtime's (or the controller's) account of it as the error text and the
// runtime's class of it (its status message's mdFailureReason), when it gave
// one.
type taskEnded struct {
	state         a2apkg.TaskState
	reason        string
	failureReason string
}

func (e *taskEnded) Error() string { return e.reason }

// FailureReason is the runtime's class of the failure (FailureReasoner).
func (e *taskEnded) FailureReason() string { return e.failureReason }

// isTaskFailure reports whether err is a task that ended failed.
func isTaskFailure(err error) bool {
	var ended *taskEnded
	return errors.As(err, &ended) && ended.state == a2apkg.TaskStateFailed
}

// drainDeltas receives from deltas until it closes, so its producer finishes.
func drainDeltas(deltas <-chan OutboundDelta) {
	for range deltas {
	}
}

// noteRetry records that the turn on ctx is sent a second time after err.
func noteRetry(ctx context.Context, msg InboundMessage, err error) {
	TurnTimerFromContext(ctx).Retry()
	slog.Warn("channels: turn failed before it showed anything, sending it once more", "record", RecordTurnRetry,
		"channel", msg.Channel, "channel_id", msg.ChannelID, "thread", msg.ThreadID, "agent", msg.AgentRef,
		"failure_class", ClassifyFailure(err), "error", err)
}

// noteStreamLost records that the turn on ctx picks its task up again after
// its stream broke, or the previous attempt failed, with err.
func noteStreamLost(ctx context.Context, key store.Key, taskID a2apkg.TaskID, err error) {
	TurnTimerFromContext(ctx).Retry()
	slog.Warn("channels: the turn's stream broke, picking its task up again", "record", RecordTurnRetry, "reason", "stream_lost",
		"channel", key.Channel, "channel_id", key.ChannelID, "thread", key.ThreadID, "agent", pkga2a.AgentRefFromContext(ctx),
		"task_id", string(taskID), "failure_class", ClassifyFailure(err), "error", err)
}

// clearBinding is the update of key's thread that drops its binding to
// sessionID, a Session the controller no longer has (deleted by a reset, or
// from another surface), and anything that only makes sense with it, keeping
// the rest of the thread's row. A row that binds no Session or another one
// since it was read is left as it is. The share goes with the session: it is
// gone at the controller once the session is. The request id the Session was started
// under goes too: the controller keeps a deleted Session's request id and
// refuses a start under it ("request_id belongs to a deleted Session"), so the
// row records it as spent (spendGeneration) and the thread's next start of
// that agent and workspace takes the next generation. The base and its
// generation are the row's own, read before the binding is cleared: an update
// that runs again on the row as stored (Valkey's compare-and-set) spends it
// once, and a row without that binding (a second reset) spends nothing.
func clearBinding(key store.Key, sessionID string) func(e *store.Entry, found bool) bool {
	return func(e *store.Entry, found bool) bool {
		if !found || sessionID == "" || e.AgentInstanceID != sessionID {
			return false
		}
		base := SynthesizeContextID(key.Channel, key.ChannelID, "", key.ThreadID, e.AgentRef, e.Workspace)
		spendGeneration(e, base, e.RequestGenerations[base])
		e.AgentInstanceID, e.TaskID, e.Recovery, e.Share, e.ShareRefusal, e.InstanceCreator, e.Workspace, e.WorkspaceReaders = "", "", nil, nil, nil, "", nil, nil
		return true
	}
}

// sessionFor returns the Session id msg's thread is bound to, creating
// the session on the thread's first turn, named after the message that opens
// it. A thread binds one agent; a turn that names another one rebinds it, and
// the task in flight on the old session goes with it — the conversation the
// rebind creates is named after the message that asked for it, that being its
// own first message. The session is started through agent-manager's
// start_session, as the person, keyed by the synthesized context id, so a
// retried first turn does not start a second session. The binding slides
// with the thread's lifetime: every turn refreshes it, the conversation ends
// after ThreadTTL of silence, and the next mention asks agent-manager for a
// session again — the idempotent start hands the same person the earlier one
// back while the controller still holds it. The thread's workspace choice is
// part of the binding: a turn that makes none keeps the recorded one, a turn
// whose choice differs from it starts a new session, and the choice enters
// the start's key only when it names a workspace. A start agent-manager
// answered with a Session of another Agent (pkga2a.ErrRequestSpent: one older
// than v4.2.0-rc.2 drops public) spent its key: the row records it, and the
// thread's next start of that agent and workspace takes a new one, which
// starts the agent once agent-manager takes the start. A Session deleted from
// under the binding spent its key the same way (clearBinding), so the next
// start gets a fresh Session. A start refused because its key belongs to a
// Session deleted where the thread kept no record
// (pkga2a.ErrRequestOfDeletedSession) spends it too, and is made once more
// under the next one. ctx carries the identity the
// session is started under: on a collaborator turn, its creator's. A share of
// a session the thread leaves, on a rebind or when the conversation ended,
// is revoked when ctx is that session's creator's.
func (f *Facade) sessionFor(ctx context.Context, msg InboundMessage) (string, error) {
	if f.Routes == nil {
		return "", errors.New("channels: no routing store for the session binding")
	}
	key := threadKey(msg.Channel, msg.ChannelID, msg.ThreadID)
	now := f.clock()
	entry, ok, err := f.Routes.Get(ctx, key)
	if err != nil {
		return "", fmt.Errorf("channels: read session binding: %w", err)
	}
	// The request generations outlive the conversation (reopen keeps them).
	generations := entry.RequestGenerations
	if f.threadClosed(entry, now) {
		// The conversation ended: the row is still there but its binding is
		// not the thread's any more, so this turn creates a fresh session.
		if entry.Share != nil {
			f.revokeLeftShare(ctx, msg, entry.Share, recordedCreator(entry))
		}
		entry, ok = store.Entry{}, false
	}
	workspace := msg.Workspace
	if workspace == nil && entry.AgentRef == msg.AgentRef {
		workspace = entry.Workspace
	}
	if ok && entry.AgentInstanceID != "" && entry.AgentRef == msg.AgentRef && workspace.Equal(entry.Workspace) {
		if err := f.Routes.Update(ctx, key, func(e *store.Entry, found bool) bool {
			if !found {
				return false
			}
			e.LastSeen = now
			// A row written before the thread lifetime existed carries no TTL;
			// it adopts the row lifetime on its next turn.
			if e.TTL <= 0 && f.ThreadTTL > 0 {
				e.TTL = f.storeTTL()
			}
			return true
		}); err != nil {
			return "", fmt.Errorf("channels: refresh session binding: %w", err)
		}
		return entry.AgentInstanceID, nil
	}
	// The empty user slot is load-bearing, and not a leftover of the field
	// InboundMessage no longer has: this hash is the start's idempotency key,
	// and it has been computed with an empty user slot on every release. Fill
	// it, or drop the parameter, and every hash changes — every live thread
	// then asks for a session the controller does not have and starts its
	// conversation over, empty.
	base := SynthesizeContextID(msg.Channel, msg.ChannelID, "", msg.ThreadID, msg.AgentRef, workspace)
	// A start an older agent-manager spent, a start refused for the request id
	// of a deleted Session (ErrRequestSpent), and a Session deleted from under
	// the binding (clearBinding), moved the thread's starts under base to a
	// later generation; every other start keys by base itself.
	generation := generations[base]
	requestID := generationRequestID(base, generation)
	// A Session keyed to a workspace starts in it or not at all: without the
	// grant it would run without one under the workspace's key.
	if workspace.Chosen() && msg.WorkspaceGrant.IsZero() {
		return "", fmt.Errorf("%w: %s", ErrNoWorkspaceGrant, workspace)
	}
	created := TurnTimerFromContext(ctx).Span(PhaseCreateSession)
	session, err := f.Agent.StartSession(ctx, msg.AgentRef, requestID, sessionName(msg), msg.WorkspaceGrant)
	if errors.Is(err, pkga2a.ErrRequestSpent) {
		f.spendRequest(ctx, key, base, generation, now)
		// A request id whose Session was deleted where the thread kept no
		// record (agent-manager after a start it refused, a gateway before
		// the record, a row the store dropped) is started once more under the
		// next generation, so the turn itself gets its Session. Once only: a
		// second refusal is spent too and returned. A Session of another
		// Agent is not started again: the agent-manager that answered with it
		// answers the next request id the same way.
		if errors.Is(err, pkga2a.ErrRequestOfDeletedSession) && ctx.Err() == nil {
			slog.Info("channels: the start's request id belongs to a deleted Session, starting under the next one",
				"channel", msg.Channel, "channel_id", msg.ChannelID, "thread", msg.ThreadID, "agent", msg.AgentRef, "generation", generation+1)
			generation++
			session, err = f.Agent.StartSession(ctx, msg.AgentRef, generationRequestID(base, generation), sessionName(msg), msg.WorkspaceGrant)
			if errors.Is(err, pkga2a.ErrRequestSpent) {
				f.spendRequest(ctx, key, base, generation, now)
			}
		}
	}
	created()
	if err != nil {
		return "", err
	}
	var left *store.Share
	var leftCreator string
	if err := f.Routes.Update(ctx, key, func(e *store.Entry, found bool) bool {
		// Only the side effect counts here — a closed row emptied, so this
		// turn writes a fresh binding rather than merging into the ended
		// conversation's. The reopened found state has no reader below.
		_ = f.reopen(e, found, now)
		if e.AgentInstanceID != "" && e.AgentInstanceID != session.ID {
			// A rebind: nothing of the previous session's turn is deliverable.
			e.TaskID, e.Recovery, e.DeliveryProgress = "", nil, store.DeliveryProgress{}
		}
		left, leftCreator = nil, ""
		if e.Share != nil && e.Share.InstanceID != session.ID {
			left, leftCreator, e.Share = e.Share, recordedCreator(*e), nil
		}
		if e.ShareRefusal != nil && e.ShareRefusal.InstanceID != session.ID {
			e.ShareRefusal = nil
		}
		if e.AgentInstanceID != session.ID {
			e.InstanceCreator = creatorID(msg)
		}
		if !e.Workspace.Equal(workspace) {
			e.WorkspaceReaders = nil
		}
		e.AgentRef, e.AgentInstanceID, e.Workspace, e.LastSeen = msg.AgentRef, session.ID, workspace, now
		if e.CreatedAt.IsZero() {
			e.CreatedAt = now
		}
		if e.TTL <= 0 {
			e.TTL = f.storeTTL()
		}
		return true
	}); err != nil {
		return "", fmt.Errorf("channels: store session binding: %w", err)
	}
	if left != nil {
		f.revokeLeftShare(ctx, msg, left, leftCreator)
	}
	slog.Info("channels: thread bound to session", "record", "session_bound",
		"channel", msg.Channel, "channel_id", msg.ChannelID, "thread", msg.ThreadID, "agent", msg.AgentRef, "workspace", workspace.String(), "session", session.ID)
	return session.ID, nil
}

// spendRequest records on key's thread that the start of generation under
// base spent its request id: agent-manager answered it with a Session of
// another Agent, and the controller keeps the request id for that Session, or
// refused it because it belongs to a deleted Session. The
// thread's next start under base then takes the generation after it; a
// later generation already recorded (a concurrent refusal, a store that ran
// the update twice) stays. The write is detached from the turn's
// cancellation, and a failed one is logged: the turn's refusal is returned
// either way, and the thread's next start then meets the controller's refusal
// of the spent request id.
func (f *Facade) spendRequest(ctx context.Context, key store.Key, base string, generation int, now time.Time) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bindingWriteTimeout)
	defer cancel()
	err := f.Routes.Update(wctx, key, func(e *store.Entry, found bool) bool {
		// A closed row is emptied first, its request generations kept: the
		// conversation starts over.
		_ = f.reopen(e, found, now)
		if !spendGeneration(e, base, generation) {
			return false
		}
		e.LastSeen = now
		if e.CreatedAt.IsZero() {
			e.CreatedAt = now
		}
		if e.TTL <= 0 {
			e.TTL = f.storeTTL()
		}
		return true
	})
	if err != nil {
		slog.Warn("channels: record the spent request id of a refused Session start failed",
			"channel", key.Channel, "thread", key.ThreadID, "generation", generation, "error", err)
	}
}

// spendGeneration records on e that the start of generation under base spent
// its request id, so the thread's next start under base takes the generation
// after it. A later generation already recorded stays. It reports whether e
// changed.
func spendGeneration(e *store.Entry, base string, generation int) bool {
	if e.RequestGenerations[base] > generation {
		return false
	}
	// A copy: the memory store hands out its stored map with the row.
	generations := maps.Clone(e.RequestGenerations)
	if generations == nil {
		generations = map[string]int{}
	}
	generations[base] = generation + 1
	e.RequestGenerations = generations
	return true
}

// cancelTimeout bounds the server-side cancel of a task whose channel turn
// was stopped.
const cancelTimeout = 10 * time.Second

// bindingWriteTimeout bounds the routing-store writes that track a thread's
// in-flight task. They run detached from the turn's cancellation, so a stopped
// turn still clears its record.
const bindingWriteTimeout = 5 * time.Second

// sendViaA2A runs the turn on the thread's Session and maps the task's
// events to OutboundDeltas. The controller's refusal of a turn (an unknown or
// unavailable agent, a session still working on a previous message, a
// resume that names no paused prompt) is returned synchronously so channels
// can render it; the stream's own failures arrive as error deltas.
//
// The controller answers a new task's send into a conversation it no longer
// has with TaskNotFound, which also covers a Session the caller cannot see and
// a missing Agent. GetSession tells them apart: when the Session is gone, the
// binding is cleared (clearGoneBinding) and the message is sent once more, on a
// fresh Session. The turn whose write cleared the binding runs
// msg.OnSessionGone first; a turn that finds the thread bound elsewhere
// already goes on that binding without it.
func (f *Facade) sendViaA2A(ctx context.Context, msg InboundMessage) (<-chan OutboundDelta, error) {
	sessionID, deltas, err := f.sendOnSession(ctx, msg)
	if msg.TaskID != "" || sessionID == "" || !errors.Is(err, a2apkg.ErrTaskNotFound) || ctx.Err() != nil {
		return deltas, err
	}
	switch f.clearGoneBinding(ctx, msg, sessionID) {
	case bindingCleared:
		if msg.OnSessionGone != nil {
			msg.OnSessionGone()
		}
	case bindingAbsent:
	default:
		return nil, err
	}
	_, deltas, err = f.sendOnSession(ctx, msg)
	return deltas, err
}

// sendOnSession is one send of sendViaA2A on the Session the thread is bound
// to, started when it has none. It returns that Session's id once the send
// reached it, "" when the turn ended before.
func (f *Facade) sendOnSession(ctx context.Context, msg InboundMessage) (string, <-chan OutboundDelta, error) {
	ctx = withCallerAuth(ctx, msg)

	sessionID, err := f.sessionFor(withOwnerAuth(ctx, msg), msg)
	if err != nil {
		return "", nil, err
	}
	ctx, err = f.withShare(ctx, msg, sessionID)
	if err != nil {
		return "", nil, err
	}
	message, err := f.outboundMessage(ctx, msg)
	if err != nil {
		return "", nil, err
	}
	// The task id is learned from the first event, also on a HITL resume: the
	// paused task's record was dropped with the prompt, so the resumed segment
	// is recorded afresh.
	deltas, err := f.streamTask(ctx, threadKey(msg.Channel, msg.ChannelID, msg.ThreadID), sessionID, "", msg.Recovery, msg.UpdateTaskRecord, f.Agent.Stream(ctx, sessionID, message))
	return sessionID, deltas, err
}

// RecoversDeliveryAfterRestart reports whether delivery can survive process exit.
func (f *Facade) RecoversDeliveryAfterRestart() bool {
	return f != nil && f.Agent != nil && f.Routes != nil && f.Durable
}

// TurnDeliveryRecords lists channel's unsettled deliveries: every live thread
// whose row still records a task, regardless of the task's state at the controller.
func (f *Facade) TurnDeliveryRecords(ctx context.Context, channel string) ([]TurnDeliveryRecord, error) {
	if f == nil || f.Agent == nil || f.Routes == nil {
		return nil, nil
	}
	entries, err := f.Routes.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("channels: list turn delivery records: %w", err)
	}
	now := f.clock()
	var turns []TurnDeliveryRecord
	for _, ke := range entries {
		if ke.Key.Channel != channel || ke.Entry.TaskID == "" || ke.Entry.AgentInstanceID == "" {
			continue
		}
		// A row whose conversation has ended is absent for the binding too:
		// its task is nobody's turn any more.
		if f.threadClosed(ke.Entry, now) {
			continue
		}
		turns = append(turns, turnDeliveryRecord(ke.Key, ke.Entry))
	}
	return turns, nil
}

// TurnDeliveryRecord returns the thread's unacknowledged delivery, if any.
func (f *Facade) TurnDeliveryRecord(ctx context.Context, msg InboundMessage) (TurnDeliveryRecord, bool, error) {
	if f == nil || f.Agent == nil || f.Routes == nil {
		return TurnDeliveryRecord{}, false, nil
	}
	key := threadKey(msg.Channel, msg.ChannelID, msg.ThreadID)
	entry, ok, err := f.Routes.Get(ctx, key)
	if err != nil {
		return TurnDeliveryRecord{}, false, fmt.Errorf("channels: read turn delivery record: %w", err)
	}
	entry, ok = f.liveEntry(entry, ok)
	if !ok || entry.TaskID == "" || entry.AgentInstanceID == "" {
		return TurnDeliveryRecord{}, false, nil
	}
	return turnDeliveryRecord(key, entry), true, nil
}

func turnDeliveryRecord(key store.Key, entry store.Entry) TurnDeliveryRecord {
	return TurnDeliveryRecord{
		Msg:              InboundMessage{Channel: key.Channel, ChannelID: key.ChannelID, ThreadID: key.ThreadID, AgentRef: entry.AgentRef, Recovery: entry.Recovery},
		TaskID:           entry.TaskID,
		DeliveryProgress: entry.DeliveryProgress,
	}
}

// RecoverTurnDelivery reconstructs output from GetTask and, while work continues,
// SubscribeToTask. NotFound retires the record; other failures keep it pending.
func (f *Facade) RecoverTurnDelivery(ctx context.Context, msg InboundMessage, taskID string) (<-chan OutboundDelta, error) {
	ctx, key, sessionID, err := f.taskCaller(ctx, msg, taskID)
	if err != nil {
		return nil, err
	}
	id := a2apkg.TaskID(taskID)
	events := func(yield func(a2apkg.Event, error) bool) {
		event, next, stop, err := f.pickUpOnce(ctx, id)
		if err != nil {
			yield(nil, err)
			return
		}
		defer stop()
		if !yield(event, nil) {
			return
		}
		for {
			event, err, more := next()
			if !more || !yield(event, err) {
				return
			}
		}
	}
	out, err := f.streamTask(ctx, key, sessionID, id, nil, nil, events)
	if err != nil {
		if errors.Is(err, a2apkg.ErrTaskNotFound) || pkga2a.IsNotFound(err) {
			f.forgetTask(ctx, key, id)
		}
		return nil, err
	}
	return out, nil
}

// CancelTurn cancels taskID on msg's thread with A2A CancelTask under msg's
// identity. The record of the turn stays: the process that streams it sees
// the task end and clears it, as on a stop of its own.
func (f *Facade) CancelTurn(ctx context.Context, msg InboundMessage, taskID string) error {
	ctx, _, _, err := f.taskCaller(ctx, msg, taskID)
	if err != nil {
		return err
	}
	cctx, cancel := context.WithTimeout(ctx, cancelTimeout)
	defer cancel()
	task, err := f.Agent.CancelTask(cctx, a2apkg.TaskID(taskID))
	if err != nil {
		return fmt.Errorf("channels: cancel task %s: %w", taskID, err)
	}
	if task == nil || task.Status.State != a2apkg.TaskStateCanceled {
		return fmt.Errorf("channels: cancellation of task %s was not confirmed", taskID)
	}
	return nil
}

// AcknowledgeDelivery clears only the matching task's settled delivery record.
func (f *Facade) AcknowledgeDelivery(ctx context.Context, msg InboundMessage, taskID string) error {
	if f == nil || f.Routes == nil || taskID == "" {
		return nil
	}
	writeContext, cancel := context.WithTimeout(context.WithoutCancel(ctx), bindingWriteTimeout)
	defer cancel()
	return f.Routes.Update(writeContext, threadKey(msg.Channel, msg.ChannelID, msg.ThreadID), func(entry *store.Entry, found bool) bool {
		if !found || entry.TaskID != taskID || PreserveDeliveryRecord(ctx) {
			return false
		}
		entry.TaskID, entry.Recovery, entry.DeliveryProgress = "", nil, store.DeliveryProgress{}
		return true
	})
}

// taskCaller is ctx carrying msg's identity for a call on taskID, a task of
// msg's thread's Session: the caller's token, and the thread's share when
// the caller is a collaborator. A2A task calls are authorized per call, and
// kagent answers one only for the Session's creator or a holder of its share.
func (f *Facade) taskCaller(ctx context.Context, msg InboundMessage, taskID string) (context.Context, store.Key, string, error) {
	if f == nil || f.Agent == nil || f.Routes == nil {
		return nil, store.Key{}, "", errors.New("channels: no agent client configured")
	}
	ctx = withCallerAuth(ctx, msg)
	key := threadKey(msg.Channel, msg.ChannelID, msg.ThreadID)
	entry, ok, err := f.Routes.Get(ctx, key)
	if err != nil {
		return nil, store.Key{}, "", fmt.Errorf("channels: read session binding: %w", err)
	}
	if !ok || entry.AgentInstanceID == "" {
		return nil, store.Key{}, "", fmt.Errorf("channels: thread %s has no session for task %s", msg.ThreadID, taskID)
	}
	if entry.TaskID != taskID {
		return nil, store.Key{}, "", fmt.Errorf("channels: thread no longer records task %s", taskID)
	}
	ctx, err = f.withShare(ctx, msg, entry.AgentInstanceID)
	if err != nil {
		return nil, store.Key{}, "", err
	}
	return ctx, key, entry.AgentInstanceID, nil
}

// streamTask returns initial subscription errors synchronously, then emits deltas.
// Joined streams do not replay prior text, so recovery reads the complete result
// at completion. Queuing that result does not acknowledge channel delivery.
func (f *Facade) streamTask(ctx context.Context, key store.Key, sessionID string, known a2apkg.TaskID, recoveryData map[string]string, updateTaskRecord func(*store.Entry) error, events iter.Seq2[a2apkg.Event, error]) (<-chan OutboundDelta, error) {
	next, stop := iter.Pull2(events)
	first, err, ok := next()
	if err != nil {
		stop()
		return nil, err
	}
	if !ok {
		stop()
		return nil, errors.New("a2a: stream ended without events")
	}
	timer := TurnTimerFromContext(ctx)
	timer.SetTaskID(string(known))
	timer.Mark(PhaseFirstEvent)

	out := make(chan OutboundDelta, 16)
	go func() {
		defer close(out)
		defer func() { stop() }()
		defer timer.Mark(PhaseStreamEnd)
		taskID := known
		recorded := known != ""
		mapper := newEventMapper()
		mapper.joined = known != ""
		// Waiting and terminal task states both stop active work. Emitting a
		// result only queues it for the adapter; AcknowledgeDelivery acknowledges
		// its rendering or persisted pending prompt.
		taskWaitingOrFinished, resultEmitted := false, false
		// retry spaces the attempts to pick the task up again and to read its
		// answer back, across the turn.
		var retry backoff
		event, streamErr, more := first, error(nil), true
		for {
			if (streamErr != nil || !more) && taskID != "" && ctx.Err() == nil {
				cause := streamErr
				if cause == nil {
					cause = errStreamEnded
				}
				if ev, n, s, picked := f.pickUp(ctx, key, sessionID, taskID, cause, &retry); picked {
					stop()
					next, stop = n, s
					event, streamErr, more = ev, nil, true
					mapper.joined = true
				}
			}
			if streamErr != nil {
				resultEmitted = f.emit(ctx, out, OutboundDelta{TaskID: string(taskID), Err: streamErr})
				break
			}
			if !more {
				break
			}
			if info, ok := event.(a2apkg.TaskInfoProvider); ok && info.TaskInfo().TaskID != "" {
				taskID = info.TaskInfo().TaskID
			}
			if !recorded && taskID != "" {
				if !f.rememberTask(ctx, key, taskID, recoveryData, updateTaskRecord) {
					switch event := event.(type) {
					case *a2apkg.Task:
						taskWaitingOrFinished = terminalOrInterrupted(event.Status.State)
					case *a2apkg.TaskStatusUpdateEvent:
						taskWaitingOrFinished = terminalOrInterrupted(event.Status.State)
					}
					break
				}
				recorded = true
				timer.SetTaskID(string(taskID))
			}
			if slog.Default().Enabled(ctx, slog.LevelDebug) {
				slog.DebugContext(ctx, "channels: a2a event", "record", RecordA2AEvent,
					"event", fmt.Sprintf("%T", event), "task_id", string(taskID), "metadata_keys", eventMetadataKeys(event))
			}
			_, whole := event.(*a2apkg.Task) // a quiesced task arriving whole already carries its full answer
			for _, delta := range mapper.deltas(event) {
				if delta.isZero() {
					continue
				}
				delta.TaskID = string(taskID)
				if mapper.joined && !whole && delta.Kind == DeltaText && delta.Content != "" {
					continue // the tail that streams is not the answer; it is read back at completion
				}
				if delta.Err != nil || delta.Done || delta.Kind == DeltaPrompt {
					taskWaitingOrFinished = true
					timer.Mark(PhaseTaskDone)
				}
				if mapper.joined && !whole && delta.Done {
					listening, err := f.emitFinal(ctx, out, mapper, sessionID, taskID, &retry)
					if !listening {
						break
					}
					if err != nil {
						// The answer could not be read back: the turn ends with that
						// failure rather than as a reply that lacks its end.
						delta = OutboundDelta{TaskID: string(taskID), Err: err}
					}
				}
				if !f.emit(ctx, out, delta) {
					break
				}
				if taskWaitingOrFinished {
					resultEmitted = true
					break
				}
			}
			if taskWaitingOrFinished || ctx.Err() != nil {
				break
			}
			event, streamErr, more = next()
		}
		if PreserveDeliveryRecord(ctx) {
			recordName := "task_delivery_preserved"
			if taskID != "" && !taskWaitingOrFinished {
				recordName = "task_left_running"
			}
			slog.Info("a2a: task record preserved for delivery recovery", "record", recordName,
				"session", sessionID, "task", taskID, "channel", key.Channel, "thread", key.ThreadID, "cause", context.Cause(ctx))
			return
		}
		if ctx.Err() != nil {
			// Explicit cancellation stops running tasks; terminal delivery is
			// acknowledged by the adapter after rendering.
			if taskID != "" && !taskWaitingOrFinished {
				f.forgetTask(ctx, key, taskID)
				f.cancelTask(ctx, sessionID, taskID)
				return
			}
			return
		}
		if !resultEmitted {
			f.emit(ctx, out, OutboundDelta{TaskID: string(taskID), Err: errStreamEnded})
		}
	}()
	return out, nil
}

// errStreamEnded is a task's stream that closed before the task came to rest.
var errStreamEnded = errors.New("a2a: stream ended without terminal status")

// Picking a task up again after its stream broke, and reading its answer
// back: the turn's first attempt runs at once, every later one waits
// streamRecoverDelay, doubling up to streamRecoverMax, for as long as the turn
// may run. These are the bounds of the recovery after a restart
// (pkg/channels/slack).
const (
	streamRecoverDelay = 10 * time.Second
	streamRecoverMax   = 2 * time.Minute
)

// taskReadTimeout bounds one read of a task while its turn picks it up again
// or reads its answer back: the connection to the controller has no
// keepalive, so a read nobody answers would hold the turn until its deadline.
const taskReadTimeout = 10 * time.Second

// backoff spaces a turn's attempts to pick its task up again and to read its
// answer back.
type backoff struct {
	started bool
	delay   time.Duration
}

// wait blocks before an attempt, the turn's first not at all; it reports
// false when ctx ends meanwhile.
func (b *backoff) wait(ctx context.Context) bool {
	switch {
	case !b.started:
		b.started = true
		return true
	case b.delay == 0:
		b.delay = streamRecoverDelay
	default:
		b.delay = min(2*b.delay, streamRecoverMax)
	}
	t := time.NewTimer(b.delay)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-t.C:
		return true
	}
}

// lastingReadFailure reports whether a read of a task failed in a way a later
// attempt by the same caller does not get past: the controller no longer has
// the task, it refuses the caller's token or access, or the task is larger
// than a gRPC message may be.
func lastingReadFailure(err error) bool {
	return errors.Is(err, a2apkg.ErrTaskNotFound) || pkga2a.IsNotFound(err) ||
		errors.Is(err, a2apkg.ErrUnauthenticated) || errors.Is(err, a2apkg.ErrUnauthorized) ||
		errors.Is(err, pkga2a.ErrTaskTooLarge)
}

// terminalOrInterrupted reports whether a task in state is not working: in an
// A2A terminal state, or in an interrupted one (input-required,
// auth-required), paused on a prompt.
func terminalOrInterrupted(state a2apkg.TaskState) bool {
	return state.Terminal() || state == a2apkg.TaskStateInputRequired || state == a2apkg.TaskStateAuthRequired
}

// readTask reads taskID, bounded by taskReadTimeout.
func (f *Facade) readTask(ctx context.Context, taskID a2apkg.TaskID) (*a2apkg.Task, error) {
	rctx, cancel := context.WithTimeout(ctx, taskReadTimeout)
	defer cancel()
	return f.Agent.GetTask(rctx, taskID)
}

// sessionRevertTimeout bounds one revert of a crashed Session.
const sessionRevertTimeout = 30 * time.Second

// revertCrashed has the controller restore sessionID's runtime if it crashed,
// so the read that follows finds taskID failed. A refusal, as for a
// collaborator whose share may not update the Session, leaves the task as it is.
func (f *Facade) revertCrashed(ctx context.Context, sessionID string, taskID a2apkg.TaskID) {
	ctx, cancel := context.WithTimeout(ctx, sessionRevertTimeout)
	defer cancel()
	if err := f.Agent.RevertSession(ctx, sessionID); err != nil {
		slog.Warn("channels: the Session of the turn's broken stream could not be reverted",
			"session", sessionID, "task_id", string(taskID), "error", err)
	}
}

// pickUp picks taskID up again after the turn's stream broke with cause, as
// the identity on ctx: the one the turn ran with, a collaborator through the
// thread's share. Every attempt is a retry of the turn; a failed one is tried
// again after retry's wait, until it fails in a lasting way or ctx ends
// (false). It returns the first event and the pull functions of the rest.
//
// A task whose runtime crashed stays open at the controller until its Session
// is reverted, and the thread's next message waits for this turn, so every
// attempt after the first asks for that (revertCrashed).
func (f *Facade) pickUp(ctx context.Context, key store.Key, sessionID string, taskID a2apkg.TaskID, cause error, retry *backoff) (a2apkg.Event, func() (a2apkg.Event, error, bool), func(), bool) {
	for retry.wait(ctx) {
		noteStreamLost(ctx, key, taskID, cause)
		if retry.delay > 0 {
			f.revertCrashed(ctx, sessionID, taskID)
		}
		event, next, stop, err := f.pickUpOnce(ctx, taskID)
		if err == nil {
			return event, next, stop, true
		}
		if ctx.Err() != nil {
			break
		}
		if lastingReadFailure(err) {
			slog.Warn("channels: the task of the turn's broken stream cannot be picked up again",
				"channel", key.Channel, "thread", key.ThreadID, "task_id", string(taskID), "error", err)
			break
		}
		cause = err
	}
	return nil, nil, nil, false
}

// pickUpOnce reads taskID. A task that came to rest meanwhile (completed,
// paused on a prompt, failed, canceled) is the only event of what follows,
// whole; one still working is resubscribed to. a2a-go refuses a subscription
// to a task in a terminal state with ErrUnsupportedOperation, so a task that
// came to rest between the read and the subscription is read once more.
func (f *Facade) pickUpOnce(ctx context.Context, taskID a2apkg.TaskID) (a2apkg.Event, func() (a2apkg.Event, error, bool), func(), error) {
	task, err := f.readTask(ctx, taskID)
	if err != nil {
		return nil, nil, nil, err
	}
	if !terminalOrInterrupted(task.Status.State) {
		next, stop := iter.Pull2(f.Agent.Subscribe(ctx, taskID))
		event, err, ok := next()
		if err == nil && ok {
			return event, next, stop, nil
		}
		stop()
		if err == nil {
			return nil, nil, nil, errStreamEnded
		}
		if !errors.Is(err, a2apkg.ErrUnsupportedOperation) {
			return nil, nil, nil, err
		}
		subscribeErr := err
		if task, err = f.readTask(ctx, taskID); err != nil {
			return nil, nil, nil, err
		}
		if !terminalOrInterrupted(task.Status.State) {
			return nil, nil, nil, subscribeErr
		}
	}
	return task, func() (a2apkg.Event, error, bool) { return nil, nil, false }, func() {}, nil
}

// emitFinal reads a completed task back from the controller and delivers what
// the channel has not received of its answer, for a turn that joined the
// task's stream midway and so did not trust its streamed text to be whole, and
// the usage of the calls the stream did not deliver. The answer is rendered
// against the text mapper delivered before the join, byte for byte as a
// listener that heard the whole stream would have received it. After a
// restart nothing was delivered, so it is the whole answer, and the channel
// cuts off the part the previous process had posted. A read that fails is
// tried again after retry's wait. It reports whether the channel still
// listens, and, when the answer cannot be read back, the read's failure, which
// the turn ends with instead of its completion.
func (f *Facade) emitFinal(ctx context.Context, out chan<- OutboundDelta, mapper *eventMapper, sessionID string, taskID a2apkg.TaskID, retry *backoff) (bool, error) {
	for {
		task, err := f.readTask(context.WithoutCancel(ctx), taskID)
		if err != nil {
			slog.Warn("a2a: read the completed task's answer failed", "session", sessionID, "task", taskID, "error", err)
			if lastingReadFailure(err) {
				return true, err
			}
			if !retry.wait(ctx) {
				return false, nil
			}
			continue
		}
		var text strings.Builder
		for _, delta := range mapper.taskResultDeltas(task) {
			text.WriteString(delta.Content)
		}
		if text.Len() > 0 && !f.emit(ctx, out, OutboundDelta{TaskID: string(taskID), Content: text.String()}) {
			return false, nil
		}
		for _, delta := range mapper.usageDeltas(task.Metadata) {
			delta.TaskID = string(taskID)
			if !f.emit(ctx, out, delta) {
				return false, nil
			}
		}
		return true, nil
	}
}

// rememberTask registers only into an empty slot or the same task's record.
func (f *Facade) rememberTask(ctx context.Context, key store.Key, taskID a2apkg.TaskID, recoveryData map[string]string, updateTaskRecord func(*store.Entry) error) bool {
	var retry backoff
	for {
		var mutationErr error
		var superseded bool
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bindingWriteTimeout)
		err := f.Routes.Update(wctx, key, func(entry *store.Entry, found bool) bool {
			mutationErr = nil
			superseded = false
			if !found {
				mutationErr = errors.New("channels: task thread record missing")
				return false
			}
			if errors.Is(context.Cause(ctx), ErrTurnLockLost) || (entry.TaskID != "" && entry.TaskID != string(taskID)) {
				superseded = true
				return false
			}
			if updateTaskRecord != nil {
				if mutationErr = updateTaskRecord(entry); mutationErr != nil {
					return false
				}
			}
			if entry.TaskID == "" {
				entry.DeliveryProgress = store.DeliveryProgress{}
			}
			entry.TaskID, entry.Recovery = string(taskID), recoveryData
			return true
		})
		cancel()
		if superseded {
			return false
		}
		if err == nil {
			err = mutationErr
		}
		if err == nil {
			return true
		}
		slog.Warn("channels: record accepted task failed", "thread", key.ThreadID, "task", taskID, "error", err)
		if ctx.Err() != nil || !retry.wait(ctx) {
			return false
		}
	}
}

// forgetTask clears the thread's in-flight task record, and with it what the
// channel delivered of the turn, while the record is still taskID's: a
// process that lost the thread does not clear the turn another one took up
// since.
func (f *Facade) forgetTask(ctx context.Context, key store.Key, taskID a2apkg.TaskID) {
	f.updateBinding(ctx, key, func(e *store.Entry) bool {
		if e.TaskID != string(taskID) {
			return false
		}
		e.TaskID, e.Recovery, e.DeliveryProgress = "", nil, store.DeliveryProgress{}
		return true
	})
}

// updateBinding applies mutate to the thread's row when it exists and writes it
// back when mutate reports a change. It goes through the store's per-key
// update, so a grant or a binding written during the turn is not lost. Best
// effort and detached from the turn's cancellation: the row itself is never at
// stake here, only the bookkeeping of its in-flight task.
func (f *Facade) updateBinding(ctx context.Context, key store.Key, mutate func(*store.Entry) bool) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), bindingWriteTimeout)
	defer cancel()
	if err := f.Routes.Update(wctx, key, func(e *store.Entry, found bool) bool {
		if !found {
			return false
		}
		return mutate(e)
	}); err != nil {
		slog.Warn("channels: write in-flight task record failed", "thread", key.ThreadID, "error", err)
	}
}

// emit delivers delta unless ctx is done; it reports whether the delta was
// delivered.
func (f *Facade) emit(ctx context.Context, out chan<- OutboundDelta, delta OutboundDelta) bool {
	select {
	case <-ctx.Done():
		return false
	case out <- delta:
		return true
	}
}

// cancelTask cancels the task server-side after the channel stopped the turn,
// so the agent stops working instead of running on unobserved. The cancel
// keeps the turn's identity but not its cancellation.
func (f *Facade) cancelTask(ctx context.Context, sessionID string, taskID a2apkg.TaskID) {
	cctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), cancelTimeout)
	defer cancel()
	if _, err := f.Agent.CancelTask(cctx, taskID); err != nil {
		slog.Warn("a2a: cancel task after stopped turn failed", "session", sessionID, "task", taskID, "error", err)
	}
}

// outboundMessage builds the A2A message of a turn. A fresh turn carries no
// task id (the controller assigns one); the context id is the session's, set
// by the client. A HITL decision resumes the paused task: the message carries
// that task's id, and the typed response, built against the request the task
// is paused on, rides as the HITL extension payload.
func (f *Facade) outboundMessage(ctx context.Context, msg InboundMessage) (*a2apkg.Message, error) {
	message := a2apkg.NewMessage(a2apkg.MessageRoleUser, buildInboundParts(msg)...)
	if msg.TaskID == "" {
		return message, nil
	}
	message.TaskID = a2apkg.TaskID(msg.TaskID)
	if msg.Decision == nil {
		return message, nil
	}
	task, err := f.Agent.GetTask(ctx, message.TaskID)
	if err != nil {
		return nil, fmt.Errorf("a2a: load the paused task %s: %w", msg.TaskID, err)
	}
	if task.Status.State != a2apkg.TaskStateInputRequired && task.Status.State != a2apkg.TaskStateAuthRequired {
		return nil, fmt.Errorf("%w: task %s is %s", ErrNoPendingPrompt, msg.TaskID, task.Status.State)
	}
	request, err := pkga2a.ParseHITLRequest(task.Status.Message)
	if err != nil {
		return nil, fmt.Errorf("a2a: read the paused task's prompt: %w", err)
	}
	if request == nil {
		return nil, fmt.Errorf("%w: task %s carries no HITL request", ErrNoPendingPrompt, msg.TaskID)
	}
	if want := msg.Decision.RequestID; want != "" && want != request.ID() {
		return nil, fmt.Errorf("%w: task %s waits on request %q, not %q", ErrNoPendingPrompt, msg.TaskID, request.ID(), want)
	}
	if err := pkga2a.AttachHITL(message, hitlResponse(request, msg.Decision)); err != nil {
		return nil, err
	}
	return message, nil
}

// ErrNoPendingPrompt is returned when a HITL decision arrives for a task that
// is not paused on a prompt any more.
var ErrNoPendingPrompt = errors.New("a2a: the task is not waiting for a decision")

// withCallerAuth seeds ctx with the target agent ref and the caller's forwarded
// bearer token for the A2A client. A turn without the token is refused by the
// client (a Slack turn without a forwarded token never runs).
func withCallerAuth(ctx context.Context, msg InboundMessage) context.Context {
	ctx = pkga2a.WithAgentRef(ctx, msg.AgentRef)
	return pkga2a.WithForwardedToken(ctx, msg.BearerToken)
}

// eventMapper converts a task's A2A streaming events to OutboundDeltas. It
// keeps the per-stream state the conversion needs: the text each artifact has
// delivered so far, so an artifact update renders as what it adds, and the
// task's usage total last seen, so a later total delivers only what it adds.
type eventMapper struct {
	artifacts artifactText
	// usage is the task-lifetime usage the stream last saw; nil before the
	// first.
	usage *TokenUsage
	// joined marks a stream joined midway (a resubscription). Its artifact text
	// is a tail with a gap in front, so it is neither rendered nor tracked: the
	// tracker keeps what the channel received, which the answer read back at
	// completion continues.
	joined bool
}

func newEventMapper() *eventMapper {
	return &eventMapper{artifacts: newArtifactText()}
}

// deltas converts a single A2A streaming event to zero or more OutboundDeltas.
// A single event may carry both assistant text and tool-call DataParts, so it
// can expand to several deltas. Non-completed terminal states (failed,
// rejected, canceled) map to an error delta so channels surface them rather
// than silently closing.
//
// kagent's usage extension carries the task-lifetime token usage on the status
// update that ends an execution and on the stored task; each usage-only delta
// is what a total adds to the last one the stream saw, so consumers sum them
// over the turn. Tool activity rides on
// function_call/function_response DataParts. A paused task's prompt rides on
// the input-required status message as the HITL extension payload.
func (m *eventMapper) deltas(event a2apkg.Event) []OutboundDelta {
	switch ev := event.(type) {
	case *a2apkg.TaskArtifactUpdateEvent:
		if ev.Artifact == nil {
			return nil
		}
		var deltas []OutboundDelta
		if !m.joined {
			deltas = textDeltaOf(m.artifacts.delta(ev))
		}
		return append(deltas, toolActivityDeltas(ev.Artifact.Parts)...)
	case *a2apkg.TaskStatusUpdateEvent:
		return append(m.usageDeltas(ev.Metadata), mapTaskStatus(ev.TaskID, ev.Status, func() []OutboundDelta {
			// Interim working event: surface the narration the agent wrote for the
			// tool calls the same message carries, and the tool activity itself.
			parts := messageParts(ev.Status.Message)
			return append(narrationDeltas(parts), toolActivityDeltas(parts)...)
		})...)
	case *a2apkg.Task:
		// A whole task arrives as the first event of a stream (the submitted
		// task the controller stored), as the reply to a message the controller
		// answered from its store, and as the only event of a resubscription to
		// a task that quiesced meanwhile. Only a quiescent state carries
		// something to render; the submitted snapshot is the turn starting. A
		// completed task carries its whole answer, rendered ahead of the
		// terminal delta so a result produced while no gateway was listening
		// still reaches the thread.
		// The stored task's usage total is what earlier executions of a task
		// this stream continues consumed: the snapshot that starts a send's
		// stream records it as the base the turn's own usage counts from. A
		// joined stream counts from nothing: no stream of this turn delivered
		// the usage before it.
		if ev.Status.State == a2apkg.TaskStateSubmitted || ev.Status.State == a2apkg.TaskStateWorking {
			if total, ok := usageOf(ev.Metadata); ok && m.usage == nil && !m.joined {
				m.usage = &total
			}
			return nil
		}
		deltas := append(m.usageDeltas(ev.Metadata), mapTaskStatus(ev.ID, ev.Status, func() []OutboundDelta { return nil })...)
		if ev.Status.State == a2apkg.TaskStateCompleted {
			deltas = append(m.taskResultDeltas(ev), deltas...)
		}
		return deltas
	case *a2apkg.Message:
		// A bare agent message is a complete reply without a task wrapper.
		return append(textDelta(ev.Parts), OutboundDelta{Done: true})
	}
	return nil
}

// mapTaskStatus maps a task state to deltas: completed closes the turn,
// input-required/auth-required pauses it on a prompt, any other terminal state
// fails it, and a working state is left to interim.
func mapTaskStatus(taskID a2apkg.TaskID, status a2apkg.TaskStatus, interim func() []OutboundDelta) []OutboundDelta {
	switch status.State {
	case a2apkg.TaskStateCompleted:
		return []OutboundDelta{{Done: true}}
	case a2apkg.TaskStateInputRequired, a2apkg.TaskStateAuthRequired:
		var hitl *HitlPrompt
		text := ""
		if status.Message != nil {
			hitl = parseHitlPrompt(status.Message)
			text = extractTextFromA2AParts(status.Message.Parts)
			if hitl != nil {
				hitl.StatusText = text
			}
		}
		// The status message's text is the agent's hint; when it carries none,
		// fall back to the structured prompt's summary for plain-text renderers.
		if text == "" && hitl != nil {
			text = hitl.summary()
		}
		return []OutboundDelta{{Kind: DeltaPrompt, Content: text, TaskID: string(taskID), Prompt: hitl}}
	default:
		if status.State.Terminal() {
			ended := &taskEnded{state: status.State, reason: fmt.Sprintf("a2a: task ended with state %s", status.State)}
			if status.Message != nil {
				if text := extractTextFromA2AParts(status.Message.Parts); text != "" {
					ended.reason = text
				}
				ended.failureReason, _ = status.Message.Metadata[mdFailureReason].(string)
			}
			return []OutboundDelta{{Err: ended}}
		}
		return interim()
	}
}

// taskResultDeltas renders a completed task's answer as what the stream has
// not delivered yet: each artifact goes through the tracker as a full replace,
// so a task arriving whole after its chunks streamed adds nothing, and one
// arriving as the only event (a resubscription to a task that finished in
// between) renders in full. A runtime that records the reply in the history
// alone yields the last agent message.
func (m *eventMapper) taskResultDeltas(task *a2apkg.Task) []OutboundDelta {
	var deltas []OutboundDelta
	for _, artifact := range task.Artifacts {
		if artifact != nil {
			deltas = append(deltas, textDeltaOf(m.artifacts.delta(&a2apkg.TaskArtifactUpdateEvent{Artifact: artifact}))...)
		}
	}
	if len(task.Artifacts) > 0 {
		return deltas
	}
	return textDeltaOf(lastAgentText(task.History))
}

// usageDeltas records the task-lifetime usage md carries, if any, and returns
// a usage-only delta of what it adds to the total the stream saw last.
func (m *eventMapper) usageDeltas(md map[string]any) []OutboundDelta {
	total, ok := usageOf(md)
	if !ok {
		return nil
	}
	var added TokenUsage
	if m.usage == nil {
		added = total
	} else {
		added = total.since(*m.usage)
	}
	m.usage = &total
	if added == (TokenUsage{}) {
		return nil
	}
	return []OutboundDelta{{Usage: &added}}
}

// lastAgentText is the text of the last agent message in history.
func lastAgentText(history []*a2apkg.Message) string {
	for i := len(history) - 1; i >= 0; i-- {
		if m := history[i]; m != nil && m.Role == a2apkg.MessageRoleAgent {
			return extractTextFromA2AParts(m.Parts)
		}
	}
	return ""
}

// textDelta returns a single-element slice with the concatenated text of parts,
// or nil when there is no text.
func textDelta(parts a2apkg.ContentParts) []OutboundDelta {
	return textDeltaOf(extractTextFromA2AParts(parts))
}

// textDeltaOf wraps text in a single-element slice, or nil when it is empty.
func textDeltaOf(text string) []OutboundDelta {
	if text == "" {
		return nil
	}
	return []OutboundDelta{{Content: text}}
}

// artifactText reconciles a task's artifact updates into the text a channel
// renders, honouring the A2A update semantics: Append marks parts that extend
// the artifact sent earlier under the same ID, its absence parts that are the
// artifact's whole content. The Go ADK streams every text run that way — each
// chunk appended, then the finished run re-sent whole (Append false, LastChunk
// true) on the same artifact — so rendering every update as an append showed
// each run twice (klaus-gateway#242). A replace renders as what lies past the
// text the artifact already delivered; should the replacement diverge from
// what was streamed, the part past the common prefix is rendered so no text is
// lost. A new artifact opens a paragraph: producers start a fresh artifact for
// each text run between tool calls, and the runs would otherwise run into one
// another.
type artifactText struct {
	delivered map[a2apkg.ArtifactID]string
	// last is the artifact the most recent rendered text came from; tail is how
	// that text ends, for the paragraph break.
	last a2apkg.ArtifactID
	tail string
}

func newArtifactText() artifactText {
	return artifactText{delivered: map[a2apkg.ArtifactID]string{}}
}

// delta returns the text ev adds to what the channel has rendered.
func (a *artifactText) delta(ev *a2apkg.TaskArtifactUpdateEvent) string {
	text := extractTextFromA2AParts(ev.Artifact.Parts)
	id := ev.Artifact.ID
	if id == "" {
		// Not addressable: nothing to reconcile against, render as sent.
		return a.render(id, text)
	}
	previous := a.delivered[id]
	if ev.Append {
		a.delivered[id] = previous + text
		return a.render(id, text)
	}
	a.delivered[id] = text
	return a.render(id, text[commonPrefixLen(previous, text):])
}

// render prefixes a paragraph break when text opens a new artifact after
// rendered text, and remembers how the rendered stream ends.
func (a *artifactText) render(id a2apkg.ArtifactID, text string) string {
	if text == "" {
		return ""
	}
	if a.tail != "" && id != a.last {
		text = paragraphBreak(a.tail) + text
	}
	a.last, a.tail = id, text[max(0, len(text)-2):]
	return text
}

// paragraphBreak returns the newlines that separate a paragraph from rendered
// text ending in tail.
func paragraphBreak(tail string) string {
	switch {
	case strings.HasSuffix(tail, "\n\n"):
		return ""
	case strings.HasSuffix(tail, "\n"):
		return "\n"
	}
	return "\n\n"
}

// commonPrefixLen returns the length in bytes of the longest common prefix of
// a and b, backed off to a rune boundary of b.
func commonPrefixLen(a, b string) int {
	n := min(len(a), len(b))
	i := 0
	for i < n && a[i] == b[i] {
		i++
	}
	for i > 0 && i < len(b) && !utf8.RuneStart(b[i]) {
		i--
	}
	return i
}

// narrationDeltas returns the agent's interim narration for a working status
// message: the text it wrote just before the tool calls the same message
// carries. Requiring a function_call part is what separates narration from
// kagent's other text-bearing working events — the text-only mirror of the final
// answer (rendered from the artifact, so this would duplicate it) and the echo of
// the user's own message. It also keeps narration
// off function_response messages, whose payload records the login URLs a channel
// scrubs out of prose: narration is emitted first, so a message mixing a call
// with a response would post an unscrubbed link. Only ADK emitting tool results
// as their own data-only events rules that shape out — preserve the exclusion if
// widening this gate. A request for confirmation never reaches this path: the
// runtime pauses the task at input-required with the prompt instead.
func narrationDeltas(parts a2apkg.ContentParts) []OutboundDelta {
	if !hasFunctionCallPart(parts) {
		return nil
	}
	text := extractTextFromA2AParts(parts)
	if text == "" {
		return nil
	}
	return []OutboundDelta{{Kind: DeltaNarration, Content: text}}
}

// eventMetadataKeys lists every metadata key an event carries, sorted: its
// own, its status message's under a "message." prefix (a status update or a
// whole task), and its artifact's under an "artifact." prefix. Keys only,
// never values: a value can hold the person's or the agent's text. The debug
// record of every event is what tells a runtime that sends no usage apart
// from a usage key the gateway does not read, so no carrier may be left out.
func eventMetadataKeys(event a2apkg.Event) []string {
	var keys []string
	add := func(prefix string, md map[string]any) {
		for k := range md {
			keys = append(keys, prefix+k)
		}
	}
	add("", event.Meta())
	switch ev := event.(type) {
	case *a2apkg.TaskStatusUpdateEvent:
		if ev.Status.Message != nil {
			add("message.", ev.Status.Message.Metadata)
		}
	case *a2apkg.Task:
		if ev.Status.Message != nil {
			add("message.", ev.Status.Message.Metadata)
		}
	case *a2apkg.TaskArtifactUpdateEvent:
		if ev.Artifact != nil {
			add("artifact.", ev.Artifact.Metadata)
		}
	}
	slices.Sort(keys)
	return keys
}

// toolActivityDeltas maps each function_call/function_response DataPart to a
// DeltaToolActivity, skipping parts that are not tool activity.
func toolActivityDeltas(parts a2apkg.ContentParts) []OutboundDelta {
	var deltas []OutboundDelta
	for _, p := range parts {
		if d := toolActivityDelta(p); !d.isZero() {
			deltas = append(deltas, d)
		}
	}
	return deltas
}

func messageParts(msg *a2apkg.Message) a2apkg.ContentParts {
	if msg == nil {
		return nil
	}
	return msg.Parts
}

// extractTextFromA2AParts concatenates text from A2A content parts.
func extractTextFromA2AParts(parts a2apkg.ContentParts) string {
	var sb bytes.Buffer
	for _, p := range parts {
		if p != nil {
			sb.WriteString(p.Text())
		}
	}
	return sb.String()
}
