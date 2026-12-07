package bolt_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	boltstore "github.com/giantswarm/klaus-gateway/pkg/routing/store/bolt"
)

// A write queued behind another one gives up when its context ends, leaves
// nothing behind, and does not hold up the writes after it. The real clock:
// a write queued on bbolt's own lock is not durably blocked, so a synctest
// bubble would never reach the deadline.
func TestWriteWaitEndsWithTheContext(t *testing.T) {
	s, err := boltstore.Open(filepath.Join(t.TempDir(), "routes.bolt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	key := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "1.0"}

	inside, release := make(chan struct{}), make(chan struct{})
	held := make(chan error, 1)
	go func() {
		held <- s.Update(t.Context(), key, func(e *store.Entry, _ bool) bool {
			close(inside)
			<-release
			e.AgentRef = "first"
			return true
		})
	}()
	<-inside

	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	queued := make(chan error, 1)
	go func() {
		queued <- s.UpdateDedup(ctx, "Ev1", func(r *store.DedupRecord, _ bool) bool {
			r.Holder, r.ExpiresAt = "h", time.Now().Add(time.Minute)
			return true
		})
	}()
	select {
	case err = <-queued:
	case <-time.After(5 * time.Second):
		close(release)
		<-held
		t.Fatal("the queued write outlived its context")
	}
	require.ErrorIs(t, err, context.DeadlineExceeded)

	close(release)
	require.NoError(t, <-held)

	var dedupFound bool
	require.NoError(t, s.UpdateDedup(t.Context(), "Ev1", func(_ *store.DedupRecord, found bool) bool {
		dedupFound = found
		return false
	}))
	require.False(t, dedupFound, "the write that gave up did not happen")
	e, found, err := s.Get(t.Context(), key)
	require.NoError(t, err)
	require.True(t, found)
	require.Equal(t, "first", e.AgentRef)
}

// A write whose context has already ended does not run.
func TestWriteWithAnEndedContextDoesNotRun(t *testing.T) {
	s, err := boltstore.Open(filepath.Join(t.TempDir(), "routes.bolt"))
	require.NoError(t, err)
	defer func() { require.NoError(t, s.Close()) }()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	ran := false
	err = s.Update(ctx, store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "1.0"}, func(*store.Entry, bool) bool {
		ran = true
		return true
	})
	require.ErrorIs(t, err, context.Canceled)
	require.False(t, ran)
}
