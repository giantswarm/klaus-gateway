package slack

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestAccountLinkNudgeLifetime(t *testing.T) {
	now := time.Now()
	prompt := accountLinkPrompt{PromptID: "P1", ExpiresAt: now.Add(heldTTL), NudgedAt: now}
	require.False(t, shouldPostAccountLinkPrompt(prompt, now))
	require.True(t, shouldPostAccountLinkPrompt(prompt, now.Add(signInNudgeTTL)))
	prompt.Ephemeral = true
	require.True(t, shouldPostAccountLinkPrompt(prompt, now.Add(signInReissueAfter)))
	prompt.Linked = true
	require.True(t, shouldPostAccountLinkPrompt(prompt, now))
}

func TestAccountLinkPromptPrivacyAndSharedNotice(t *testing.T) {
	a, sink := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	a.postSignIn(t.Context(), "C1", "T1", "U2", false, signInForMessage)
	require.EqualValues(t, 1, sink.posts.Load())
	require.EqualValues(t, 2, sink.dms.Load())
	held, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, []string{"U1", "U2"}, held.AccountLinkNotice.Waiting)
	sink.mu.Lock()
	bodies := strings.Join(sink.postBodies, "\n")
	sink.mu.Unlock()
	require.NotContains(t, bodies, "example.test/link")
	a.reconcileLinkedAccountPrompts(t.Context(), "U1")
	held, err = a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, []string{"U2"}, held.AccountLinkNotice.Waiting)
	require.Equal(t, []string{"U1"}, held.AccountLinkNotice.SignedIn)
	before := sink.updates.Load()
	a.reconcileLinkedAccountPrompts(t.Context(), "U1")
	require.Equal(t, before, sink.updates.Load())
	entry, found, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
	require.NoError(t, err)
	require.True(t, found)
	require.Empty(t, entry.Initiator)
}

func TestAccountLinkCallbackOnAnotherReplica(t *testing.T) {
	a, b, _, _ := newReplicaPair(t, "test-secret")
	locker := &memLocker{}
	a.Locker, b.Locker = locker, locker
	server, sink := newIxSlackServer(t)
	a.APIBase, b.APIBase = server.URL, server.URL
	a.OBO = deadLinkOBO{}
	b.OBO = linkedOBO{user: "U1", token: "human-token"}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.NotEmpty(t, held.AccountLinkPrompts["U1"].Card.Timestamp)
	require.NoError(t, a.Stop(context.WithoutCancel(t.Context())))
	b.reconcileLinkedAccountPrompts(t.Context(), "U1")
	held, err = b.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	prompt := held.AccountLinkPrompts["U1"]
	require.True(t, prompt.Linked)
	require.Equal(t, prompt.Revision, prompt.DeliveredRevision)
	require.Contains(t, sink.updateTexts(), signedInNotice)
}

func TestAccountLinkRewriteRetriesAfterRestart(t *testing.T) {
	a, _ := newTestAdapter(t)
	b, _ := newTestAdapter(t)
	b.gw = a.gw
	var mutex sync.Mutex
	fail := true
	updates := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "chat.update") {
			mutex.Lock()
			updates++
			failed := fail
			mutex.Unlock()
			if failed {
				_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
				return
			}
		}
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1234.5678"}`))
	}))
	t.Cleanup(server.Close)
	a.APIBase, b.APIBase = server.URL, server.URL
	a.OBO = deadLinkOBO{}
	b.OBO = linkedOBO{user: "U1", token: "human-token"}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	b.reconcileLinkedAccountPrompts(t.Context(), "U1")
	held, err := b.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.NotEqual(t, held.AccountLinkPrompts["U1"].Revision, held.AccountLinkPrompts["U1"].DeliveredRevision)
	mutex.Lock()
	fail = false
	mutex.Unlock()
	b.kickQueuedInboxes(t.Context())
	held, err = b.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.Equal(t, held.AccountLinkPrompts["U1"].Revision, held.AccountLinkPrompts["U1"].DeliveredRevision)
	mutex.Lock()
	require.Equal(t, 2, updates)
	mutex.Unlock()
}

func TestAccountLinkOldClickCannotReplaceNewPrompt(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	oldID := held.AccountLinkPrompts["U1"].PromptID
	a.postSignIn(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	var calls int
	response := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { calls++; w.WriteHeader(http.StatusOK) }))
	t.Cleanup(response.Close)
	a.recordSignInClick(t.Context(), "C1", "U1", encodeSignInValue("T1", oldID), response.URL)
	a.reconcileLinkedAccountPrompts(t.Context(), "U1")
	require.Zero(t, calls)
	held, err = a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	encoded, err := json.Marshal(held)
	require.NoError(t, err)
	require.NotContains(t, string(encoded), response.URL)
	require.NotContains(t, string(encoded), "example.test/link")
}

func TestAccountLinkExpiryAndUnreadableRows(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	require.NoError(t, a.updateHeld(t.Context(), "D1", "T1", func(_ store.Entry, _ bool, h *heldState) bool {
		prompt := h.AccountLinkPrompts["U1"]
		prompt.ExpiresAt = time.Now().Add(-time.Second)
		h.AccountLinkPrompts["U1"] = prompt
		return true
	}))
	a.reconcileHeldState(t.Context(), time.Now())
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.Empty(t, held.AccountLinkPrompts)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "D1", "T1", func(entry *store.Entry, _ bool) bool { entry.Held = []byte("invalid"); return true }))
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	entry, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "D1", "T1")
	require.NoError(t, err)
	require.Equal(t, []byte("invalid"), []byte(entry.Held))
}

func TestAccountLinkCallbackDoesNotBlockOnSlack(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(func() { close(release); server.Close() })
	a.APIBase = server.URL
	returned := make(chan struct{})
	go func() { a.OnUserLinked(t.Context(), "U1", ""); close(returned) }()
	select {
	case <-returned:
	case <-time.After(flowWait):
		t.Fatal("link callback blocked")
	}
	select {
	case <-entered:
	case <-time.After(flowWait):
		t.Fatal("prompt rewrite did not start")
	}
}

func TestAccountLinkConcurrentReplicasOnValkey(t *testing.T) {
	server := miniredis.RunT(t)
	a, sink := newTestAdapter(t)
	b, _ := newTestAdapter(t)
	b.APIBase = a.APIBase
	firstStore := newValkeyStore(t, server.Addr())
	secondStore := newValkeyStore(t, server.Addr())
	a.gw = &channels.Facade{Routes: firstStore}
	b.gw = &channels.Facade{Routes: secondStore}
	a.Locker, b.Locker = firstStore.Locker(), secondStore.Locker()
	a.OBO, b.OBO = deadLinkOBO{}, deadLinkOBO{}
	var requests sync.WaitGroup
	for _, adapter := range []*Adapter{a, b} {
		requests.Go(func() { adapter.maybePostSignIn(t.Context(), "C1", "T1", "U1", signInForMessage) })
	}
	requests.Wait()
	require.EqualValues(t, 1, sink.posts.Load())
	require.EqualValues(t, 1, sink.dms.Load())
	require.EqualValues(t, 1, sink.ephemerals.Load())
	require.NoError(t, a.Stop(context.WithoutCancel(t.Context())))
	b.OBO = linkedOBO{user: "U1", token: "human-token"}
	b.kickQueuedInboxes(t.Context())
	held, err := b.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Empty(t, held.AccountLinkNotice.Waiting)
	require.Equal(t, []string{"U1"}, held.AccountLinkNotice.SignedIn)
	prompt := held.AccountLinkPrompts["U1"]
	require.True(t, prompt.Linked)
	require.Equal(t, prompt.Revision, prompt.DeliveredRevision)
	require.NoError(t, b.gw.UpdateThreadRecord(t.Context(), ChannelName, "C2", "T1", func(entry *store.Entry, _ bool) bool { entry.Held = []byte(`{"inbox":[]}`); return true }))
	b.OBO = deadLinkOBO{}
	b.postSignIn(t.Context(), "C2", "T1", "U1", false, signInForMessage)
	other, err := b.readHeld(t.Context(), "C2", "T1")
	require.NoError(t, err)
	require.False(t, other.AccountLinkPrompts["U1"].Linked)
	held, err = b.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.True(t, held.AccountLinkPrompts["U1"].Linked)
}

func TestAccountLinkAcknowledgmentFailureRetainsDelivery(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	gateway := &switchableInbox{Gateway: a.gw}
	a.gw = gateway
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		gateway.fail.Store(true)
		_, _ = w.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	a.APIBase = server.URL
	a.reconcileLinkedAccountPrompts(t.Context(), "U1")
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	prompt := held.AccountLinkPrompts["U1"]
	require.True(t, prompt.Linked)
	require.NotEqual(t, prompt.Revision, prompt.DeliveredRevision)
	gateway.fail.Store(false)
	other, sink := newTestAdapter(t)
	other.gw = a.gw
	other.OBO = linkedOBO{user: "U1", token: "human-token"}
	other.reconcileHeldState(t.Context(), time.Now())
	held, err = other.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	prompt = held.AccountLinkPrompts["U1"]
	require.Equal(t, prompt.Revision, prompt.DeliveredRevision)
	require.EqualValues(t, 1, sink.updates.Load())
}

func TestAccountLinkLostOwnershipAndStaleReferenceCannotCommit(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	previous := held.AccountLinkPrompts["U1"]
	a.postSignIn(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	previous.Card = slackMessageRef{"D-other", "stale"}
	require.NoError(t, a.saveAccountLinkCard(t.Context(), "D1", "T1", "U1", previous))
	held, err = a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.NotEqual(t, previous.Card, held.AccountLinkPrompts["U1"].Card)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.updateAccountLinkState(ctx, "D1", "T1", func(_ store.Entry, _ bool, h *heldState) bool { delete(h.AccountLinkPrompts, "U1"); return true }), context.Canceled)
	held, err = a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.Contains(t, held.AccountLinkPrompts, "U1")
	a.accountLinkMu.Lock()
	require.Empty(t, a.accountLinkLocks)
	a.accountLinkMu.Unlock()
}
