package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestAccountLinkUnavailableDMDoesNotRepeatEphemeral(t *testing.T) {
	adapter, sink := newTestAdapter(t)
	adapter.OBO = deadLinkOBO{}
	fallback := sink.handler()
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if strings.HasSuffix(request.URL.Path, "chat.postMessage") {
			var body map[string]any
			if err := json.NewDecoder(request.Body).Decode(&body); err != nil {
				http.Error(writer, err.Error(), http.StatusBadRequest)
				return
			}
			if body["channel"] == "U1" {
				writer.Header().Set("Content-Type", "application/json")
				_, _ = writer.Write([]byte(`{"ok":false,"error":"channel_not_found"}`))
				return
			}
			encoded, err := json.Marshal(body)
			if err != nil {
				http.Error(writer, err.Error(), http.StatusInternalServerError)
				return
			}
			request.Body = io.NopCloser(strings.NewReader(string(encoded)))
		}
		fallback.ServeHTTP(writer, request)
	}))
	t.Cleanup(server.Close)
	adapter.APIBase = server.URL
	adapter.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	adapter.reconcileHeldState(t.Context(), time.Now())
	adapter.reconcileHeldState(t.Context(), time.Now())
	require.EqualValues(t, 1, sink.ephemerals.Load())
	held, err := adapter.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, []string{"U1"}, held.AccountLinkNotice.UsersWithoutDM)
	prompt := held.AccountLinkPrompts["U1"]
	require.Equal(t, prompt.Revision, prompt.DeliveredRevision)
}

func TestAccountLinkExpiredNoticeRetriesBeforeRemoval(t *testing.T) {
	for _, linked := range []bool{false, true} {
		t.Run(fmt.Sprintf("linked=%t", linked), func(t *testing.T) {
			adapter, sink := newTestAdapter(t)
			adapter.OBO = deadLinkOBO{}
			adapter.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
			if linked {
				adapter.promptAccountLink(t.Context(), "C1", "T1", "U2", false, signInForMessage)
				adapter.reconcileLinkedAccountPrompts(t.Context(), "U2")
			}
			require.NoError(t, adapter.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, held *heldState) bool {
				for user, prompt := range held.AccountLinkPrompts {
					prompt.ExpiresAt = time.Now().Add(-time.Second)
					held.AccountLinkPrompts[user] = prompt
				}
				held.AccountLinkNotice.ExpiresAt = time.Now().Add(-time.Second)
				return true
			}))
			var fail atomic.Bool
			fail.Store(true)
			fallback := sink.handler()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if strings.HasSuffix(request.URL.Path, "chat.update") && fail.Load() {
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write([]byte(`{"ok":false,"error":"internal_error"}`))
					return
				}
				fallback.ServeHTTP(writer, request)
			}))
			t.Cleanup(server.Close)
			adapter.APIBase = server.URL
			adapter.reconcileHeldState(t.Context(), time.Now())
			held, err := adapter.readHeld(t.Context(), "C1", "T1")
			require.NoError(t, err)
			require.NotNil(t, held.AccountLinkNotice)
			require.NotEqual(t, held.AccountLinkNotice.Revision, held.AccountLinkNotice.DeliveredRevision)
			fail.Store(false)
			other, _ := newTestAdapter(t)
			other.gw, other.APIBase, other.OBO = adapter.gw, server.URL, deadLinkOBO{}
			other.kickQueuedInboxes(t.Context())
			held, err = other.readHeld(t.Context(), "C1", "T1")
			require.NoError(t, err)
			require.Nil(t, held.AccountLinkNotice)
			sink.mu.Lock()
			defer sink.mu.Unlock()
			last := sink.updateTexts[len(sink.updateTexts)-1]
			if linked {
				require.Contains(t, last, "<@U2> signed in")
				require.NotContains(t, last, "U1")
			} else {
				require.Contains(t, last, "expired")
			}
		})
	}
}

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

func TestAccountLinkFailedPromptCanRetryImmediately(t *testing.T) {
	for _, channel := range []string{"D1", "C1"} {
		t.Run(channel, func(t *testing.T) {
			adapter, sink := newTestAdapter(t)
			adapter.OBO = deadLinkOBO{}
			var fail atomic.Bool
			fail.Store(true)
			fallback := sink.handler()
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				primary := channel == "D1" && strings.HasSuffix(request.URL.Path, "chat.postMessage") || channel == "C1" && strings.HasSuffix(request.URL.Path, "chat.postEphemeral")
				if primary && fail.Swap(false) {
					writer.Header().Set("Content-Type", "application/json")
					_, _ = writer.Write([]byte(`{"ok":false,"error":"internal_error"}`))
					return
				}
				fallback.ServeHTTP(writer, request)
			}))
			t.Cleanup(server.Close)
			adapter.APIBase = server.URL
			adapter.promptAccountLinkUnlessCurrent(t.Context(), channel, "T1", "U1", signInForMessage)
			held, err := adapter.readHeld(t.Context(), channel, "T1")
			require.NoError(t, err)
			require.NotEqual(t, held.AccountLinkPrompts["U1"].Revision, held.AccountLinkPrompts["U1"].DeliveredRevision)
			original := held.AccountLinkPrompts["U1"]
			adapter.promptAccountLinkUnlessCurrent(t.Context(), channel, "T1", "U1", signInForMessage)
			held, err = adapter.readHeld(t.Context(), channel, "T1")
			require.NoError(t, err)
			require.Equal(t, held.AccountLinkPrompts["U1"].Revision, held.AccountLinkPrompts["U1"].DeliveredRevision)
			require.Equal(t, original.PromptID, held.AccountLinkPrompts["U1"].PromptID)
			require.Equal(t, original.Revision, held.AccountLinkPrompts["U1"].Revision)
			adapter.promptAccountLinkUnlessCurrent(t.Context(), channel, "T1", "U1", signInForMessage)
			if channel == "D1" {
				require.EqualValues(t, 1, sink.posts.Load())
			} else {
				require.EqualValues(t, 1, sink.ephemerals.Load())
			}
		})
	}
}

func TestAccountLinkReissueKeepsExpiredNoticeReference(t *testing.T) {
	adapter, sink := newTestAdapter(t)
	adapter.OBO = deadLinkOBO{}
	adapter.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	require.NoError(t, adapter.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, held *heldState) bool {
		prompt := held.AccountLinkPrompts["U1"]
		prompt.ExpiresAt = time.Now().Add(-time.Second)
		held.AccountLinkPrompts["U1"] = prompt
		held.AccountLinkNotice.ExpiresAt = time.Now().Add(-time.Second)
		return true
	}))
	adapter.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	require.EqualValues(t, 1, sink.posts.Load())
	require.EqualValues(t, 1, sink.updates.Load())
}

func TestAccountLinkNoticeCannotAcknowledgeReplacement(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	adapter.OBO = deadLinkOBO{}
	adapter.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	require.NoError(t, adapter.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, held *heldState) bool {
		held.AccountLinkNotice.DeliveredRevision = 0
		return true
	}))
	storeErrors := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		storeErrors <- adapter.updateHeld(t.Context(), "C1", "T1", func(_ store.Entry, _ bool, held *heldState) bool {
			held.AccountLinkNotice.ExpiresAt = held.AccountLinkNotice.ExpiresAt.Add(time.Minute)
			held.AccountLinkNotice.Message = slackMessageRef{ChannelID: "C1", Timestamp: "replacement"}
			return true
		})
		writer.Header().Set("Content-Type", "application/json")
		_, _ = writer.Write([]byte(`{"ok":true}`))
	}))
	t.Cleanup(server.Close)
	adapter.APIBase = server.URL
	require.NoError(t, adapter.renderAccountLinkNotice(t.Context(), "C1", "T1"))
	require.NoError(t, <-storeErrors)
	held, err := adapter.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, "replacement", held.AccountLinkNotice.Message.Timestamp)
	require.Zero(t, held.AccountLinkNotice.DeliveredRevision)
}

func TestAccountLinkPromptPrivacyAndSharedNotice(t *testing.T) {
	a, sink := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	a.promptAccountLink(t.Context(), "C1", "T1", "U2", false, signInForMessage)
	require.EqualValues(t, 1, sink.posts.Load())
	require.EqualValues(t, 2, sink.dms.Load())
	held, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, []string{"U1", "U2"}, held.AccountLinkNotice.WaitingUsers)
	sink.mu.Lock()
	bodies := strings.Join(sink.postBodies, "\n")
	sink.mu.Unlock()
	require.NotContains(t, bodies, "example.test/link")
	a.reconcileLinkedAccountPrompts(t.Context(), "U1")
	held, err = a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	require.Equal(t, []string{"U2"}, held.AccountLinkNotice.WaitingUsers)
	require.Equal(t, []string{"U1"}, held.AccountLinkNotice.LinkedUsers)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.NotEmpty(t, held.AccountLinkPrompts["U1"].Message.Timestamp)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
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
	a.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	oldID := held.AccountLinkPrompts["U1"].PromptID
	a.promptAccountLink(t.Context(), "C1", "T1", "U1", false, signInForMessage)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	entry, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "D1", "T1")
	require.NoError(t, err)
	require.Equal(t, []byte("invalid"), []byte(entry.Held))
}

func TestAccountLinkCallbackDoesNotBlockOnSlack(t *testing.T) {
	a, _ := newTestAdapter(t)
	a.OBO = deadLinkOBO{}
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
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
		requests.Go(func() { adapter.promptAccountLinkUnlessCurrent(t.Context(), "C1", "T1", "U1", signInForMessage) })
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
	require.Empty(t, held.AccountLinkNotice.WaitingUsers)
	require.Equal(t, []string{"U1"}, held.AccountLinkNotice.LinkedUsers)
	prompt := held.AccountLinkPrompts["U1"]
	require.True(t, prompt.Linked)
	require.Equal(t, prompt.Revision, prompt.DeliveredRevision)
	require.NoError(t, b.gw.UpdateThreadRecord(t.Context(), ChannelName, "C2", "T1", func(entry *store.Entry, _ bool) bool { entry.Held = []byte(`{"inbox":[]}`); return true }))
	b.OBO = deadLinkOBO{}
	b.promptAccountLink(t.Context(), "C2", "T1", "U1", false, signInForMessage)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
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
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	held, err := a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	previous := held.AccountLinkPrompts["U1"]
	a.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	previous.Message = slackMessageRef{"D-other", "stale"}
	require.NoError(t, a.saveAccountLinkMessage(t.Context(), "D1", "T1", "U1", previous))
	held, err = a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.NotEqual(t, previous.Message, held.AccountLinkPrompts["U1"].Message)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, a.updateAccountLinkState(ctx, "D1", "T1", func(_ store.Entry, _ bool, h *heldState) bool { delete(h.AccountLinkPrompts, "U1"); return true }), context.Canceled)
	held, err = a.readHeld(t.Context(), "D1", "T1")
	require.NoError(t, err)
	require.Contains(t, held.AccountLinkPrompts, "U1")
	a.promptPresentationMu.Lock()
	require.Empty(t, a.promptPresentationLocks)
	a.promptPresentationMu.Unlock()
}
