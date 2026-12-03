package slack

import (
	"context"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

type slowFailingDedupStore struct{ calls int }

func (s *slowFailingDedupStore) UpdateDedup(ctx context.Context, _ string, _ func(*store.DedupRecord, bool) bool) error {
	s.calls++
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	<-ctx.Done()
	return ctx.Err()
}

func TestDedupSlowStoreFailureLetsCommandThrough(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		backend := &slowFailingDedupStore{}
		adapter := &Adapter{Dedup: backend, Logger: slog.New(slog.DiscardHandler)}
		next, err := adapter.handleInbound(t.Context(), slackInnerEvent{
			Type: evtAppMention, Channel: "C1", TS: "1.1", User: "U1", Text: "<@UBOT> help",
		}, "Ev1")
		require.NoError(t, err)
		require.NotNil(t, next)
		require.Equal(t, 1, backend.calls)
	})
}

func TestDedupRetentionCoversDefaultDeliveryWindow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := synctestAdapter(t)
		first := newInboundDedup(adapter)
		duplicate, err := first.reserve(t.Context(), "Ev1")
		require.NoError(t, err)
		require.False(t, duplicate)
		first.finish(t.Context(), true)
		time.Sleep(2*time.Hour - time.Second)
		retry := newInboundDedup(adapter)
		duplicate, err = retry.reserve(t.Context(), "Ev1")
		require.NoError(t, err)
		require.True(t, duplicate)
		time.Sleep(time.Second)
		duplicate, err = retry.reserve(t.Context(), "Ev1")
		require.NoError(t, err)
		require.False(t, duplicate)
		retry.finish(t.Context(), false)
	})
}

func TestDedupExpiredReservationCanBeRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := synctestAdapter(t)
		first := newInboundDedup(adapter)
		_, err := first.reserve(t.Context(), "Ev1")
		require.NoError(t, err)
		time.Sleep(reservationTTL)
		retry := newInboundDedup(adapter)
		duplicate, err := retry.reserve(t.Context(), "Ev1")
		require.NoError(t, err)
		require.False(t, duplicate)
		first.finish(t.Context(), false)
		record, found := readDedup(t, adapter, "Ev1")
		require.True(t, found)
		require.Equal(t, retry.holder, record.Holder)
		retry.finish(t.Context(), true)
	})
}

type cancelAfterDedupUpdate struct {
	store.DedupStore
	cancel context.CancelFunc
}

func (s cancelAfterDedupUpdate) UpdateDedup(ctx context.Context, key string, mutate func(*store.DedupRecord, bool) bool) error {
	err := s.DedupStore.UpdateDedup(ctx, key, mutate)
	s.cancel()
	return err
}

func TestDedupCancellationReleasesAcquiredKey(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		adapter := synctestAdapter(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		adapter.Dedup = cancelAfterDedupUpdate{DedupStore: adapter.Dedup, cancel: cancel}
		next, err := adapter.handleInbound(ctx, slackInnerEvent{}, "Ev1")
		require.ErrorIs(t, err, context.Canceled)
		require.Nil(t, next)
		_, found := readDedup(t, adapter, "Ev1")
		require.False(t, found)
	})
}
