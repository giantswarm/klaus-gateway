package slack

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// A message for a thread's conversation waits in the thread's inbox
// (heldState.Inbox) until it runs. The row is written before Slack is
// answered, so queued input survives a restart on a durable store,
// and a message that arrives while a turn runs runs after it instead
// of being turned away. The inbox is in the row only: the process tracks the
// drainer that runs it (inboxState). One drainer per thread runs the queue in
// order through dispatch, which decides the rest when the message runs:
// access, sign-in, a workspace prompt.

// maxQueued bounds the messages that wait in one thread's inbox.
const maxQueued = 5

// inboxWriteTimeout bounds one write that takes a message out of the inbox; it
// runs also through the gateway's shutdown.
const inboxWriteTimeout = 5 * time.Second

// What the inbox tells the sender of a message, privately.
const (
	queuedNotice       = "Queued. It runs after the reply in progress."
	queueFullNotice    = "%d messages already wait for the agent in this thread, so this one was not queued. Send it again once they have run."
	queueExpiredNotice = "A message you sent here waited more than 24 hours without running, so it was dropped. Send it again if you still need it."
)

// queuedMessage is a message in a thread's inbox, kept as a parked message is
// kept, with the Slack event it arrived with. ReleaseReason names what let a
// parked message through to the inbox; its failure gets the replay's note.
type queuedMessage struct {
	heldMessage
	EventID       string        `json:"event_id,omitempty"`
	ReleaseReason releaseReason `json:"release_reason,omitempty"`
}

// releaseReason records which application gate released parked input.
type releaseReason string

const (
	releasedAfterAccountLink  releaseReason = "account_link"
	releasedAfterThreadAccess releaseReason = "thread_access"
)

// logReplayFailure records why released input could not run.
func (a *Adapter) logReplayFailure(ctx context.Context, m queuedMessage, err error) {
	msg := "slack: replay after sign-in failed"
	if m.ReleaseReason == releasedAfterThreadAccess {
		msg = "slack: replay after access grant failed"
	}
	a.Logger.Log(ctx, failureLogLevel(err), msg, "user", m.Msg.SenderID, "thread", m.Msg.ThreadID, "failure_class", channels.ClassifyFailure(err), "error", err)
}

// inboxState is what the process tracks of a thread's inbox.
type inboxState struct {
	// draining is set while a drainer runs the inbox. again makes it read the
	// inbox once more before it stops: a message was queued, or a turn ended,
	// meanwhile.
	draining, again bool
	// running is the message the drainer has handed to dispatch.
	running string
	// paused is set when the drainer stopped with messages left behind a
	// prompt the thread waits on: the end of a turn starts it again
	// since that turn may have answered the prompt, and so does
	// expiry, once the oldest of them has waited heldTTL, so its sender is
	// told even when nobody answers the prompt.
	paused bool
	expiry *time.Timer
}

type inboxContextKey struct{}

func isInboxContext(ctx context.Context) bool {
	queued, _ := ctx.Value(inboxContextKey{}).(bool)
	return queued
}

// currentInboxInput prevents a stale reader from parking input another
// drainer has already consumed.
func currentInboxInput(ctx context.Context, held *heldState, messageID string) bool {
	return !isInboxContext(ctx) || slices.ContainsFunc(held.Inbox, func(message queuedMessage) bool {
		return message.Msg.MessageID == messageID
	})
}

// queueOutcome is what queueing one message came to.
type queueOutcome int

const (
	queueFailed         queueOutcome = iota // the row could not be written
	queueNoConversation                     // the thread has no conversation: nothing was written
	queueRunsNext                           // queued with nothing ahead of it
	queueWaits                              // queued behind a running turn or earlier messages
	queueDuplicate                          // queued already: a redelivery
	queueFull                               // not queued: maxQueued messages wait already
)

// queueMessage admits command input after acknowledgement. Failed command
// admission is reported privately because the transport can no longer retry it.
func (a *Adapter) queueMessage(ctx context.Context, msg channels.InboundMessage, slackChannel, eventID string) {
	outcome := a.appendQueued(ctx, msg, slackChannel, eventID)
	a.afterQueued(ctx, msg, slackChannel, eventID, outcome)
}

func (a *Adapter) prepareQueued(ctx context.Context, msg channels.InboundMessage, slackChannel, eventID string) (func(context.Context), error) {
	outcome := a.appendQueued(ctx, msg, slackChannel, eventID)
	if outcome == queueFailed {
		return nil, errors.New("slack: inbox admission failed")
	}
	return func(ctx context.Context) { a.afterQueued(ctx, msg, slackChannel, eventID, outcome) }, nil
}

// appendQueued appends msg to its thread's inbox in the row. The first message
// written after the prompt a thread waits on, with no turn running, is that
// prompt's answer, so the bound does not refuse it.
func (a *Adapter) appendQueued(ctx context.Context, msg channels.InboundMessage, slackChannel, eventID string) queueOutcome {
	threadID := msg.ThreadID
	busy, running := a.turnRunning(slackChannel, threadID), a.queuedRunning(slackThreadKey(slackChannel, threadID))
	now := time.Now()
	outcome := queueFailed
	err := a.updateHeld(ctx, slackChannel, threadID, func(e store.Entry, found bool, h *heldState) bool {
		outcome = queueFailed
		promptAt, prompted := h.promptStoredAt(now)
		if (!found || e.AgentRef == "") && !prompted {
			outcome = queueNoConversation
			return false
		}
		answers := prompted && !busy
		waiting := 0
		for _, m := range h.Inbox {
			if m.Msg.MessageID == msg.MessageID {
				outcome = queueDuplicate
				return false
			}
			if m.Msg.MessageID != running && now.Sub(m.StoredAt) <= heldTTL {
				waiting++
			}
			if prompted && m.StoredAt.After(promptAt) {
				answers = false
			}
		}
		if waiting >= maxQueued && !answers {
			outcome = queueFull
			return false
		}
		h.Inbox = append(h.Inbox, queuedMessage{heldMessage: heldMessageOf(msg, slackChannel, now), EventID: eventID})
		outcome = queueRunsNext
		if busy || (waiting > 0 && !answers) {
			outcome = queueWaits
		}
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: message not queued, the thread state could not be written", "thread", threadID, "user", msg.SenderID, "error", err)
		return queueFailed
	}
	return outcome
}

// afterQueued is what follows a message's queueing once Slack has its answer.
func (a *Adapter) afterQueued(ctx context.Context, msg channels.InboundMessage, slackChannel, eventID string, outcome queueOutcome) {
	if outcome == queueNoConversation {
		err := a.dispatch(ctx, msg, slackChannel)
		if !errors.Is(err, errThreadBusy) {
			a.logDispatchError(slackChannel, msg.ThreadID, err)
			return
		}
		// A conversation opened between the two reads of the row, and its
		// first turn holds the thread: the message waits in it.
		if outcome = a.appendQueued(ctx, msg, slackChannel, eventID); outcome == queueNoConversation {
			outcome = queueFailed
		}
	}
	switch outcome {
	case queueFailed:
		a.tellSender(ctx, msg, slackChannel, storeUnavailableNotice)
		return
	case queueFull:
		a.Logger.Info("slack: message not queued, the thread's inbox is full", "record", "message_queue_full",
			"channel_id", slackChannel, "thread_id", msg.ThreadID, "slack_user", msg.SenderID, "message_id", msg.MessageID)
		a.tellSender(ctx, msg, slackChannel, fmt.Sprintf(queueFullNotice, maxQueued))
	case queueWaits:
		a.Logger.Info("slack: message queued behind the thread's turn", "record", "message_queued",
			"channel_id", slackChannel, "thread_id", msg.ThreadID, "slack_user", msg.SenderID, "message_id", msg.MessageID, "event_id", eventID)
		a.tellSender(ctx, msg, slackChannel, queuedNotice)
	}
	a.drainInbox(ctx, slackChannel, msg.ThreadID)
}

// tellSender tells msg's sender text, privately, in msg's thread.
func (a *Adapter) tellSender(ctx context.Context, msg channels.InboundMessage, slackChannel, text string) {
	if err := a.apiClient().postEphemeralText(ctx, slackChannel, msg.SenderID, msg.ThreadID, text); err != nil {
		a.Logger.Warn("slack: post inbox notice failed", "thread", msg.ThreadID, "user", msg.SenderID, "error", err)
	}
}

// logDispatchError logs what dispatch refused or failed on.
func (a *Adapter) logDispatchError(slackChannel, threadID string, err error) {
	switch {
	case err == nil, errors.Is(err, errInputMoved):
	case channels.ClassifyRefusal(err) != channels.TurnNotRefused:
		a.Logger.Info("slack: turn refused", "channel", slackChannel, "thread", threadID, "refusal", channels.ClassifyRefusal(err), "error", err)
	case !errors.Is(err, context.Canceled):
		a.Logger.Error("slack: dispatch error", "channel", slackChannel, "failure_class", channels.ClassifyFailure(err), "error", err)
	}
}

// kickInbox runs threadID's inbox on a goroutine of its own.
func (a *Adapter) kickInbox(slackChannel, threadID string) {
	a.background(func(ctx context.Context) { a.drainInbox(ctx, slackChannel, threadID) })
}

func (a *Adapter) wakeInbox(key store.Key) {
	a.inboxMu.Lock()
	st := a.inboxes[key]
	wake := false
	switch {
	case st == nil:
	case st.draining:
		st.again = true
	case st.paused:
		st.paused, wake = false, true
	}
	a.inboxMu.Unlock()
	if wake {
		a.kickInbox(key.ChannelID, key.ThreadID)
	}
}

// stoppingNow reports whether the process was told to stop while its inboxes
// are in a store that outlives it. The inbox then hands no further message to
// dispatch: the process replacing this one runs it, while the turns already
// running finish or are cut by Stop. On a store that dies with the process no
// other process can run it, so the inbox runs on until Stop.
func (a *Adapter) stoppingNow() bool {
	select {
	case <-a.stopping:
		return a.gw.RecoversDeliveryAfterRestart()
	default:
		return false
	}
}

// drainInbox runs threadID's queued messages in order, one at a time, until
// none can run: the inbox is empty, or what is left waits behind a prompt. One
// drainer runs per thread; a call while one runs makes that one read the inbox
// again. It blocks for as long as the turns it runs. A message leaves the row
// atomically with its task record, or else once dispatch is done
// with it, in the write that keeps what dispatch parked of it. When the
// gateway's shutdown cuts dispatch short, a message it parked leaves the same
// way, and any other stays for the next process.
func (a *Adapter) drainInbox(ctx context.Context, slackChannel, threadID string) {
	key := slackThreadKey(slackChannel, threadID)
	if !a.claimInbox(slackChannel, threadID) {
		return
	}
	settled := false
	defer func() {
		if !settled {
			a.abandonInbox(key)
		}
	}()
	var retry func(context.Context) bool
	for ctx.Err() == nil && !a.stoppingNow() {
		next, ok, behindUntil, err := a.nextQueued(ctx, slackChannel, threadID)
		if err != nil {
			a.Logger.Warn("slack: thread inbox not read", "thread", threadID, "error", err)
			if retry == nil {
				retry = recoverBackoff()
			}
			if !retry(ctx) {
				return
			}
			continue
		}
		if !ok {
			if settled = a.settleInbox(key, behindUntil); settled {
				return
			}
			continue
		}
		a.setInboxRunning(key, next.Msg.MessageID)
		messageID := next.Msg.MessageID
		next.Msg.UpdateTaskRecord = func(entry *store.Entry) error {
			return removeQueuedInput(entry, messageID)
		}
		turnCtx := context.WithValue(ctx, inboxContextKey{}, true)
		if next.ReleaseReason != "" {
			turnCtx = context.WithValue(turnCtx, replayContextKey{}, true)
		}
		err = a.dispatch(turnCtx, next.Msg, next.SlackChannel)
		a.setInboxRunning(key, "")
		if errors.Is(err, errTurnRecoveryPending) || errors.Is(err, errHeldUnavailable) {
			if retry == nil {
				retry = recoverBackoff()
			}
			if !retry(ctx) {
				return
			}
			continue
		}
		if errors.Is(err, errInputMoved) {
			continue
		}
		if errors.Is(err, errThreadBusy) {
			// Another turn holds the thread: a click's resume, a replay, a
			// turn the restart recovers, a turn on another process. The inbox
			// waits for it.
			if err := a.waitThreadIdle(ctx, slackChannel, threadID); err != nil {
				if ctx.Err() != nil {
					return
				}
				a.Logger.Warn("slack: wait for the thread lock failed", "thread", threadID, "error", err)
				if retry == nil {
					retry = recoverBackoff()
				}
				if !retry(ctx) {
					return
				}
			}
			continue
		}
		if ctx.Err() != nil {
			if a.parkedNow(ctx, slackChannel, threadID, next.Msg.MessageID) {
				a.settleQueued(ctx, slackChannel, threadID, next.Msg.MessageID)
			}
			return
		}
		if next.ReleaseReason != "" && err != nil {
			a.logReplayFailure(ctx, next, err)
			a.postReplayFailureNote(ctx, next.SlackChannel, threadID, err)
		} else {
			a.logDispatchError(next.SlackChannel, threadID, err)
		}
		if !a.settleQueued(ctx, slackChannel, threadID, next.Msg.MessageID) {
			return
		}
	}
}

// nextQueued reads threadID's inbox and returns the message that runs next:
// the oldest, or, while the thread waits on a prompt, the oldest written after
// the prompt, which answers it; the ones before it wait for the turn the
// answer runs, and behindUntil is when the oldest of them expires (the zero
// time when none waits). On the way it takes out of the row the
// messages that expired and the ones written before the thread's mute (a mute
// stops the running turn before it drops the queue), telling their senders,
// and the one a previous process turned into the turn the row records in
// flight: the restart's recovery delivers that one.
func (a *Adapter) nextQueued(ctx context.Context, slackChannel, threadID string) (next queuedMessage, ok bool, behindUntil time.Time, err error) {
	now := time.Now()
	var expired, muted []string
	mutedAt := ""
	err = a.updateHeld(ctx, slackChannel, threadID, func(e store.Entry, found bool, h *heldState) bool {
		next, ok, behindUntil, expired, muted, mutedAt = queuedMessage{}, false, time.Time{}, nil, nil, e.MutedAt
		if !found {
			return false
		}
		promptAt, prompted := h.promptStoredAt(now)
		kept := make([]queuedMessage, 0, len(h.Inbox))
		for _, m := range h.Inbox {
			switch {
			case now.Sub(m.StoredAt) > heldTTL:
				a.Logger.Info("slack: queued message expired", "record", "message_queue_expired",
					"thread_id", threadID, "slack_user", m.Msg.SenderID, "message_id", m.Msg.MessageID)
				expired = append(expired, m.Msg.SenderID)
			case e.MutedAt != "" && tsAfter(e.MutedAt, m.Msg.MessageID):
				muted = append(muted, m.Msg.SenderID)
			case e.TaskID != "" && e.Recovery[recoveryKeyMessage] == m.Msg.MessageID:
				a.Logger.Info("slack: queued message runs as the turn left running; its delivery takes it",
					"thread_id", threadID, "task_id", e.TaskID, "message_id", m.Msg.MessageID)
			default:
				kept = append(kept, m)
			}
		}
		for _, m := range kept {
			if !prompted || m.StoredAt.After(promptAt) {
				next, ok = m, true
				break
			}
		}
		if !ok && len(kept) > 0 {
			behindUntil = kept[0].StoredAt.Add(heldTTL)
			for _, m := range kept[1:] {
				if until := m.StoredAt.Add(heldTTL); until.Before(behindUntil) {
					behindUntil = until
				}
			}
		}
		if len(kept) == len(h.Inbox) {
			return false
		}
		h.Inbox = kept
		return true
	})
	if err != nil {
		return next, ok, behindUntil, err
	}
	for _, sender := range muted {
		a.tellParkedDropped(ctx, slackChannel, threadID, mutedAt, sender)
	}
	slices.Sort(expired)
	for _, sender := range slices.Compact(expired) {
		if err := a.apiClient().postEphemeralText(ctx, slackChannel, sender, threadID, queueExpiredNotice); err != nil {
			a.Logger.Warn("slack: post expired-message notice failed", "thread", threadID, "user", sender, "error", err)
		}
	}
	return next, ok, behindUntil, nil
}

// settleQueued takes a message dispatch is done with out of the inbox. A
// message dispatch parked left the inbox in the write that parked it. It
// retries a store that fails: a message left there runs again. False when it
// gave up.
func (a *Adapter) settleQueued(ctx context.Context, slackChannel, threadID, ts string) bool {
	var retry func(context.Context) bool
	for {
		wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxWriteTimeout)
		err := a.updateHeld(wctx, slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
			h.unqueue(ts)
			return true
		})
		cancel()
		if err == nil {
			return true
		}
		a.Logger.Warn("slack: a handled message stays in the thread inbox, it runs again unless it is taken out", "thread", threadID, "message_id", ts, "error", err)
		if retry == nil {
			retry = recoverBackoff()
		}
		if !retry(ctx) {
			return false
		}
	}
}

// parkedNow reports whether the thread's row keeps the message at ts parked.
func (a *Adapter) parkedNow(ctx context.Context, slackChannel, threadID, ts string) bool {
	h, err := a.readHeld(context.WithoutCancel(ctx), slackChannel, threadID)
	return err == nil && h.isParked(ts)
}

// isParked reports whether h keeps the message at ts parked: for a sign-in, a
// consent, a workspace prompt.
func (h heldState) isParked(ts string) bool {
	is := func(m heldMessage) bool { return m.Msg.MessageID == ts }
	for _, byUser := range []map[string][]heldMessage{h.AwaitingLink, h.AwaitingAccess, h.AwaitingWorkspaceAccess} {
		for _, held := range byUser {
			if slices.ContainsFunc(held, is) {
				return true
			}
		}
	}
	return h.AwaitingWorkspace != nil && slices.ContainsFunc(h.AwaitingWorkspace.Messages, is)
}

// unqueueTurn takes the message at ts out of threadID's inbox once its turn is
// the agent's: a restart delivers that turn from the row's record of it, and
// must not send the message again. Best effort: should the write fail, a
// restart skips the entry that record names.
func (a *Adapter) unqueueTurn(ctx context.Context, slackChannel, threadID, ts string) {
	if ts == "" {
		return
	}
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), inboxWriteTimeout)
	defer cancel()
	err := a.updateHeld(wctx, slackChannel, threadID, func(e store.Entry, found bool, h *heldState) bool {
		if !found || e.TaskID == "" || e.Recovery[recoveryKeyMessage] != ts {
			return false
		}
		h.unqueue(ts)
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: the message of a running turn stays in the thread inbox", "thread", threadID, "message_id", ts, "error", err)
	}
}

// removeQueuedInput takes the message at messageID out of entry's inbox, in
// the write of the turn's task record.
func removeQueuedInput(entry *store.Entry, messageID string) error {
	held, err := unmarshalHeld(entry.Held)
	if err != nil {
		return err
	}
	held.unqueue(messageID)
	raw, err := held.marshal()
	if err == nil {
		entry.Held = raw
	}
	return err
}

// unqueue takes the message at messageID out of h's inbox.
func (h *heldState) unqueue(messageID string) {
	h.Inbox = slices.DeleteFunc(slices.Clone(h.Inbox), func(m queuedMessage) bool { return m.Msg.MessageID == messageID })
}

// promptStoredAt is when the prompt the thread waits on was stored; ok is
// false when it waits on none.
func (h heldState) promptStoredAt(now time.Time) (at time.Time, ok bool) {
	if task := h.interrupted(now); task != nil {
		return task.storedAt, true
	}
	return time.Time{}, false
}

// claimInbox makes the caller threadID's drainer, unless one runs: that one
// reads the inbox again before it stops, and the caller returns.
func (a *Adapter) claimInbox(slackChannel, threadID string) bool {
	key := slackThreadKey(slackChannel, threadID)
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	st := a.inboxes[key]
	if st == nil {
		st = &inboxState{}
		if a.inboxes == nil {
			a.inboxes = make(map[store.Key]*inboxState)
		}
		a.inboxes[key] = st
	}
	if st.draining {
		st.again = true
		return false
	}
	st.draining, st.again, st.paused = true, false, false
	if st.expiry != nil {
		st.expiry.Stop()
		st.expiry = nil
	}
	return true
}

// settleInbox ends the drainer's run unless the inbox may have changed since
// it read it (again), and reports whether it did. A non-zero behindUntil keeps
// the paused thread's state while messages wait behind a prompt, and wakes
// the inbox when the oldest of them expires.
func (a *Adapter) settleInbox(key store.Key, behindUntil time.Time) bool {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	st := a.inboxes[key]
	if st.again {
		st.again = false
		return false
	}
	st.draining = false
	if behindUntil.IsZero() {
		delete(a.inboxes, key)
		return true
	}
	st.paused = true
	st.expiry = time.AfterFunc(time.Until(behindUntil), func() { a.wakeInbox(key) })
	return true
}

// abandonInbox ends a drainer's run that stopped short (the shutdown, a store
// that stayed down): the next message, or the next process, runs the inbox.
func (a *Adapter) abandonInbox(key store.Key) {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	if st := a.inboxes[key]; st != nil && st.expiry != nil {
		st.expiry.Stop()
	}
	delete(a.inboxes, key)
}

// setInboxRunning records the message the drainer has handed to dispatch, ""
// once dispatch returned.
func (a *Adapter) setInboxRunning(key store.Key, ts string) {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	if st := a.inboxes[key]; st != nil {
		st.running = ts
	}
}

// turnRunning reports whether a turn holds threadID's slot.
func (a *Adapter) turnRunning(slackChannel, threadID string) bool {
	busy := false
	a.withThread(slackChannel, threadID, func(st *threadState) { busy = st.slot != nil })
	return busy
}

// queuedRunning is the queued message threadID's drainer has handed to
// dispatch, "" for none.
func (a *Adapter) queuedRunning(key store.Key) string {
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	if st := a.inboxes[key]; st != nil {
		return st.running
	}
	return ""
}
