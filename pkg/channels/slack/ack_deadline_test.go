package slack

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

type blockedPreparation struct{ channels.Gateway }

func (g blockedPreparation) UpdateThreadRecord(ctx context.Context, _, _, _ string, _ func(*store.Entry, bool) bool) error {
	<-ctx.Done()
	return ctx.Err()
}

type blockedDedupFinish struct {
	store.DedupStore
	calls int
}

func (s *blockedDedupFinish) UpdateDedup(ctx context.Context, key string, mutate func(*store.DedupRecord, bool) bool) error {
	s.calls++
	if s.calls <= 2 {
		return s.DedupStore.UpdateDedup(ctx, key, mutate)
	}
	<-ctx.Done()
	return ctx.Err()
}

func TestInboundPreparationAndDedupFinishLeaveAcknowledgementHeadroom(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := synctestAdapter(t)
		gateway := newMemoryRecorder()
		t.Cleanup(func() { _ = gateway.Routes.Close() })
		require.NoError(t, gateway.UpdateThreadRecord(t.Context(), ChannelName, "D1", "100.000", func(entry *store.Entry, _ bool) bool {
			entry.AgentRef, entry.Initiator = "worker", "U1"
			return true
		}))
		adapter.gw = blockedPreparation{Gateway: gateway}
		backend := &blockedDedupFinish{DedupStore: adapter.Dedup}
		adapter.Dedup = backend
		started := time.Now()
		next, err := adapter.handleInbound(t.Context(), slackInnerEvent{
			Type: evtMessage, ChannelType: "im", Channel: "D1", TS: "100.001", ThreadTS: "100.000", User: "U1", Text: "input",
		}, "event")
		require.Error(t, err)
		require.Nil(t, next)
		require.Equal(t, 2500*time.Millisecond, time.Since(started))
		require.Equal(t, 4, backend.calls, "both reservations share the outcome-write deadline")
	})
}
