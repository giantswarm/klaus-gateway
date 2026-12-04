package slack

import (
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestParkedMessages_CallbackOnAnotherAdapter(t *testing.T) {
	a, b, gatewayA, gatewayB := newReplicaPair(t, "test-secret")
	a.OBO = deadLinkOBO{}
	require.NoError(t, a.bindThreadAgent(t.Context(), "C001", "T001", "worker"))
	message := queuedAt("after sign-in", "1.1", time.Now()).Msg
	message.ChannelID, message.ThreadID, message.SenderID = "C001", "T001", "U_LINKED"
	err := a.dispatch(t.Context(), message, "C001")
	require.True(t, err == nil || errors.Is(err, errInputMoved))
	require.Eventually(t, func() bool {
		held, err := a.readHeld(t.Context(), "C001", "T001")
		return err == nil && len(held.AwaitingLink["U_LINKED"]) == 1
	}, flowWait, 10*time.Millisecond)

	b.OnUserLinked(t.Context(), "U_LINKED", "")

	require.Eventually(t, func() bool { return gatewayA.sendCount()+gatewayB.sendCount() == 1 }, flowWait, 10*time.Millisecond)
}
