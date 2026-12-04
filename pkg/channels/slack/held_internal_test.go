package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestInterruptedTask_ExpiredReadsAsNone(t *testing.T) {
	a := &Adapter{}
	a.gw = newMemoryRecorder()
	storeTask(t, a, "t-old", &interruptedTask{TaskID: "old"})
	backdateTask(t, a, "", "t-old", time.Now().Add(-heldTTL-time.Minute))
	storeTask(t, a, "t-new", &interruptedTask{TaskID: "new"})

	require.False(t, a.hasInterruptedTask(t.Context(), "", "t-old"), "an expired interrupted task reads as none")
	require.True(t, a.hasInterruptedTask(t.Context(), "", "t-new"))
}

// parkAccess parks a newcomer's message in thread t1 of C1 and returns what
// parkUntilAllowed reported.
func parkAccess(t *testing.T, a *Adapter, user, id, text string) (first, dropped bool) {
	t.Helper()
	parking, err := a.parkUntilAllowed(t.Context(), channels.InboundMessage{ThreadID: "t1", MessageID: id, Text: text}, "C1", user)
	require.NoError(t, err)
	return parking.PromptNeeded, parking.Dropped
}

// backdateParked moves every message parked in thread t1 of C1 to at.
func backdateParked(t *testing.T, a *Adapter, at time.Time) {
	t.Helper()
	require.NoError(t, a.updateHeld(t.Context(), "C1", "t1", func(_ store.Entry, _ bool, h *heldState) bool {
		for _, parked := range []parkedBySender{h.AwaitingLink, h.AwaitingAccess} {
			for _, held := range parked {
				for i := range held {
					held[i].StoredAt = at
				}
			}
		}
		return true
	}))
}

// The expiry pass drops parked messages older than heldTTL from the row and
// leaves the fresh ones.
func TestReconcileHeldState_DropsExpiredParkedMessages(t *testing.T) {
	a, _ := newTestAdapter(t)
	parkAccess(t, a, "U-old", "1.1", "old")
	_, err := a.parkForAccountLink(t.Context(), channels.InboundMessage{ThreadID: "t1", MessageID: "1.2", Text: "old"}, "C1", "U-link")
	require.NoError(t, err)
	backdateParked(t, a, time.Now().Add(-heldTTL-time.Minute))
	parkAccess(t, a, "U-new", "1.3", "new")

	a.reconcileHeldState(t.Context(), time.Now())

	h, err := a.readHeld(t.Context(), "C1", "t1")
	require.NoError(t, err)
	require.Empty(t, h.AwaitingLink, "an expired message parked for sign-in is dropped")
	require.NotContains(t, h.AwaitingAccess, "U-old", "an expired message parked for consent is dropped")
	require.Len(t, h.AwaitingAccess["U-new"], 1)
}

// A sender with fresh parked input has one consent prompt per thread.
func TestParkUntilAllowed_PromptsOncePerSender(t *testing.T) {
	a, _ := newTestAdapter(t)
	first, _ := parkAccess(t, a, "U1", "1.1", "m1")
	require.True(t, first, "first parked request for a (thread, user) is new")

	second, _ := parkAccess(t, a, "U1", "1.2", "m2")
	require.False(t, second, "a repeat before approval must not re-prompt")

	other, _ := parkAccess(t, a, "U2", "1.3", "m3")
	require.True(t, other, "a different user in the same thread is prompted independently")

	backdateParked(t, a, time.Now().Add(-heldTTL-time.Minute))
	again, _ := parkAccess(t, a, "U1", "1.4", "m4")
	require.True(t, again, "a newcomer whose parked messages expired is prompted again")
}

// The row keeps every message a newcomer sends before the grant, in order,
// bounded by maxParkedMessages (oldest dropped), and once each.
func TestParkUntilAllowed_QueueOrderAndCap(t *testing.T) {
	a, _ := newTestAdapter(t)
	for i := 1; i <= maxParkedMessages+2; i++ {
		_, dropped := parkAccess(t, a, "U1", fmt.Sprintf("1.%d", i), fmt.Sprintf("m%d", i))
		require.Equal(t, i > maxParkedMessages, dropped, "an eviction is reported exactly when the cap overflows (message %d)", i)
	}
	_, dropped := parkAccess(t, a, "U1", "1.7", "m7")
	require.False(t, dropped, "a message parked again is not parked twice")

	got, err := a.takeMessagesAwaitingThreadAccess(t.Context(), "C1", "t1", "U1", "")
	require.NoError(t, err)
	var texts []string
	for _, m := range got {
		texts = append(texts, m.Msg.Text)
	}
	require.Equal(t, []string{"m3", "m4", "m5", "m6", "m7"}, texts, "oldest dropped past the cap, order preserved")
	again, err := a.takeMessagesAwaitingThreadAccess(t.Context(), "C1", "t1", "U1", "")
	require.NoError(t, err)
	require.Empty(t, again, "take clears the queue")
}

// Parking a message the inbox handed to dispatch takes it out of the inbox in
// the same write, so the row never holds it twice.
func TestParkUntilAllowed_TakesTheMessageOutOfTheInbox(t *testing.T) {
	a, _ := newTestAdapter(t)
	msg := channels.InboundMessage{Channel: ChannelName, ChannelID: "C1", ThreadID: "t1", MessageID: "1.1", SenderID: "U1", Text: "m1"}
	require.NoError(t, a.updateHeld(t.Context(), "C1", "t1", func(_ store.Entry, _ bool, h *heldState) bool {
		h.Inbox = []queuedMessage{{heldMessage: heldMessageOf(msg, "C1", time.Now())}}
		return true
	}))
	_, err := a.parkUntilAllowed(t.Context(), msg, "C1", "U1")
	require.NoError(t, err)
	h, err := a.readHeld(t.Context(), "C1", "t1")
	require.NoError(t, err)
	require.Empty(t, h.Inbox)
	require.Len(t, h.AwaitingAccess["U1"], 1)
}

// A take drops entries older than heldTTL, so a decision made long after the
// message was parked does not run a stale question.
func TestTakeMessagesAwaitingThreadAccess_DropsExpiredEntries(t *testing.T) {
	a, _ := newTestAdapter(t)
	parkAccess(t, a, "U1", "1.1", "stale")
	backdateParked(t, a, time.Now().Add(-heldTTL-time.Minute))
	parkAccess(t, a, "U1", "1.2", "fresh")

	got, err := a.takeMessagesAwaitingThreadAccess(t.Context(), "C1", "t1", "U1", "")
	require.NoError(t, err)
	require.Len(t, got, 1)
	require.Equal(t, "fresh", got[0].Msg.Text, "the expired entry is dropped, the fresh one survives")
}

// inboxHarness is a started adapter on a memory recorder whose thread
// 100.000 in C1 is bound to an agent, and the ephemerals it posts.
type inboxHarness struct {
	adapter *Adapter
	gw      *fakeGateway

	mu         sync.Mutex
	ephemerals []map[string]any
}

func newInboxHarness(t *testing.T) *inboxHarness {
	t.Helper()
	h := &inboxHarness{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.postEphemeral" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			h.mu.Lock()
			h.ephemerals = append(h.ephemerals, body)
			h.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1.2"})
	}))
	t.Cleanup(srv.Close)
	h.gw = &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	h.adapter = &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		DefaultAgent: "worker",
		Logger:       slog.New(slog.DiscardHandler),
	}
	require.NoError(t, h.adapter.Start(t.Context(), h.gw))
	t.Cleanup(func() { _ = h.adapter.Stop(context.Background()) })
	require.NoError(t, h.adapter.bindThreadAgent(t.Context(), "C1", "100.000", "worker"))
	return h
}

// queue writes messages into the thread's inbox in the row.
func (h *inboxHarness) queue(t *testing.T, messages ...queuedMessage) {
	t.Helper()
	held, err := heldState{Inbox: messages}.marshal()
	require.NoError(t, err)
	require.NoError(t, h.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "100.000", func(e *store.Entry, _ bool) bool {
		e.Held = held
		return true
	}))
}

func (h *inboxHarness) inboxEmpty(t *testing.T) bool {
	row, _, err := h.gw.ThreadRecord(t.Context(), ChannelName, "C1", "100.000")
	return err == nil && len(h.adapter.heldOf("100.000", row.Held).Inbox) == 0
}

func (h *inboxHarness) sentEphemerals() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.ephemerals)
}

func queuedAt(text, ts string, at time.Time) queuedMessage {
	msg := channels.InboundMessage{Channel: ChannelName, ChannelID: "C1", ThreadID: "100.000", MessageID: ts, Text: text, SenderID: "U1"}
	return queuedMessage{heldMessage: heldMessageOf(msg, "C1", at)}
}

// A message that waited in a thread's inbox longer than heldTTL is not run
// when a new process reads the inbox back, and its sender is told; the fresh
// one beside it runs, and both leave the row.
func TestRecoverTurns_ExpiredQueuedMessageIsNotRun(t *testing.T) {
	h := newInboxHarness(t)
	h.queue(t,
		queuedAt("stale", "100.001", time.Now().Add(-heldTTL-time.Minute)),
		queuedAt("fresh", "100.002", time.Now()),
	)

	h.adapter.Open()

	require.Eventually(t, func() bool { return h.gw.sendCount() > 0 }, flowWait, 10*time.Millisecond)
	require.Never(t, func() bool { return h.gw.sendCount() > 1 }, 300*time.Millisecond, 10*time.Millisecond,
		"the expired message is not run")
	require.Equal(t, "fresh", h.gw.sentMessages()[0].Text)
	require.Eventually(t, func() bool { return h.inboxEmpty(t) }, flowWait, 10*time.Millisecond, "both leave the row")
	ephemerals := h.sentEphemerals()
	require.Len(t, ephemerals, 1, "the sender of the expired message is told, once")
	require.Equal(t, "U1", ephemerals[0]["user"])
	require.Equal(t, queueExpiredNotice, ephemerals[0]["text"])
}

// A message that waits behind a prompt nobody answers expires on time: its
// sender is told when it has waited heldTTL, with no further event in the
// thread, and it leaves the row without running.
func TestQueue_MessageBehindAnUnansweredPromptExpiresOnTime(t *testing.T) {
	h := newInboxHarness(t)
	const expiresIn = 300 * time.Millisecond
	h.queue(t, queuedAt("before the prompt", "100.001", time.Now().Add(-heldTTL+expiresIn)))
	storeTask(t, h.adapter, "100.000", &interruptedTask{TaskID: "task-1", AgentRef: "worker", Channel: "C1", ChannelID: "C1"})

	h.adapter.kickInbox("C1", "100.000")

	require.Eventually(t, func() bool { return len(h.sentEphemerals()) == 1 }, flowWait+expiresIn, 10*time.Millisecond,
		"the sender is told once the message expired")
	require.Equal(t, queueExpiredNotice, h.sentEphemerals()[0]["text"])
	require.Eventually(t, func() bool { return h.inboxEmpty(t) }, flowWait, 10*time.Millisecond, "it leaves the row")
	require.Zero(t, h.gw.sendCount(), "it does not run")
}

func TestIsBareAuthUtterance(t *testing.T) {
	bare := []string{
		"login",
		"Login",
		"log in",
		"Sign In",
		"signin",
		"connect",
		"/login",
		"login!",
		"  sign in.  ",
		"<@BOT123> login",
	}
	for _, text := range bare {
		require.True(t, isBareAuthUtterance(text), "expected bare auth utterance: %q", text)
	}
	replayable := []string{
		"login to grafana is broken",
		"why does login fail",
		"connect the dots",
		"can you sign in to the cluster registry",
		"",
	}
	for _, text := range replayable {
		require.False(t, isBareAuthUtterance(text), "expected replayable message: %q", text)
	}
}
