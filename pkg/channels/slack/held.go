package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// heldState is what the adapter holds for one thread between turns, persisted
// in the thread's row (store.Entry.Held) so a gateway restart loses none of
// it. The parked messages are named after what lets them through: the
// sender's account link (AwaitingLink), the initiator's Allow (AwaitingAccess),
// a workspace choice (AwaitingWorkspace), and a collaborator's pass of the
// workspace check (AwaitingWorkspaceAccess); the sections keyed by sender keep
// each sender's messages in arrival order. Interrupted is the A2A task stopped
// at input-required or auth-required on a prompt. Every entry keeps the time
// it was stored, so heldTTL runs on across a restart.
//
// The row is the only copy: every section is changed in it through
// updateHeld, by whichever process a message, a click or a sign-in reaches.
type heldState struct {
	AccountLinkPrompts map[string]accountLinkPrompt `json:"account_link_prompts,omitempty"`
	AccountLinkNotice  *accountLinkNotice           `json:"account_link_notice,omitempty"`
	AwaitingLink       parkedBySender               `json:"login,omitempty"`
	AwaitingAccess     parkedBySender               `json:"access,omitempty"`
	Interrupted        *heldTask                    `json:"pending,omitempty"`
	// AwaitingWorkspace keeps its messages in arrival order, the thread's first one
	// first.
	AwaitingWorkspace       *workspacePrompt `json:"workspace,omitempty"`
	AwaitingWorkspaceAccess parkedBySender   `json:"workspace_connect,omitempty"`
	// Inbox keeps the messages that wait for the thread's turn, in arrival
	// order.
	Inbox []queuedMessage `json:"inbox,omitempty"`
	// SessionConnects are, per person, the surfaces of the Connect prompt a
	// Session start of theirs waits on.
	SessionConnects map[string]sessionConnectSurfaces `json:"session_connects,omitempty"`
}

// parkedBySender is a held section's parked messages by sender, each sender's
// in arrival order.
type parkedBySender map[string][]heldMessage

// park appends m to sender's messages and reports whether the cap dropped
// input. A message already parked stays where it is.
func (p *parkedBySender) park(sender string, m heldMessage) (dropped bool) {
	if *p == nil {
		*p = make(parkedBySender)
	}
	if m.Msg.MessageID != "" && slices.ContainsFunc((*p)[sender], func(held heldMessage) bool { return held.Msg.MessageID == m.Msg.MessageID }) {
		return false
	}
	held := append((*p)[sender], m)
	if len(held) > maxParkedMessages {
		held, dropped = lastN(held, maxParkedMessages), true
	}
	(*p)[sender] = held
	return dropped
}

// fresh reports whether sender has a message parked that is not older than
// heldTTL.
func (p parkedBySender) fresh(sender string, now time.Time) bool {
	return slices.ContainsFunc(p[sender], func(m heldMessage) bool { return now.Sub(m.StoredAt) <= heldTTL })
}

// expire drops the messages older than heldTTL and the senders left with
// none, and reports whether it dropped any.
func (p *parkedBySender) expire(now time.Time) bool {
	dropped := false
	for sender, held := range *p {
		kept := slices.DeleteFunc(slices.Clone(held), func(m heldMessage) bool { return now.Sub(m.StoredAt) > heldTTL })
		switch {
		case len(kept) == len(held):
			continue
		case len(kept) == 0:
			delete(*p, sender)
		default:
			(*p)[sender] = kept
		}
		dropped = true
	}
	return dropped
}

// dropBefore removes the messages written at or before cutoffTS and returns
// the senders it removed messages of.
func (p *parkedBySender) dropBefore(cutoffTS string) []string {
	var senders []string
	for sender, held := range *p {
		kept := slices.DeleteFunc(slices.Clone(held), func(m heldMessage) bool { return !tsAfter(m.Msg.MessageID, cutoffTS) })
		if len(kept) == len(held) {
			continue
		}
		senders = append(senders, sender)
		if len(kept) == 0 {
			delete(*p, sender)
		} else {
			(*p)[sender] = kept
		}
	}
	return senders
}

// take removes sender's messages and returns those not older than heldTTL,
// in arrival order.
func (p *parkedBySender) take(sender string, now time.Time) []heldMessage {
	held := (*p)[sender]
	delete(*p, sender)
	return slices.DeleteFunc(slices.Clone(held), func(m heldMessage) bool { return now.Sub(m.StoredAt) > heldTTL })
}

// heldMessage is a parked message as the row keeps it.
type heldMessage struct {
	Msg          channels.InboundMessage `json:"msg"`
	SlackChannel string                  `json:"slack_channel"`
	StoredAt     time.Time               `json:"stored_at"`
}

// heldTask is an interrupted task as the row keeps it.
type heldTask struct {
	Task     interruptedTask `json:"task"`
	StoredAt time.Time       `json:"stored_at"`
}

// prependHeld moves released messages ahead of waiting input, marked with
// what released them ("" for none). Existing inbox metadata is preserved, and
// a message already in the inbox appears once.
func (h *heldState) prependHeld(messages []heldMessage, reason releaseReason) {
	queued := make([]queuedMessage, 0, len(messages)+len(h.Inbox))
	seen := make(map[string]bool, len(messages))
	for _, message := range messages {
		if seen[message.Msg.MessageID] {
			continue
		}
		seen[message.Msg.MessageID] = true
		entry := queuedMessage{heldMessage: message, ReleaseReason: reason}
		if index := slices.IndexFunc(h.Inbox, func(existing queuedMessage) bool { return existing.Msg.MessageID == message.Msg.MessageID }); index >= 0 {
			entry = h.Inbox[index]
			if message.Msg.Workspace != nil {
				entry.Msg.Workspace = message.Msg.Workspace
			}
		}
		queued = append(queued, entry)
	}
	for _, message := range h.Inbox {
		if !seen[message.Msg.MessageID] {
			queued = append(queued, message)
		}
	}
	h.Inbox = queued
}

// interrupted is h's interrupted task, nil when there is none or it is older
// than heldTTL.
func (h heldState) interrupted(now time.Time) *interruptedTask {
	if h.Interrupted == nil || now.Sub(h.Interrupted.StoredAt) > heldTTL {
		return nil
	}
	task := h.Interrupted.Task
	task.storedAt = h.Interrupted.StoredAt
	return &task
}

func (h heldState) empty() bool {
	return len(h.AccountLinkPrompts) == 0 && h.AccountLinkNotice == nil && len(h.AwaitingLink) == 0 && len(h.AwaitingAccess) == 0 && h.Interrupted == nil && h.AwaitingWorkspace == nil && len(h.AwaitingWorkspaceAccess) == 0 && len(h.Inbox) == 0 && len(h.SessionConnects) == 0
}

// heldOf decodes held state for inspection; unreadable state is treated as empty.
// Mutations use unmarshalHeld and preserve unreadable rows.
func (a *Adapter) heldOf(threadID string, raw json.RawMessage) heldState {
	h, err := unmarshalHeld(raw)
	if err != nil {
		a.Logger.Warn("slack: held thread state unreadable, dropped", "thread", threadID, "error", err)
		return heldState{}
	}
	return h
}

// unmarshalHeld decodes a row's held state; the counterpart of marshal.
func unmarshalHeld(raw json.RawMessage) (heldState, error) {
	var h heldState
	if len(raw) == 0 {
		return h, nil
	}
	if err := json.Unmarshal(raw, &h); err != nil {
		return heldState{}, err
	}
	return h, nil
}

// errNoThreadRecords is the error of a held state write on an adapter
// without a gateway, which keeps no rows.
var errNoThreadRecords = errors.New("slack: no thread records")

var errHeldUnavailable = errors.New("slack: held thread state unavailable")

// readHeld reads threadID's held state from its row; an adapter without a
// gateway holds nothing.
func (a *Adapter) readHeld(ctx context.Context, slackChannel, threadID string) (heldState, error) {
	if a.gw == nil {
		return heldState{}, nil
	}
	e, found, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, threadID)
	if err != nil {
		return heldState{}, errors.Join(errHeldUnavailable, err)
	}
	if !found {
		return heldState{}, nil
	}
	held, err := unmarshalHeld(e.Held)
	if err != nil {
		return heldState{}, errors.Join(errHeldUnavailable, err)
	}
	return held, nil
}

// updateHeld preserves the row's lifetime when its held state is unchanged.
func (a *Adapter) updateHeld(ctx context.Context, slackChannel, threadID string, change func(e store.Entry, found bool, h *heldState) bool) error {
	return a.updateThreadState(ctx, slackChannel, threadID, func(entry *store.Entry, found bool, held *heldState) (threadStateChange, error) {
		if !change(*entry, found, held) {
			return threadStateUnchanged, nil
		}
		return threadHeldChanged, nil
	})
}

type threadStateChange uint8

const (
	threadStateUnchanged threadStateChange = iota
	threadHeldChanged
	threadRecordChanged
)

// updateThreadState commits held input and related row fields together. change
// performs no I/O and resets its results on every compare-and-set attempt.
// A record change must commit even when the held encoding is unchanged.
func (a *Adapter) updateThreadState(ctx context.Context, slackChannel, threadID string, change func(*store.Entry, bool, *heldState) (threadStateChange, error)) error {
	if a.gw == nil {
		return errNoThreadRecords
	}
	var stateErr error
	err := a.gw.UpdateThreadRecord(ctx, ChannelName, slackChannel, threadID, func(e *store.Entry, found bool) bool {
		stateErr = nil
		h, err := unmarshalHeld(e.Held)
		if err != nil {
			stateErr = errors.Join(errHeldUnavailable, fmt.Errorf("decode held thread state: %w", err))
			return false
		}
		changed, err := change(e, found, &h)
		if err != nil {
			stateErr = err
			return false
		}
		if changed == threadStateUnchanged {
			return false
		}
		held, err := h.marshal()
		if err != nil {
			stateErr = errors.Join(errHeldUnavailable, fmt.Errorf("encode held thread state: %w", err))
			return false
		}
		if changed == threadHeldChanged && bytes.Equal(held, e.Held) {
			return false
		}
		e.Held = held
		return true
	})
	if err != nil {
		return errors.Join(errHeldUnavailable, err)
	}
	if stateErr != nil {
		return stateErr
	}
	return nil
}

// marshal encodes h for the row; nil when it holds nothing, so the row drops
// the field.
func (h heldState) marshal() (json.RawMessage, error) {
	if h.empty() {
		return nil, nil
	}
	return json.Marshal(h)
}

// heldMessageOf is msg as the row keeps it: without the tokens a parked
// message never needs (the replay mints its own) and without attachment bytes
// the replay downloads again from their source.
func heldMessageOf(msg channels.InboundMessage, slackChannel string, storedAt time.Time) heldMessage {
	msg.BearerToken, msg.OwnerToken = "", ""
	msg.Attachments = slices.Clone(msg.Attachments)
	for i := range msg.Attachments {
		if msg.Attachments[i].SourceURL != "" {
			msg.Attachments[i].Bytes = nil
		}
	}
	return heldMessage{Msg: msg, SlackChannel: slackChannel, StoredAt: storedAt}
}

// kickQueuedInboxes runs the inbox of every live thread that has queued
// messages, and queues the messages parked for a sign-in that completed while
// no process moved them (a link served during a shutdown). A process that
// moved messages into an inbox and stopped before it ran them leaves them
// there; this start-up pass hands them to this process.
func (a *Adapter) kickQueuedInboxes(ctx context.Context) {
	var rows []store.KeyEntry
	for again := recoverBackoff(); ; {
		lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
		list, err := a.gw.ThreadRecords(lctx, ChannelName)
		cancel()
		if err == nil {
			rows = list
			break
		}
		a.Logger.Warn("slack: thread inboxes unavailable", "error", err)
		if !again(ctx) {
			a.Logger.Warn("slack: thread inboxes not read; their messages run with the thread's next message")
			return
		}
	}
	a.resumeThreadInboxes(ctx, rows)
	a.reconcileAccountLinkPrompts(ctx, rows, "", false)
}

func (a *Adapter) resumeThreadInboxes(ctx context.Context, rows []store.KeyEntry) {
	queued := 0
	tokenAvailableBySender := map[string]bool{}
	for _, row := range rows {
		if len(row.Entry.Held) == 0 {
			continue
		}
		h := a.heldOf(row.Key.ThreadID, row.Entry.Held)
		queuedForThread := len(h.Inbox) > 0
		for user := range h.AwaitingLink {
			if _, known := tokenAvailableBySender[user]; !known && a.OBO != nil {
				_, err := a.OBO.TokenFor(ctx, user)
				tokenAvailableBySender[user] = err == nil
			}
			if tokenAvailableBySender[user] {
				released, err := a.releaseLinkedMessages(ctx, row.Key, user)
				if err != nil {
					a.Logger.Warn("slack: signed-in input waits for reconciliation", "thread", row.Key.ThreadID, "error", err)
				} else {
					queuedForThread = queuedForThread || released
				}
			}
		}
		if queuedForThread {
			queued++
			a.kickInbox(row.Key.ChannelID, row.Key.ThreadID)
		}
	}
	if queued > 0 {
		a.Logger.Info("slack: queued thread inboxes resumed", "queued_threads", queued)
	}
}

// lastN keeps the last n elements of s.
func lastN[T any](s []T, n int) []T {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}

// heldReconcileInterval is the scan interval for expiry and missed releases.
const heldReconcileInterval = 10 * time.Minute

// reconcileHeldStateEvery expires held state and resumes eligible input within
// the adapter lifecycle.
func (a *Adapter) reconcileHeldStateEvery(ctx context.Context) {
	if ctx.Done() == nil {
		return
	}
	ticker := time.NewTicker(heldReconcileInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		a.reconcileHeldState(ctx, time.Now())
	}
}

// reconcileHeldState expires input and interrupted tasks, releases account-linked
// input, and resumes inboxes. Expired tasks return their sessions to idle.
func (a *Adapter) reconcileHeldState(ctx context.Context, now time.Time) {
	lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
	rows, err := a.gw.ThreadRecords(lctx, ChannelName)
	cancel()
	if err != nil {
		a.Logger.Warn("slack: held state reconciliation unavailable", "error", err)
		return
	}
	for _, row := range rows {
		h := a.heldOf(row.Key.ThreadID, row.Entry.Held)
		if h.expireParked(now) {
			a.expireParkedMessages(ctx, row.Key, now)
		}
		if h.Interrupted == nil || h.interrupted(now) != nil {
			continue
		}
		a.expireInterruptedTask(ctx, row.Key, now)
	}
	a.resumeThreadInboxes(ctx, rows)
	a.reconcileAccountLinkPrompts(ctx, rows, "", false)
}

// expireParked drops from h the parked messages and Connect prompt surfaces
// older than heldTTL and reports whether it dropped any.
func (h *heldState) expireParked(now time.Time) bool {
	link := h.AwaitingLink.expire(now)
	access := h.AwaitingAccess.expire(now)
	workspace := h.AwaitingWorkspaceAccess.expire(now)
	surfaces := false
	for user, s := range h.SessionConnects {
		if !s.live(now) {
			delete(h.SessionConnects, user)
			surfaces = true
		}
	}
	return link || access || workspace || surfaces
}

func (a *Adapter) expireParkedMessages(ctx context.Context, key store.Key, now time.Time) {
	err := a.updateHeld(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		return h.expireParked(now)
	})
	if err != nil {
		a.Logger.Warn("slack: expired parked messages not dropped", "thread", key.ThreadID, "error", err)
	}
}

func (a *Adapter) expireInterruptedTask(ctx context.Context, key store.Key, now time.Time) {
	if !a.acquireThread(ctx, key.ChannelID, key.ThreadID) {
		return
	}
	defer a.releaseThread(key.ChannelID, key.ThreadID)
	ctx, done := a.registerTurn(ctx, key.ChannelID, key.ThreadID)
	defer done()
	var dropped *heldTask
	err := a.updateHeld(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		dropped = nil
		if h.Interrupted == nil || h.interrupted(now) != nil {
			return false
		}
		dropped, h.Interrupted = h.Interrupted, nil
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: expired interrupted task not dropped", "thread", key.ThreadID, "error", err)
		return
	}
	if dropped != nil && dropped.Task.Channel != "" {
		a.setSessionStatus(ctx, dropped.Task.Channel, key.ThreadID, sessionActive, "")
	}
}
