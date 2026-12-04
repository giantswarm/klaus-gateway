package slack

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestMuteCleanupKeepsInputNewerThanTheCommand(t *testing.T) {
	adapter, _ := newTestAdapter(t)
	key := slackThreadKey("C1", "100.000")
	message := func(timestamp, user string) channels.InboundMessage {
		return channels.InboundMessage{Channel: ChannelName, ChannelID: key.ChannelID, ThreadID: key.ThreadID, MessageID: timestamp, SenderID: user}
	}
	adapter.pendingLogin = map[string]map[store.Key][]*pendingLoginReq{
		"U1": {key: {{msg: message("100.001", "U1")}, {msg: message("100.003", "U1")}}},
	}
	adapter.pendingAccess = map[store.Key]map[string][]*pendingAccessReq{
		key: {"U2": {{msg: message("100.001", "U2")}, {msg: message("100.003", "U2")}}},
	}
	held := heldState{Inbox: []queuedMessage{
		{heldMessage: heldMessageOf(message("100.000", "U3"), "C1", time.Now())},
		{heldMessage: heldMessageOf(message("100.001", "U3"), "C1", time.Now())},
		{heldMessage: heldMessageOf(message("100.003", "U3"), "C1", time.Now())},
	}}
	raw, err := held.marshal()
	require.NoError(t, err)
	require.NoError(t, adapter.gw.UpdateThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID, func(entry *store.Entry, _ bool) bool {
		entry.Held = raw
		return true
	}))
	require.True(t, adapter.claimInbox(key.ChannelID, key.ThreadID))
	adapter.setInboxRunning(key, "100.000")
	require.Equal(t, []string{"U1", "U2", "U3"}, adapter.dropBeforeMute(t.Context(), key.ChannelID, key.ThreadID, "100.002"))
	entry, found, err := adapter.gw.ThreadRecord(t.Context(), key.Channel, key.ChannelID, key.ThreadID)
	require.NoError(t, err)
	require.True(t, found)
	remaining := adapter.heldOf(key.ThreadID, entry.Held)
	require.Len(t, remaining.AwaitingLink["U1"], 1)
	require.Equal(t, "100.003", remaining.AwaitingLink["U1"][0].Msg.MessageID)
	require.Len(t, remaining.AwaitingAccess["U2"], 1)
	require.Equal(t, "100.003", remaining.AwaitingAccess["U2"][0].Msg.MessageID)
	require.Len(t, remaining.Inbox, 2)
	require.Equal(t, "100.000", remaining.Inbox[0].Msg.MessageID)
	require.Equal(t, "100.003", remaining.Inbox[1].Msg.MessageID)
}
