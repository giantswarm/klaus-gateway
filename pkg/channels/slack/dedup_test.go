package slack

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/net/websocket"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
)

type unavailableInbox struct{ channels.Gateway }

func (g unavailableInbox) UpdateThreadRecord(context.Context, string, string, string, func(*store.Entry, bool) bool) error {
	return errors.New("store unavailable")
}

type switchableInbox struct {
	channels.Gateway
	fail atomic.Bool
}

func (g *switchableInbox) UpdateThreadRecord(ctx context.Context, channel, channelID, threadID string, mutate func(*store.Entry, bool) bool) error {
	if g.fail.Load() {
		return errors.New("store unavailable")
	}
	return g.Gateway.UpdateThreadRecord(ctx, channel, channelID, threadID, mutate)
}

func TestSocketPreparationFailureIsNotAcknowledged(t *testing.T) {
	adapter, _ := inboundHandler(t)
	gateway := &switchableInbox{Gateway: adapter.gw}
	gateway.fail.Store(true)
	adapter.gw = gateway
	result := make(chan error, 1)
	server := httptest.NewServer(websocket.Handler(func(socket *websocket.Conn) {
		_ = socket.SetDeadline(time.Now().Add(flowWait))
		envelope := `{"envelope_id":"input","type":"events_api","payload":{"event_id":"event","event":{"type":"message","channel_type":"im","channel":"D1","user":"U1","text":"queued input","ts":"100.001","thread_ts":"100.000"}}}`
		for _, frame := range []string{envelope, `{"envelope_id":"marker","type":"hello"}`} {
			if err := websocket.Message.Send(socket, frame); err != nil {
				result <- err
				return
			} //nolint:staticcheck
		}
		var acknowledgement string
		if err := websocket.Message.Receive(socket, &acknowledgement); err != nil {
			result <- err
			return
		} //nolint:staticcheck
		if !strings.Contains(acknowledgement, "marker") {
			result <- errors.New("failed dedup was acknowledged")
			return
		}
		gateway.fail.Store(false)
		if err := websocket.Message.Send(socket, envelope); err != nil {
			result <- err
			return
		} //nolint:staticcheck
		if err := websocket.Message.Receive(socket, &acknowledgement); err != nil {
			result <- err
			return
		} //nolint:staticcheck
		if !strings.Contains(acknowledgement, "input") {
			result <- errors.New("durable retry was not acknowledged")
			return
		}
		result <- nil
	}))
	t.Cleanup(server.Close)
	socket, err := websocket.Dial("ws"+strings.TrimPrefix(server.URL, "http"), "", server.URL) //nolint:staticcheck
	require.NoError(t, err)
	t.Cleanup(func() { _ = socket.Close() })
	done := make(chan struct{})
	go func() {
		defer close(done)
		(&socketModeClient{adapter: adapter, logger: adapter.Logger}).readLoop(t.Context(), socket)
	}()
	require.NoError(t, <-result)
	_ = socket.Close()
	<-done
	entry, _, err := gateway.ThreadRecord(t.Context(), ChannelName, "D1", "100.000")
	require.NoError(t, err)
	require.Len(t, adapter.heldOf("100.000", entry.Held).Inbox, 1)
}

func TestQueuedInputDoesNotConsumeAnotherChannelsPrompt(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	const thread = "100.000"
	for _, channel := range []string{"C1", "C2"} {
		require.NoError(t, adapter.gw.UpdateThreadRecord(t.Context(), ChannelName, channel, thread, func(entry *store.Entry, _ bool) bool {
			entry.AgentRef, entry.Initiator = "worker", "U1"
			return true
		}))
	}
	msg := channels.InboundMessage{Channel: ChannelName, ChannelID: "C2", ThreadID: thread, MessageID: "100.001", SenderID: "U1", Text: "input"}
	require.Equal(t, queueRunsNext, adapter.appendQueued(t.Context(), msg, "C2", "event"))
	adapter.storeInterruptedTask(thread, &interruptedTask{TaskID: "task-C1", Channel: "C1", ChannelID: "C1"})
	next, ok, _, err := adapter.nextQueued(t.Context(), "C2", thread)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, msg.MessageID, next.Msg.MessageID)
	require.Nil(t, adapter.takeInterruptedTask("C2", thread))
	adapter.storeInterruptedTask(thread, &interruptedTask{TaskID: "task-C2", Channel: "C2", ChannelID: "C2"})
	require.True(t, adapter.settleQueued(t.Context(), "C2", thread, msg.MessageID))
	require.NoError(t, adapter.writeHeld(t.Context(), "C1", thread))
	for _, channel := range []string{"C1", "C2"} {
		entry, _, err := adapter.gw.ThreadRecord(t.Context(), ChannelName, channel, thread)
		require.NoError(t, err)
		held := adapter.heldOf(thread, entry.Held)
		require.NotNil(t, held.Interrupted)
		require.Equal(t, "task-"+channel, held.Interrupted.Task.TaskID)
		require.Empty(t, held.Inbox)
	}
}

func inboundHandler(t *testing.T) (*Adapter, *eventsHandler) {
	t.Helper()
	adapter, _ := newTestAdapter(t)
	require.NoError(t, adapter.gw.UpdateThreadRecord(t.Context(), ChannelName, "D1", "100.000", func(entry *store.Entry, _ bool) bool {
		entry.AgentRef, entry.Initiator = "worker", "U1"
		return true
	}))
	adapter.bgStopped = true
	return adapter, &eventsHandler{signingSecret: "test-secret", adapter: adapter, logger: adapter.Logger}
}

func deliverInbound(t *testing.T, handler *eventsHandler, eventID string) int {
	t.Helper()
	body := []byte(`{"type":"event_callback","event_id":"` + eventID + `","event":{"type":"message","channel_type":"im","channel":"D1","user":"U1","text":"queued input","ts":"100.001","thread_ts":"100.000"}}`)
	request := httptest.NewRequest(http.MethodPost, "/channels/slack/events", strings.NewReader(string(body)))
	signRequest(t, request, body, "test-secret")
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response.Code
}

func TestDedupFailureRemainsRetryable(t *testing.T) {
	for _, retryID := range []string{"event-1", "event-twin"} {
		t.Run(retryID, func(t *testing.T) {
			adapter, handler := inboundHandler(t)
			gateway := adapter.gw
			adapter.gw = unavailableInbox{gateway}
			require.Equal(t, http.StatusServiceUnavailable, deliverInbound(t, handler, "event-1"))
			adapter.gw = gateway
			require.Equal(t, http.StatusOK, deliverInbound(t, handler, retryID))
			entry, found, err := gateway.ThreadRecord(t.Context(), ChannelName, "D1", "100.000")
			require.NoError(t, err)
			require.True(t, found)
			require.Len(t, adapter.heldOf("100.000", entry.Held).Inbox, 1)
			dedup, found := readDedup(t, adapter, "event-1")
			require.Equal(t, retryID == "event-1", found, "the failed dedup released its event key")
			require.True(t, !found || dedup.Accepted)
		})
	}
}

func readDedup(t *testing.T, adapter *Adapter, key string) (store.DedupRecord, bool) {
	t.Helper()
	var got store.DedupRecord
	var found bool
	require.NoError(t, adapter.dedup().UpdateDedup(t.Context(), key, func(a *store.DedupRecord, ok bool) bool {
		got, found = *a, ok
		return false
	}))
	return got, found
}

func synctestAdapter(t *testing.T) *Adapter {
	t.Helper()
	dedup := memory.New()
	t.Cleanup(func() { _ = dedup.Close() })
	return &Adapter{Dedup: dedup, Logger: slog.New(slog.DiscardHandler)}
}

func TestDedupConcurrentDuplicateWaitsForOutcome(t *testing.T) {
	for _, committed := range []bool{false, true} {
		synctest.Test(t, func(t *testing.T) {
			adapter := synctestAdapter(t)
			first, second := newInboundDedup(adapter), newInboundDedup(adapter)
			duplicate, err := first.reserve(t.Context(), messageDedupKey("C1", "1.1"))
			require.NoError(t, err)
			require.False(t, duplicate)
			result := make(chan bool, 1)
			go func() {
				duplicate, err := second.reserve(t.Context(), messageDedupKey("C1", "1.1"))
				if err != nil {
					panic(err)
				}
				result <- duplicate
			}()
			synctest.Wait()
			select {
			case <-result:
				t.Fatal("a pending delivery was treated as successful")
			default:
			}
			first.finish(t.Context(), committed)
			require.Equal(t, committed, <-result)
			second.finish(t.Context(), false)
		})
	}
}

func TestDedupPendingDuplicateHasBoundedWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := synctestAdapter(t)
		first, second := newInboundDedup(adapter), newInboundDedup(adapter)
		_, err := first.reserve(t.Context(), "event")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), inboundPreparationTimeout)
		defer cancel()
		_, err = second.reserve(ctx, "event")
		require.ErrorIs(t, err, context.DeadlineExceeded)
		first.finish(t.Context(), false)
		second.finish(t.Context(), false)
	})
}

func TestInboxSchedulerSeparatesChannels(t *testing.T) {
	adapter := &Adapter{}
	first := store.Key{Channel: ChannelName, ChannelID: "C1", ThreadID: "100.000"}
	second := store.Key{Channel: ChannelName, ChannelID: "C2", ThreadID: first.ThreadID}
	require.True(t, adapter.claimInbox(first.ChannelID, first.ThreadID))
	require.True(t, adapter.claimInbox(second.ChannelID, second.ThreadID))
	adapter.setInboxRunning(first, "100.001")
	adapter.setInboxRunning(second, "100.002")
	require.Equal(t, "100.001", adapter.queuedRunning(first))
	require.Equal(t, "100.002", adapter.queuedRunning(second))
	require.True(t, adapter.settleInbox(first, time.Time{}))
	require.Equal(t, "100.002", adapter.queuedRunning(second))
	require.True(t, adapter.settleInbox(second, time.Time{}))
}

type failingDedupStore struct{}

func (failingDedupStore) UpdateDedup(context.Context, string, func(*store.DedupRecord, bool) bool) error {
	return errors.New("valkey: dial tcp: connection refused")
}

func TestDedupStoreFailureLetsDeliveryThrough(t *testing.T) {
	adapter := &Adapter{Dedup: failingDedupStore{}, Logger: slog.New(slog.DiscardHandler)}
	dedup := newInboundDedup(adapter)
	duplicate, err := dedup.reserve(t.Context(), "event")
	require.NoError(t, err)
	require.False(t, duplicate, "a duplicate turn is better than a dropped message")
	require.Empty(t, dedup.keys, "a key the store did not take is not this dedup's to finish")
}
