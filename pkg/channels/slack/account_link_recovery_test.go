package slack

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestAccountLinkRecoveryFromStoredPrompt(t *testing.T) {
	first, second, _, _ := newReplicaPair(t, "test-secret")
	server, sink := newIxSlackServer(t)
	first.APIBase, second.APIBase = server.URL, server.URL
	first.OBO = deadLinkOBO{}
	second.OBO = linkedOBO{user: "U1", token: "human-token"}
	first.promptAccountLink(t.Context(), "D1", "T1", "U1", false, signInForMessage)
	require.NoError(t, first.Stop(context.WithoutCancel(t.Context())))
	second.OnUserLinked(t.Context(), "U1", "")
	require.Eventually(t, func() bool {
		for _, text := range sink.updateTexts() {
			if text == signedInNotice {
				return true
			}
		}
		return false
	}, flowWait, 10*time.Millisecond)
}
