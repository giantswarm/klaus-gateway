package slack

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

func TestMuteCleanupKeepsInputNewerThanTheCommand(t *testing.T) {
	message := func(timestamp, user string) heldMessage {
		return heldMessageOf(channels.InboundMessage{Channel: ChannelName, ChannelID: "C1", ThreadID: "100.000", MessageID: timestamp, SenderID: user}, "C1", time.Now())
	}
	held := heldState{
		AwaitingLink:   parkedBySender{"U1": {message("100.001", "U1"), message("100.003", "U1")}},
		AwaitingAccess: parkedBySender{"U2": {message("100.001", "U2"), message("100.003", "U2")}},
		Inbox: []queuedMessage{
			{heldMessage: message("100.000", "U3")},
			{heldMessage: message("100.001", "U3")},
			{heldMessage: message("100.003", "U3")},
		},
	}

	require.Equal(t, []string{"U1", "U2", "U3"}, held.dropBeforeMute("100.002", "100.000"))

	require.Len(t, held.AwaitingLink["U1"], 1)
	require.Equal(t, "100.003", held.AwaitingLink["U1"][0].Msg.MessageID)
	require.Len(t, held.AwaitingAccess["U2"], 1)
	require.Equal(t, "100.003", held.AwaitingAccess["U2"][0].Msg.MessageID)
	require.Len(t, held.Inbox, 2)
	require.Equal(t, "100.000", held.Inbox[0].Msg.MessageID, "the running message stays")
	require.Equal(t, "100.003", held.Inbox[1].Msg.MessageID)
}
