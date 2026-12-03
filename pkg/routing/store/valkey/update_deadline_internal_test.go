package valkey

import (
	"context"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	valkeygo "github.com/valkey-io/valkey-go"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

type deadlineRecordingClient struct {
	valkeygo.Client
	deadlines []time.Time
}

func (c *deadlineRecordingClient) Do(ctx context.Context, command valkeygo.Completed) valkeygo.ValkeyResult {
	deadline, _ := ctx.Deadline()
	c.deadlines = append(c.deadlines, deadline)
	return c.Client.Do(ctx, command)
}

func TestUpdateSharesDeadlineAcrossAttempts(t *testing.T) {
	server := miniredis.RunT(t)
	first, err := New(Options{URL: server.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, first.Close()) })
	client, err := first.conn(t.Context())
	require.NoError(t, err)
	recorder := &deadlineRecordingClient{Client: client}
	first.client = recorder
	second, err := New(Options{URL: server.Addr()})
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, second.Close()) })
	key := store.Key{Channel: "slack", ChannelID: "deadline", ThreadID: "retry"}
	calls := 0
	require.NoError(t, first.Update(t.Context(), key, func(entry *store.Entry, _ bool) bool {
		calls++
		if calls == 1 {
			require.NoError(t, second.Update(t.Context(), key, func(other *store.Entry, _ bool) bool {
				other.Initiator = "second"
				return true
			}))
		}
		entry.AgentRef = "agent"
		return true
	}))
	require.Equal(t, 2, calls)
	require.Len(t, recorder.deadlines, 4)
	require.False(t, recorder.deadlines[0].IsZero())
	for _, deadline := range recorder.deadlines[1:] {
		require.Equal(t, recorder.deadlines[0], deadline)
	}
}
