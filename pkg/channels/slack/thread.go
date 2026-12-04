package slack

import (
	"context"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func slackThreadKey(channelID, threadID string) store.Key {
	return store.Key{Channel: ChannelName, ChannelID: channelID, ThreadID: threadID}
}

type userThread struct {
	User   string
	Thread store.Key
}

func userThreadKey(channelID, threadID, user string) userThread {
	return userThread{User: user, Thread: slackThreadKey(channelID, threadID)}
}

// threadState is everything the adapter tracks for one Slack thread's turn
// lifecycle, guarded as a unit by threadsMu.
type threadState struct {
	// slot is non-nil while a turn holds the thread's single in-flight slot.
	slot *turnSlot
	// pending is the paused input-required task awaiting resume.
	pending *interruptedTask
	// idleWaiters are deferred replays, run when the slot frees.
	idleWaiters []func()
	// workspace is the open workspace prompt and the messages it holds.
	workspace *workspaceChoice
	// workspaceConnect holds, by collaborator, the messages that wait for them
	// to connect a provider the thread's workspace needs.
	workspaceConnect map[string][]heldMessage
}

// empty reports whether the thread carries no live turn state; an empty entry
// is dropped from the threads map.
func (st *threadState) empty() bool {
	return st.slot == nil && st.pending == nil && len(st.idleWaiters) == 0 && st.workspace == nil && len(st.workspaceConnect) == 0
}

// turnSlot is the state that lives exactly as long as one turn holds the
// thread: releasing the slot drops it, so a recorded stop or registered turn
// can never outlive the turn it targeted and affect a later one.
type turnSlot struct {
	// stopPending records a stop that arrived during the turn's start window
	// (before it registered a cancelable turn), consumed by registerTurn.
	stopPending bool
	// turn is the cancelable in-flight turn, set by registerTurn.
	turn *turn
	// held is the thread's turn lock (lockTurn), done once the lock is lost,
	// and release releases it; both nil without a Locker.
	held    context.Context
	release context.CancelFunc
}

// turn is an in-flight agent turn. The pointer identity lets a turn's cleanup
// release only its own registration. Turns on a thread are serialized (see
// acquireThread), so a stop cancels the single registered turn.
type turn struct {
	cancel context.CancelFunc
}

// interruptedTask records the A2A task interrupted at input-required or auth-required for a thread.
type interruptedTask struct {
	TaskID    string
	AgentRef  string
	Channel   string // Slack channel ID for posting the resumed response
	ChannelID string // logical channel ID used in the routing key
	// Prompt is the structured approval request the task is paused on, used to
	// map a free-text reply or choice click back to a HITL decision.
	Prompt *channels.HitlPrompt
	// PromptTS is the message a question or an approval card was posted in,
	// so a typed answer rewrites it like a click does. Empty until the prompt
	// is posted, and for a prompt posted as plain text after its card failed.
	PromptTS string
	// PromptText is the prompt's text as the task paused with it; an approval
	// card is rebuilt from it and Prompt when a click rewrites the card.
	PromptText string
	// Usage carries the paused turn's token counts so the resuming turn reports
	// the whole turn, not just its tail.
	Usage channels.TurnUsage

	storedAt time.Time // set by storeInterruptedTask; drives the TTL sweep
}

// withThread runs fn with threadID's state under threadsMu, creating the
// entry on demand and dropping it when fn leaves it empty, so the map stays
// bounded by live threads and read-only calls on untracked threads never
// touch it. fn must not call other thread methods: threadsMu is not
// reentrant. storeInterruptedTask open-codes this lock to also sweep expired
// entries map-wide.
func (a *Adapter) withThread(slackChannel, threadID string, fn func(st *threadState)) {
	a.threadsMu.Lock()
	defer a.threadsMu.Unlock()
	st, tracked := a.threads[slackThreadKey(slackChannel, threadID)]
	if !tracked {
		st = &threadState{}
	}
	fn(st)
	switch {
	case tracked && st.empty():
		delete(a.threads, slackThreadKey(slackChannel, threadID))
	case !tracked && !st.empty():
		if a.threads == nil {
			a.threads = make(map[store.Key]*threadState)
		}
		a.threads[slackThreadKey(slackChannel, threadID)] = st
	}
}

// acquireThread reserves the single in-flight turn slot for threadID, with its
// turn lock when processes share the store, returning false when a turn is
// already running here or on another process (the caller rejects the new
// turn).
func (a *Adapter) acquireThread(ctx context.Context, slackChannel, threadID string) bool {
	var slot *turnSlot
	a.withThread(slackChannel, threadID, func(st *threadState) {
		if st.slot == nil {
			slot = &turnSlot{}
			st.slot = slot
		}
	})
	if slot == nil {
		return false
	}
	if a.lockTurn(ctx, slot, slackChannel, threadID) {
		return true
	}
	a.withThread(slackChannel, threadID, func(st *threadState) {
		if st.slot == slot {
			st.slot = nil
		}
	})
	return false
}

// releaseThread frees the thread's turn slot and its turn lock, and runs any
// deferred replays, each on its own goroutine, outside the lock.
func (a *Adapter) releaseThread(slackChannel, threadID string) {
	var releaseLock context.CancelFunc
	a.withThread(slackChannel, threadID, func(st *threadState) {
		if st.slot != nil {
			releaseLock = st.slot.release
		}
	})
	if releaseLock != nil {
		releaseLock()
	}
	var waiters []func()
	a.withThread(slackChannel, threadID, func(st *threadState) {
		st.slot = nil
		waiters = st.idleWaiters
		st.idleWaiters = nil
	})
	for _, waiter := range waiters {
		a.background(func(_ context.Context) { waiter() })
	}
	a.wakeInbox(slackThreadKey(slackChannel, threadID))
}

// stopThread cancels the thread's in-flight turn, here or, through the
// controller, on the process that holds the thread (stopTurnElsewhere),
// reporting whether there was one to stop. A turn spends its network-bound start window (email lookup,
// initiator token mint, resume check, agent resolve) holding the slot before
// it registers a cancelable turn; a stop landing in that window is recorded
// on the slot for registerTurn to consume, so it still stops the turn. The
// sender's own token mint runs before the slot is taken, so a "stop" sent
// during it finds no turn: it is dispatched like any message and races the
// first for the slot, so it becomes a turn for the agent, or it finds the
// thread busy and stops the turn.
func (a *Adapter) stopThread(ctx context.Context, slackChannel, threadID string) bool {
	if a.stopLocalTurn(slackChannel, threadID) {
		return true
	}
	return a.stopTurnElsewhere(ctx, slackChannel, threadID)
}

func (a *Adapter) stopLocalTurn(slackChannel, threadID string) bool {
	stopped := false
	a.withThread(slackChannel, threadID, func(st *threadState) {
		switch {
		case st.slot == nil:
		case st.slot.turn != nil:
			st.slot.turn.cancel()
			stopped = true
		default:
			st.slot.stopPending = true
			stopped = true
		}
	})
	return stopped
}

// whenThreadIdle runs fn once threadID's turn slot is free: synchronously when
// it is free now, otherwise on its own goroutine when the holding turn releases
// it. fn must re-acquire the slot itself (typically via dispatch) and handle
// losing that race to a concurrently arriving turn.
func (a *Adapter) whenThreadIdle(slackChannel, threadID string, fn func()) {
	idle := false
	a.withThread(slackChannel, threadID, func(st *threadState) {
		if st.slot == nil {
			idle = true
			return
		}
		st.idleWaiters = append(st.idleWaiters, fn)
	})
	if idle {
		fn()
	}
}

// maxTurnDuration bounds a single turn's stream. The A2A hop has no HTTP
// client timeout (one would sever long turns mid-stream and corrupt the agent
// session), so this is the backstop that eventually frees the thread slot when
// the upstream wedges without closing the connection.
const maxTurnDuration = 30 * time.Minute

// registerTurn installs a cancelable in-flight turn for threadID so a stop can
// cancel it, and returns the turn context plus a cleanup func that cancels the
// turn and releases only this turn's registration. A stop that arrived during
// the turn's start window (before this registration) is honoured by cancelling
// the turn immediately. A lost turn lock cancels the turn with
// channels.ErrTurnLockLost. The caller must hold the thread's slot.
func (a *Adapter) registerTurn(ctx context.Context, slackChannel, threadID string) (context.Context, func()) {
	lockCtx, loseLock := context.WithCancelCause(ctx)
	turnCtx, cancel := context.WithTimeout(lockCtx, maxTurnDuration)
	t := &turn{cancel: cancel}
	stopWatching := func() bool { return false }
	a.withThread(slackChannel, threadID, func(st *threadState) {
		st.slot.turn = t
		if st.slot.stopPending {
			st.slot.stopPending = false
			cancel()
		}
		if st.slot.held != nil {
			if st.slot.held.Err() != nil {
				loseLock(channels.ErrTurnLockLost)
			} else {
				stopWatching = context.AfterFunc(st.slot.held, func() { loseLock(channels.ErrTurnLockLost) })
			}
		}
	})
	return turnCtx, func() {
		stopWatching()
		cancel()
		loseLock(nil)
		a.withThread(slackChannel, threadID, func(st *threadState) {
			if st.slot != nil && st.slot.turn == t {
				st.slot.turn = nil
			}
		})
	}
}

// sweptPrompt names a thread whose pending prompt the TTL sweep dropped. Its
// session is still suspended ("waiting for you") while its buttons now lead
// nowhere, and no next turn will correct that on a thread nobody answered, so
// the sweep hands the session back as idle.
type sweptPrompt struct{ channel, thread string }

// storeInterruptedTask records a thread's interrupted task.
// Any existing pending task for that thread is replaced. Abandoned entries are
// swept opportunistically so the map does not grow for the process lifetime.
func (a *Adapter) storeInterruptedTask(threadID string, task *interruptedTask) {
	slackChannel := task.Channel
	var swept []sweptPrompt
	a.threadsMu.Lock()
	st := a.threads[slackThreadKey(slackChannel, threadID)]
	if st == nil {
		st = &threadState{}
		if a.threads == nil {
			a.threads = make(map[store.Key]*threadState)
		}
		a.threads[slackThreadKey(slackChannel, threadID)] = st
	}
	task.storedAt = time.Now()
	st.pending = task
	for thread, other := range a.threads {
		if other.pending != nil && time.Since(other.pending.storedAt) > heldTTL {
			if other.pending.Channel != "" {
				swept = append(swept, sweptPrompt{channel: other.pending.Channel, thread: thread.ThreadID})
			}
			other.pending = nil
			if other.empty() {
				delete(a.threads, thread)
			}
		}
	}
	a.threadsMu.Unlock()
	a.persistHeld(task.Channel, threadID)

	// Outside the lock: a status call must never run under threadsMu, and it
	// belongs to no turn, so it goes on the adapter's background context.
	for _, s := range swept {
		a.background(func(bg context.Context) {
			a.setSessionStatus(bg, s.channel, s.thread, sessionActive, "")
		})
	}
}

// notePromptTS records the message the pending task's prompt was posted in.
// The task is stored before the prompt posts, so this finds it; a task that
// was taken or replaced meanwhile (another task id) is left alone.
func (a *Adapter) notePromptTS(slackChannel, threadID, taskID, ts string) {
	updated := false
	a.withThread(slackChannel, threadID, func(st *threadState) {
		if st.pending != nil && st.pending.TaskID == taskID {
			st.pending.PromptTS = ts
			updated = true
		}
	})
	if updated {
		a.persistHeld(slackChannel, threadID)
	}
}

// takeInterruptedTask atomically retrieves and removes a thread's interrupted task.
// Returns nil when no task is pending.
func (a *Adapter) takeInterruptedTask(slackChannel, threadID string) *interruptedTask {
	var task *interruptedTask
	a.withThread(slackChannel, threadID, func(st *threadState) {
		task = st.pending
		st.pending = nil
	})
	if task != nil {
		a.persistHeld(task.Channel, threadID)
	}
	return task
}

// hasInterruptedTask reports whether a thread has an interrupted task.
func (a *Adapter) hasInterruptedTask(slackChannel, threadID string) bool {
	ok := false
	a.withThread(slackChannel, threadID, func(st *threadState) {
		ok = st.pending != nil
	})
	return ok
}

// peekInterruptedTask returns a thread's interrupted task without removing it, or nil
// when none is pending. A caller that relies on the task still being pending on
// a later takeInterruptedTask must hold the thread slot across both.
func (a *Adapter) peekInterruptedTask(slackChannel, threadID string) *interruptedTask {
	var task *interruptedTask
	a.withThread(slackChannel, threadID, func(st *threadState) {
		task = st.pending
	})
	return task
}
