package slack

import (
	"bytes"
	"context"
	"encoding/json"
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
// workspace check (AwaitingWorkspaceReader); the sections keyed by sender keep
// each sender's messages in arrival order. Interrupted is the A2A task stopped
// at input-required or auth-required on a prompt. Every entry keeps the time
// it was stored, so heldTTL runs on across a restart.
//
// The process's maps stay the working copy; the row is written after every
// change to them and read back once at start (restoreHeld). The thread's
// inbox (Inbox, inbox.go) is the exception: the row is its only copy, written
// before Slack is answered, and every write of the rest keeps it.
type heldState struct {
	AwaitingLink   parkedBySender `json:"login,omitempty"`
	AwaitingAccess parkedBySender `json:"access,omitempty"`
	Interrupted    *heldTask      `json:"pending,omitempty"`
	// AwaitingWorkspace keeps its messages in arrival order, the thread's first one
	// first.
	AwaitingWorkspace       *workspaceChoice `json:"workspace,omitempty"`
	AwaitingWorkspaceReader parkedBySender   `json:"workspace_connect,omitempty"`
	// Inbox keeps the messages that wait for the thread's turn, in arrival
	// order.
	Inbox []queuedMessage `json:"inbox,omitempty"`
}

// parkedBySender is a held section's parked messages by sender, each sender's
// in arrival order.
type parkedBySender map[string][]heldMessage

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

func (h heldState) empty() bool {
	return len(h.AwaitingLink) == 0 && len(h.AwaitingAccess) == 0 && h.Interrupted == nil && h.AwaitingWorkspace == nil && len(h.AwaitingWorkspaceReader) == 0 && len(h.Inbox) == 0
}

// heldOf decodes a row's held state; one that does not decode reads as empty,
// and the next write of the row replaces it.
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

// readHeld reads threadID's held state from its row.
func (a *Adapter) readHeld(ctx context.Context, slackChannel, threadID string) (heldState, error) {
	e, found, err := a.gw.ThreadRecord(ctx, ChannelName, slackChannel, threadID)
	if err != nil || !found {
		return heldState{}, err
	}
	return a.heldOf(threadID, e.Held), nil
}

// updateHeld changes threadID's held state in one write of its row. change
// reads the row e and changes h only, reporting whether it changed it; it may
// run more than once (store.Store.Update), so whatever it reports to its
// caller is reset at its start. The row is written only when the encoded held
// state differs from the row's.
func (a *Adapter) updateHeld(ctx context.Context, slackChannel, threadID string, change func(e store.Entry, found bool, h *heldState) bool) error {
	var encodeErr error
	err := a.gw.UpdateThreadRecord(ctx, ChannelName, slackChannel, threadID, func(e *store.Entry, found bool) bool {
		encodeErr = nil
		h := a.heldOf(threadID, e.Held)
		if !change(*e, found, &h) {
			return false
		}
		held, err := h.marshal()
		if err != nil {
			encodeErr = fmt.Errorf("encode held thread state: %w", err)
			return false
		}
		if bytes.Equal(held, e.Held) {
			return false
		}
		e.Held = held
		return true
	})
	if err != nil {
		return err
	}
	return encodeErr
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

// heldSnapshot collects what the adapter holds for threadID now.
func (a *Adapter) heldSnapshot(slackChannel, threadID string) heldState {
	var h heldState
	a.pendingLoginMu.Lock()
	for user, threads := range a.pendingLogin {
		for _, r := range threads[slackThreadKey(slackChannel, threadID)] {
			if h.AwaitingLink == nil {
				h.AwaitingLink = make(map[string][]heldMessage)
			}
			h.AwaitingLink[user] = append(h.AwaitingLink[user], heldMessageOf(r.msg, r.slackChannel, r.storedAt))
		}
	}
	a.pendingLoginMu.Unlock()

	a.pendingAccessMu.Lock()
	for user, queue := range a.pendingAccess[slackThreadKey(slackChannel, threadID)] {
		for _, r := range queue {
			if h.AwaitingAccess == nil {
				h.AwaitingAccess = make(map[string][]heldMessage)
			}
			h.AwaitingAccess[user] = append(h.AwaitingAccess[user], heldMessageOf(r.msg, r.slackChannel, r.storedAt))
		}
	}
	a.pendingAccessMu.Unlock()

	a.threadsMu.Lock()
	if st := a.threads[slackThreadKey(slackChannel, threadID)]; st != nil {
		if st.pending != nil {
			h.Interrupted = &heldTask{Task: *st.pending, StoredAt: st.pending.storedAt}
		}
		if st.workspace != nil {
			p := *st.workspace
			p.Messages = slices.Clone(p.Messages)
			h.AwaitingWorkspace = &p
		}
		for user, held := range st.workspaceConnect {
			if h.AwaitingWorkspaceReader == nil {
				h.AwaitingWorkspaceReader = make(map[string][]heldMessage)
			}
			h.AwaitingWorkspaceReader[user] = slices.Clone(held)
		}
	}
	a.threadsMu.Unlock()
	return h
}

// persistHeld writes what the adapter holds for threadID into the thread's
// row, keyed like the access policy's (slackChannel, threadID). It runs in
// the background — a store write is no reason to delay the Slack round-trip
// that changed the state — and snapshots the state inside the store's
// per-key update, so writes that finish out of order still leave the latest
// state in the row. Until restoreHeld has read the rows back, writes wait for
// it: an early write would replace a row's held state before it was read.
func (a *Adapter) persistHeld(slackChannel, threadID string) {
	if a.gw == nil || slackChannel == "" || threadID == "" {
		return
	}
	restored := a.heldRestored.Load()
	a.background(func(ctx context.Context) {
		if restored != nil {
			select {
			case <-*restored:
			case <-ctx.Done():
				return
			}
		}
		if err := a.writeHeld(ctx, slackChannel, threadID); err != nil {
			a.Logger.Warn("slack: held thread state not persisted; a restart would lose it", "thread", threadID, "error", err)
		}
	})
}

func (a *Adapter) waitHeldRestored(ctx context.Context) error {
	if restored := a.heldRestored.Load(); restored != nil {
		select {
		case <-*restored:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// writeHeld writes what the adapter holds for threadID into the thread's row
// now, with the row's inbox as it is; persistHeld runs it in the background.
func (a *Adapter) writeHeld(ctx context.Context, slackChannel, threadID string) error {
	return a.writeHeldKeeping(ctx, slackChannel, threadID, nil)
}

// writeHeldKeeping is writeHeld that keeps of the row's inbox only the
// messages keep keeps: nil keeps them all.
func (a *Adapter) writeHeldKeeping(ctx context.Context, slackChannel, threadID string, keep func(queuedMessage) bool) error {
	return a.updateHeld(ctx, slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		inbox := h.Inbox
		*h = a.heldSnapshot(slackChannel, threadID)
		h.Inbox = inbox
		if keep != nil {
			h.Inbox = slices.DeleteFunc(slices.Clone(h.Inbox), func(m queuedMessage) bool { return !keep(m) })
		}
		return true
	})
}

// restoreHeld reads back what a previous process held for each live thread:
// the parked messages and the paused prompts, minus what heldTTL expired
// meanwhile. A message parked here since the start is kept after the restored
// ones, within maxParkedPerSender. A user whose sign-in completed while
// nobody held their messages (on the previous process, or on this one before
// the read) is linked already: their messages replay now. Inboxes wait for
// restoration before draining so they see the thread's pending prompts.
func (a *Adapter) restoreHeld(ctx context.Context) {
	// However the read ends, the writes held back meanwhile go ahead after
	// it; those of restored threads bring their rows to the merged state.
	if ch := a.heldRestored.Load(); ch != nil {
		defer close(*ch)
	}
	var rows []store.KeyEntry
	for again := recoverBackoff(); ; {
		lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
		list, err := a.gw.ThreadRecords(lctx, ChannelName)
		cancel()
		if err == nil {
			rows = list
			break
		}
		a.Logger.Warn("slack: held thread state unavailable", "error", err)
		if !again(ctx) {
			a.Logger.Warn("slack: held thread state not restored; messages parked before the restart are not replayed")
			return
		}
	}

	now := time.Now()
	fresh := func(at time.Time) bool { return now.Sub(at) <= heldTTL }
	linkUsers := map[string]bool{}
	var threads, queued []store.Key
	for _, row := range rows {
		if len(row.Entry.Held) == 0 {
			continue
		}
		h, err := unmarshalHeld(row.Entry.Held)
		if err != nil {
			a.Logger.Warn("slack: held thread state unreadable, dropped", "thread", row.Key.ThreadID, "error", err)
			continue
		}
		threadID := row.Key.ThreadID
		slackChannel := row.Key.ChannelID
		belongs := func(message heldMessage) bool {
			return message.SlackChannel == slackChannel && fresh(message.StoredAt)
		}
		threads = append(threads, row.Key)
		if len(h.Inbox) > 0 {
			queued = append(queued, row.Key)
		}

		a.pendingLoginMu.Lock()
		for user, held := range h.AwaitingLink {
			var queue []*pendingLoginReq
			for _, m := range held {
				if belongs(m) {
					queue = append(queue, &pendingLoginReq{msg: m.Msg, slackChannel: m.SlackChannel, storedAt: m.StoredAt})
				}
			}
			if len(queue) == 0 {
				continue
			}
			if a.pendingLogin == nil {
				a.pendingLogin = make(map[string]map[store.Key][]*pendingLoginReq)
			}
			if a.pendingLogin[user] == nil {
				a.pendingLogin[user] = make(map[store.Key][]*pendingLoginReq)
			}
			a.pendingLogin[user][slackThreadKey(slackChannel, threadID)] = lastN(append(queue, a.pendingLogin[user][slackThreadKey(slackChannel, threadID)]...), maxParkedPerSender)
			linkUsers[user] = true
		}
		a.pendingLoginMu.Unlock()

		a.pendingAccessMu.Lock()
		for user, held := range h.AwaitingAccess {
			var queue []*pendingAccessReq
			for _, m := range held {
				if belongs(m) {
					queue = append(queue, &pendingAccessReq{msg: m.Msg, slackChannel: m.SlackChannel, storedAt: m.StoredAt})
				}
			}
			if len(queue) == 0 {
				continue
			}
			if a.pendingAccess == nil {
				a.pendingAccess = make(map[store.Key]map[string][]*pendingAccessReq)
			}
			if a.pendingAccess[slackThreadKey(slackChannel, threadID)] == nil {
				a.pendingAccess[slackThreadKey(slackChannel, threadID)] = make(map[string][]*pendingAccessReq)
			}
			a.pendingAccess[slackThreadKey(slackChannel, threadID)][user] = lastN(append(queue, a.pendingAccess[slackThreadKey(slackChannel, threadID)][user]...), maxParkedPerSender)
		}
		a.pendingAccessMu.Unlock()

		if h.AwaitingWorkspace != nil && h.AwaitingWorkspace.SlackChannel == slackChannel && fresh(h.AwaitingWorkspace.StoredAt) && len(h.AwaitingWorkspace.Messages) > 0 {
			p := h.AwaitingWorkspace
			a.withThread(row.Key.ChannelID, threadID, func(st *threadState) {
				if st.workspace == nil {
					st.workspace = p
				}
			})
		}

		for user, held := range h.AwaitingWorkspaceReader {
			held = slices.DeleteFunc(slices.Clone(held), func(m heldMessage) bool { return !belongs(m) })
			if len(held) == 0 {
				continue
			}
			a.withThread(row.Key.ChannelID, threadID, func(st *threadState) {
				if st.workspaceConnect == nil {
					st.workspaceConnect = make(map[string][]heldMessage)
				}
				st.workspaceConnect[user] = lastN(append(held, st.workspaceConnect[user]...), maxParkedPerSender)
			})
		}

		if h.Interrupted != nil && h.Interrupted.Task.Channel == slackChannel && fresh(h.Interrupted.StoredAt) {
			task := h.Interrupted.Task
			task.storedAt = h.Interrupted.StoredAt
			a.withThread(row.Key.ChannelID, threadID, func(st *threadState) {
				if st.pending == nil {
					st.pending = &task
				}
			})
		}
	}

	for _, k := range threads {
		a.persistHeld(k.ChannelID, k.ThreadID)
	}
	if len(threads) > 0 {
		a.Logger.Info("slack: held thread state restored", "threads", len(threads), "queued_threads", len(queued))
	}
	for _, key := range queued {
		a.kickInbox(key.ChannelID, key.ThreadID)
	}

	if a.OBO == nil {
		return
	}
	for user := range linkUsers {
		if _, err := a.OBO.TokenFor(ctx, user); err == nil {
			a.OnUserLinked(ctx, user, "")
		}
	}
}

// lastN keeps the last n elements of s.
func lastN[T any](s []T, n int) []T {
	if len(s) > n {
		return s[len(s)-n:]
	}
	return s
}
