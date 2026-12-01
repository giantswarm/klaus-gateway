package slack

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

// newConcurrentWriterAdapter is newTestAdapter over a routing store whose
// armed Update loses its first attempt to another writer, with a
// conversation open in C1/T1 that U1 started.
func newConcurrentWriterAdapter(t *testing.T) (*Adapter, *storetest.ConcurrentWriter) {
	t.Helper()
	a, _ := newTestAdapter(t)
	routes := storetest.NewConcurrentWriter(memory.New())
	a.gw = &channels.Facade{Routes: routes, ThreadTTL: channels.DefaultThreadTTL}
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "T1", func(e *store.Entry, _ bool) bool {
		e.Initiator, e.AgentRef = "U1", "test-agent"
		return true
	}))
	return a, routes
}

// A mute whose write loses to another process that ended the conversation
// mutes nothing, and says so, instead of confirming a mute it did not write.
func TestMuteThread_LosingToAnEndedConversationMutesNothing(t *testing.T) {
	a, routes := newConcurrentWriterAdapter(t)
	routes.Arm(func(e *store.Entry, _ bool) bool {
		e.Initiator = ""
		return true
	})

	var notes, ephemerals []string
	a.muteThread(context.Background(), "600.002", "U1", "C1", "T1",
		func(s string) { notes = append(notes, s) },
		func(s string) { ephemerals = append(ephemerals, s) })

	require.Equal(t, []string{muteNoConversationNotice}, ephemerals)
	require.Empty(t, notes, "no Muted. note")
	row, _, err := a.gw.ThreadRecord(t.Context(), ChannelName, "C1", "T1")
	require.NoError(t, err)
	require.Empty(t, row.MutedAt)
}

// An unmute that loses its write to another process's unmute ends no mute of
// its own: it posts no note and gives the turn no muted period to catch up on.
func TestEndMute_LosingToAnotherUnmuteEndsNothing(t *testing.T) {
	a, routes := newConcurrentWriterAdapter(t)
	require.NoError(t, a.gw.UpdateThreadRecord(t.Context(), ChannelName, "C1", "T1", func(e *store.Entry, _ bool) bool {
		e.MutedAt = "600.001"
		return true
	}))
	routes.Arm(func(e *store.Entry, _ bool) bool {
		e.MutedAt = ""
		return true
	})

	require.Empty(t, a.endMute(context.Background(), "C1", "T1", "600.002"))
}
