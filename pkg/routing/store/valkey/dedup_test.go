package valkey_test

import (
	"context"
	"encoding/json"
	"net"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestDedupUsesServerExpiry(t *testing.T) {
	server := miniredis.RunT(t)
	backend := newStore(t, server.Addr())
	key := "klaus-gateway:dedup:Ev1"
	record := store.DedupRecord{Holder: "other-pod", ExpiresAt: time.Now().Add(-time.Hour)}
	value, err := json.Marshal(record)
	require.NoError(t, err)
	require.NoError(t, server.Set(key, string(value)))
	server.SetTTL(key, time.Second)
	for _, expectedFound := range []bool{true, false} {
		require.NoError(t, backend.UpdateDedup(t.Context(), "Ev1", func(got *store.DedupRecord, found bool) bool {
			require.Equal(t, expectedFound, found)
			if found {
				require.Equal(t, record.Holder, got.Holder)
			}
			return false
		}))
		server.FastForward(2 * time.Second)
	}
}

func TestDedupColdConnectionRespectsDeadline(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	accepted := make(chan struct{})
	go func() {
		connection, acceptError := listener.Accept()
		if acceptError != nil {
			close(accepted)
			return
		}
		defer func() { _ = connection.Close() }()
		close(accepted)
		<-t.Context().Done()
	}()
	backend := newStore(t, listener.Addr().String())
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	started := time.Now()
	err = backend.UpdateDedup(ctx, "Ev1", func(*store.DedupRecord, bool) bool {
		t.Error("an unresponsive server cannot supply a record")
		return false
	})
	require.Error(t, err)
	require.Less(t, time.Since(started), time.Second)
	<-accepted
}
