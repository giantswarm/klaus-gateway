package slack

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

func heldStores(t *testing.T) map[string]func(t *testing.T) store.Store {
	t.Helper()
	return map[string]func(t *testing.T) store.Store{
		"memory": func(*testing.T) store.Store { return memory.New() },
		"valkey": func(t *testing.T) store.Store { return newValkeyStore(t, miniredis.RunT(t).Addr()) },
	}
}

func newHeldAdapter(t *testing.T, routes store.Store) *Adapter {
	t.Helper()
	a, _ := newTestAdapter(t)
	a.gw = &channels.Facade{Routes: routes, ThreadTTL: channels.DefaultThreadTTL}
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "T1", func(e *store.Entry, _ bool) bool {
		e.Initiator, e.AgentRef = "U1", "test-agent"
		return true
	}))
	return a
}

func parkedMessage(sender, ts string) heldMessage {
	return heldMessageOf(channels.InboundMessage{SenderID: sender, MessageID: ts, ThreadID: "T1", ChannelID: "C1"}, "C1", time.Now())
}

// Two writers changing different sections of a thread's held state both
// land: neither rewrites what the other wrote.
func TestUpdateHeld_KeepsTheSectionsItDoesNotChange(t *testing.T) {
	for name, newStore := range heldStores(t) {
		t.Run(name, func(t *testing.T) {
			a := newHeldAdapter(t, newStore(t))
			ctx := t.Context()

			require.NoError(t, a.updateHeld(ctx, "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
				h.AwaitingAccess = parkedBySender{"U2": {parkedMessage("U2", "100.1")}}
				return true
			}))
			require.NoError(t, a.updateHeld(ctx, "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
				h.Inbox = append(h.Inbox, queuedMessage{heldMessage: parkedMessage("U1", "100.2")})
				return true
			}))

			h, err := a.readHeld(ctx, "C1", "T1")
			require.NoError(t, err)
			require.Len(t, h.AwaitingAccess["U2"], 1)
			require.Len(t, h.Inbox, 1)
		})
	}
}

// A change that leaves the held state as it was writes nothing, so the row's
// lifetime is not refreshed by a no-op.
func TestUpdateHeld_UnchangedStateWritesNothing(t *testing.T) {
	routes := memory.New()
	a := newHeldAdapter(t, routes)
	ctx := t.Context()
	before, _, err := routes.Get(ctx, slackThreadKey("C1", "T1"))
	require.NoError(t, err)

	require.NoError(t, a.updateHeld(ctx, "C1", "T1", func(store.Entry, bool, *heldState) bool { return true }))

	after, _, err := routes.Get(ctx, slackThreadKey("C1", "T1"))
	require.NoError(t, err)
	require.Equal(t, before.LastSeen, after.LastSeen)
}

func TestApproveThreadAccess_PersistsPermissionWithoutHeldInput(t *testing.T) {
	for name, newStore := range heldStores(t) {
		t.Run(name, func(t *testing.T) {
			adapter := newHeldAdapter(t, newStore(t))

			queued, err := adapter.approveThreadAccess(t.Context(), "C1", "T1", "U2", "U1")

			require.NoError(t, err)
			require.False(t, queued)
			require.True(t, adapter.accessPolicy().Allowed(t.Context(), "C1", "T1", "U2"))
			entry, found, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
			require.NoError(t, err)
			require.True(t, found)
			require.Empty(t, entry.Held)
		})
	}
}

func TestApproveThreadAccess_RetryRechecksInitiator(t *testing.T) {
	routes := storetest.NewConflictOnceStore(memory.New())
	adapter := newHeldAdapter(t, routes)
	_, err := adapter.parkUntilAllowed(t.Context(), parkedMessage("U2", "100.1").Msg, "C1", "U2")
	require.NoError(t, err)
	routes.Arm(func(entry *store.Entry, _ bool) bool {
		entry.Initiator = "U3"
		return true
	})

	queued, err := adapter.approveThreadAccess(t.Context(), "C1", "T1", "U2", "U1")

	require.ErrorIs(t, err, errAccessDecisionExpired)
	require.NotErrorIs(t, err, errHeldUnavailable)
	require.False(t, queued)
	require.False(t, adapter.accessPolicy().Allowed(t.Context(), "C1", "T1", "U2"))
	held, err := adapter.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Len(t, held.AwaitingAccess["U2"], 1)
	require.Empty(t, held.Inbox)
}

func TestUpdateThreadState_FailedMutationPreservesWholeRow(t *testing.T) {
	for name, newStore := range heldStores(t) {
		for _, failure := range []string{"mutation", "encoding"} {
			t.Run(name+"/"+failure, func(t *testing.T) {
				adapter := newHeldAdapter(t, newStore(t))
				before, _, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
				require.NoError(t, err)
				mutationErr := errors.New("mutation refused")

				err = adapter.updateThreadState(t.Context(), "C1", "T1", func(entry *store.Entry, _ bool, held *heldState) (threadStateChange, error) {
					grantThreadAccess(entry, "U2")
					entry.MutedAt = "100.2"
					if failure == "mutation" {
						return threadStateUnchanged, mutationErr
					}
					held.Interrupted = &heldTask{Task: interruptedTask{Prompt: &channels.HitlPrompt{Args: map[string]any{"unencodable": make(chan struct{})}}}}
					return threadRecordChanged, nil
				})

				if failure == "mutation" {
					require.ErrorIs(t, err, mutationErr)
					require.NotErrorIs(t, err, errHeldUnavailable)
				} else {
					require.ErrorIs(t, err, errHeldUnavailable)
				}
				after, found, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
				require.NoError(t, err)
				require.True(t, found)
				require.Equal(t, before, after)
			})
		}
	}
}

// A write that loses its compare-and-set to another process's runs again on
// what that process left: the other process's parked message stays.
func TestUpdateHeld_RetryKeepsTheOtherWritersChange(t *testing.T) {
	routes := storetest.NewConflictOnceStore(memory.New())
	a := newHeldAdapter(t, routes)
	ctx := t.Context()
	routes.Arm(func(e *store.Entry, _ bool) bool {
		h := heldState{AwaitingLink: parkedBySender{"U3": {parkedMessage("U3", "100.3")}}}
		e.Held, _ = h.marshal()
		return true
	})

	require.NoError(t, a.updateHeld(ctx, "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
		h.Inbox = append(h.Inbox, queuedMessage{heldMessage: parkedMessage("U1", "100.4")})
		return true
	}))

	h, err := a.readHeld(ctx, "C1", "T1")
	require.NoError(t, err)
	require.Len(t, h.AwaitingLink["U3"], 1)
	require.Len(t, h.Inbox, 1)
}

// What a change reports comes from the attempt that was written: a message
// another process queued meanwhile makes this one's append a duplicate.
func TestAppendQueued_RetryReportsTheWrittenAttempt(t *testing.T) {
	routes := storetest.NewConflictOnceStore(memory.New())
	a := newHeldAdapter(t, routes)
	msg := channels.InboundMessage{SenderID: "U1", MessageID: "100.5", ThreadID: "T1", ChannelID: "C1"}
	routes.Arm(func(e *store.Entry, _ bool) bool {
		h := heldState{Inbox: []queuedMessage{{heldMessage: heldMessageOf(msg, "C1", time.Now())}}}
		e.Held, _ = h.marshal()
		return true
	})

	require.Equal(t, queueDuplicate, a.appendQueued(t.Context(), msg, "C1", "Ev1"))
}

// storeTask stores task in threadID's row, giving an adapter built without a
// gateway one with an in-memory store.
func storeTask(t testing.TB, a *Adapter, threadID string, task *interruptedTask) {
	t.Helper()
	if a.gw == nil {
		a.gw = newMemoryRecorder()
	}
	require.NoError(t, a.storeInterruptedTask(t.Context(), threadID, task))
}

func takeTask(t testing.TB, a *Adapter, slackChannel, threadID string) *interruptedTask {
	t.Helper()
	task, err := a.takeInterruptedTask(t.Context(), slackChannel, threadID, "", "")
	require.NoError(t, err)
	return task
}

func backdateTask(t testing.TB, a *Adapter, slackChannel, threadID string, at time.Time) {
	t.Helper()
	require.NoError(t, a.updateHeld(t.Context(), slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		h.Interrupted.StoredAt = at
		return true
	}))
}

func TestWorkspacePrompt_MovesEveryMessageToInboxAcrossReplicas(t *testing.T) {
	routes := memory.New()
	a := newHeldAdapter(t, routes)
	b := newHeldAdapter(t, routes)
	a.bgStopped, b.bgStopped = true, true
	ctx := t.Context()
	opened := time.Now()
	p := &workspacePrompt{Initiator: "U1", SlackChannel: "C1", StoredAt: opened, Messages: []heldMessage{parkedMessage("U1", "100.1"), parkedMessage("U1", "100.2")}}
	require.NoError(t, a.openWorkspacePrompt(ctx, "T1", p))

	open, err := b.peekWorkspacePrompt(ctx, "C1", "T1")
	require.NoError(t, err)
	require.Len(t, open.Messages, 2)
	queued, err := b.queueWorkspaceMessages(ctx, "T1", open, &store.WorkspaceChoice{Name: "platform"})
	require.NoError(t, err)
	require.True(t, queued)
	queued, err = a.queueWorkspaceMessages(ctx, "T1", p, &store.WorkspaceChoice{None: true})
	require.NoError(t, err)
	require.False(t, queued)
	held, err := a.readHeld(ctx, "C1", "T1")
	require.NoError(t, err)
	require.Nil(t, held.AwaitingWorkspace)
	require.Len(t, held.Inbox, 2)
	require.Equal(t, "100.1", held.Inbox[0].Msg.MessageID)
	require.Equal(t, "platform", held.Inbox[0].Msg.Workspace.Name)
	require.True(t, held.Inbox[0].Msg.WorkspaceGrant.IsZero())
	require.Equal(t, "100.2", held.Inbox[1].Msg.MessageID)
	require.Nil(t, held.Inbox[1].Msg.Workspace)
}

// The messages held behind a workspace choice go to the thread's inbox once
// the choice is made, in their order, and the choice closes; another choice
// is left alone.
func TestHeldState_QueueWorkspaceChoice(t *testing.T) {
	p := &workspacePrompt{StoredAt: time.Now(), Messages: []heldMessage{parkedMessage("U1", "100.2"), parkedMessage("U2", "100.3")}}
	other := &workspacePrompt{StoredAt: p.StoredAt.Add(time.Second)}
	h := heldState{AwaitingWorkspace: p, Inbox: []queuedMessage{{heldMessage: parkedMessage("U3", "100.1")}}}

	require.False(t, h.queueWorkspaceMessages(other))
	require.NotNil(t, h.AwaitingWorkspace)

	require.True(t, h.queueWorkspaceMessages(p))
	require.Nil(t, h.AwaitingWorkspace)
	ids := []string{}
	for _, m := range h.Inbox {
		ids = append(ids, m.Msg.MessageID)
	}
	require.Equal(t, []string{"100.2", "100.3", "100.1"}, ids)
}

func TestWorkspaceAccess_QueuesParkedMessagesBeforeTrigger(t *testing.T) {
	for name, newStore := range heldStores(t) {
		t.Run(name, func(t *testing.T) {
			a := newHeldAdapter(t, newStore(t))
			a.bgStopped = true
			ctx := t.Context()
			first, second, trigger := parkedMessage("U2", "100.1"), parkedMessage("U2", "100.2"), parkedMessage("U2", "100.3")
			trigger.StoredAt = time.Now().Add(-heldTTL + time.Minute)
			require.NoError(t, a.updateHeld(ctx, "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
				h.AwaitingWorkspaceAccess = parkedBySender{"U2": {first, second}}
				h.Inbox = []queuedMessage{{heldMessage: trigger, EventID: "Ev3"}, {heldMessage: parkedMessage("U1", "100.4")}}
				return true
			}))
			handled, err := a.queueWorkspaceAccessMessages(ctx, trigger.Msg, "C1", "U2")
			require.True(t, handled)
			require.ErrorIs(t, err, errInputMoved)
			h, err := a.readHeld(ctx, "C1", "T1")
			require.NoError(t, err)
			require.Empty(t, h.AwaitingWorkspaceAccess)
			require.Len(t, h.Inbox, 4)
			for index, messageID := range []string{"100.1", "100.2", "100.3", "100.4"} {
				require.Equal(t, messageID, h.Inbox[index].Msg.MessageID)
			}
			require.Equal(t, "Ev3", h.Inbox[2].EventID)
			require.WithinDuration(t, trigger.StoredAt, h.Inbox[2].StoredAt, time.Nanosecond)
			handled, err = a.queueWorkspaceAccessMessages(ctx, trigger.Msg, "C1", "U2")
			require.NoError(t, err)
			require.False(t, handled)
		})
	}
}

func TestUpdateHeld_UnreadableStateRemainsUnchanged(t *testing.T) {
	a := newHeldAdapter(t, memory.New())
	raw := json.RawMessage(`{"pending":{"stored_at":"invalid-time"}}`)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "T1", func(entry *store.Entry, _ bool) bool {
		entry.Held = raw
		return true
	}))
	_, err := a.readHeld(t.Context(), "C1", "T1")
	require.ErrorIs(t, err, errHeldUnavailable)
	called := false
	err = a.updateHeld(t.Context(), "C1", "T1", func(store.Entry, bool, *heldState) bool {
		called = true
		return true
	})
	require.ErrorIs(t, err, errHeldUnavailable)
	require.False(t, called)
	entry, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
	require.NoError(t, err)
	require.JSONEq(t, string(raw), string(entry.Held))
}

func TestWorkspaceAccess_FailedMoveKeepsBothQueues(t *testing.T) {
	a := newHeldAdapter(t, memory.New())
	a.bgStopped = true
	trigger := parkedMessage("U2", "100.2")
	require.NoError(t, a.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
		h.AwaitingWorkspaceAccess = parkedBySender{"U2": {parkedMessage("U2", "100.1")}}
		h.Inbox = []queuedMessage{{heldMessage: trigger}}
		return true
	}))
	gateway := &switchableInbox{Gateway: a.gw}
	a.gw = gateway
	gateway.fail.Store(true)
	handled, err := a.queueWorkspaceAccessMessages(t.Context(), trigger.Msg, "C1", "U2")
	require.True(t, handled)
	require.ErrorIs(t, err, errHeldUnavailable)
	h, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Len(t, h.AwaitingWorkspaceAccess["U2"], 1)
	require.Len(t, h.Inbox, 1)
}

func TestWorkspaceAccess_DropsExpiredMessages(t *testing.T) {
	a := newHeldAdapter(t, memory.New())
	a.bgStopped = true
	expired := parkedMessage("U2", "100.1")
	expired.StoredAt = time.Now().Add(-heldTTL - time.Minute)
	require.NoError(t, a.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
		h.AwaitingWorkspaceAccess = parkedBySender{"U2": {expired}}
		return true
	}))
	handled, err := a.queueWorkspaceAccessMessages(t.Context(), parkedMessage("U2", "100.2").Msg, "C1", "U2")
	require.NoError(t, err)
	require.False(t, handled)
	h, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Empty(t, h.AwaitingWorkspaceAccess)
	require.Empty(t, h.Inbox)
}

func TestDefaultWorkspace_DenialReportsEveryHeldMessage(t *testing.T) {
	a, server := newTestAdapter(t)
	a.bgStopped = true
	first, second := parkedMessage("U1", "100.1"), parkedMessage("U2", "100.2")
	first.Msg.Text, second.Msg.Text = "first input", "second input"
	prompt := &workspacePrompt{
		Initiator: "U1", SlackChannel: "C1", StoredAt: time.Now(), Default: "platform",
		Messages: []heldMessage{first, second},
	}
	require.NoError(t, a.openWorkspacePrompt(t.Context(), "T1", prompt))
	a.chooseWorkspace(t.Context(), "T1", prompt, "platform")
	server.mu.Lock()
	defer server.mu.Unlock()
	require.Len(t, server.ephemeralTexts, 2)
	require.Contains(t, server.ephemeralTexts[0], "first input")
	require.Contains(t, server.ephemeralTexts[1], "second input")
	require.Contains(t, server.ephemeralTexts[1], "The agent's default workspace could not be used.")
}

func TestReconcileHeldState_KeepsTaskWhileThreadIsRunning(t *testing.T) {
	a := newHeldAdapter(t, memory.New())
	a.bgStopped = true
	storeTask(t, a, "T1", &interruptedTask{TaskID: "task-1", Channel: "C1", ChannelID: "C1"})
	backdateTask(t, a, "C1", "T1", time.Now().Add(-heldTTL-time.Minute))
	require.True(t, a.acquireThread(t.Context(), "C1", "T1"))
	a.reconcileHeldState(t.Context(), time.Now())
	held, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.NotNil(t, held.Interrupted)
	a.releaseThread("C1", "T1")
	a.reconcileHeldState(t.Context(), time.Now())
	held, err = a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Nil(t, held.Interrupted)
}
