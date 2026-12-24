package slack_test

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// Access-consent action IDs (mirrors the unexported constants in the adapter).
const (
	accessAllowAction = "access_allow"
	accessDenyAction  = "access_deny"
)

// mention builds an app_mention event; threadTS empty starts a new thread.
func mention(user, text, ts, threadTS string) string {
	if threadTS == "" {
		return fmt.Sprintf(`{"type":"event_callback","event":{"type":"app_mention","user":%q,"text":%q,"channel":"C1","ts":%q}}`, user, text, ts)
	}
	return fmt.Sprintf(`{"type":"event_callback","event":{"type":"app_mention","user":%q,"text":%q,"channel":"C1","ts":%q,"thread_ts":%q}}`, user, text, ts, threadTS)
}

// sendAccessInteraction posts a signed access-consent block_actions click. The
// button value encodes the thread and the newcomer, matching encodeAccessValue.
func sendAccessInteraction(t *testing.T, srv *httptest.Server, clicker, actionID, threadID, newcomer, responseURL string) {
	t.Helper()
	value, err := json.Marshal(map[string]any{"t": threadID, "u": newcomer})
	require.NoError(t, err)
	inner := map[string]any{
		"type":         "block_actions",
		"user":         map[string]any{"id": clicker},
		"channel":      map[string]any{"id": "C1"},
		"container":    map[string]any{"message_ts": "prompt.000"},
		"message":      map[string]any{"thread_ts": threadID},
		"response_url": responseURL,
		"actions":      []any{map[string]any{"action_id": actionID, "value": string(value)}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
}

// An unknown (unlinked) newcomer posting into a thread with an initiator is
// prompted to sign in, and their message never reaches the agent.
func TestAccess_UnlinkedNewcomerPromptedToSignIn(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "hi", Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	a.OBO = &fakeOBO{linkedUser: "U001", token: "tok"} // U001 linked, U999 not

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator's mention dispatches")

	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "the newcomer is prompted to sign in")
	require.Equal(t, 1, gw.dispatchCount(), "an unlinked newcomer must not reach the agent")
	// The ephemeral is sent last, after the DM card and the thread notice.
	fake.waitForPath(t, "chat.postEphemeral", 1)
	// The link is minted for the newcomer, so only they may see it: the prompt
	// is ephemeral to them, and the thread's other readers get a notice that
	// names who the thread waits for but carries no link (klaus-gateway#185).
	prompt := fake.pathCalls("chat.postEphemeral")[0]
	require.Equal(t, "U999", prompt.params["user"], "the sign-in prompt must reach its target user only")
	require.Contains(t, allText(fake.pathCalls("chat.postMessage")), "Waiting for <@U999> to sign in to Giant Swarm")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "http",
		"no public message may carry the link")
}

// A known newcomer is held pending the initiator's consent; on Yes their held
// message is replayed to the agent.
func TestAccess_NewcomerApprovedReplaysMessage(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok", Done: true}}}
	// OBO nil: the newcomer is authenticated, so the flow skips sign-in.
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator's mention dispatches")

	// Newcomer posts: initiator gets an ephemeral consent prompt, newcomer an ack.
	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	fake.waitForPath(t, "chat.postEphemeral", 2)
	ephemeral := allText(fake.pathCalls("chat.postEphemeral"))
	require.Contains(t, ephemeral, "wants to join this thread*\nThey would see this conversation and instruct the agent in it, under their own sign-in")
	require.Contains(t, ephemeral, "waiting for the thread owner")
	require.Equal(t, 1, gw.dispatchCount(), "held newcomer message must not reach the agent yet")

	// Initiator approves: the ephemeral prompt is updated and the message replays.
	sendAccessInteraction(t, srv, "U001", accessAllowAction, "100.000", "U999", fakeURL+"/response")
	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 },
		flowWait, 50*time.Millisecond, "approval replays the newcomer's message to the agent")
	require.Contains(t, allText(fake.pathCalls("response")), "allowed", "prompt updated to allowed via response_url")
}

func TestAccess_NewcomerDeclinedDropsMessage(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok", Done: true}}}
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator's mention dispatches")
	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	fake.waitForPath(t, "chat.postEphemeral", 2)

	sendAccessInteraction(t, srv, "U001", accessDenyAction, "100.000", "U999", fakeURL+"/response")
	fake.waitForPath(t, "response", 1)
	require.Contains(t, allText(fake.pathCalls("response")), "Declined")
	// Give any erroneous replay a chance to land, then confirm none did.
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, 1, gw.dispatchCount(), "a declined newcomer's message must not reach the agent")
}

// Only the initiator may grant a newcomer. A click from anyone else (here the
// newcomer clicking their own consent button) is ignored: no grant, no replay.
func TestAccess_NonInitiatorCannotGrant(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok", Done: true}}}
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator's mention dispatches")
	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	fake.waitForPath(t, "chat.postEphemeral", 2)

	// The newcomer (not the initiator) clicks Allow on their own request.
	sendAccessInteraction(t, srv, "U999", accessAllowAction, "100.000", "U999", fakeURL+"/response")

	// Give any erroneous grant/replay a chance to land, then confirm none did.
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, 1, gw.dispatchCount(), "a non-initiator must not be able to grant access")
	require.NotContains(t, allText(fake.pathCalls("response")), "allowed", "no grant confirmation for a non-initiator click")
}

// A newcomer's message written while a turn runs waits in the thread's inbox,
// and the initiator is asked to let them in when it runs, not when it is
// queued.
func TestAccess_QueuedNewcomerIsAskedForWhenTheMessageRuns(t *testing.T) {
	fake := newFakeSlackAPI()
	hold := make(chan struct{})
	gw := &stubGateway{hold: hold}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "the initiator's turn holds the thread")

	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	require.Eventually(t, func() bool { return ephemeralTo(fake, "U999", queuedNote) },
		flowWait, 50*time.Millisecond, "the newcomer's message is queued")
	require.False(t, ephemeralTo(fake, "U001", "wants to join this thread"), "nobody is asked while the message waits")

	close(hold)
	require.Eventually(t, func() bool {
		return ephemeralTo(fake, "U001", "wants to join this thread") &&
			ephemeralTo(fake, "U999", "waiting for the thread owner to allow you")
	}, flowWait, 50*time.Millisecond, "the initiator is asked once the message runs")
	require.Equal(t, 1, gw.dispatchCount(), "the newcomer's message does not reach the agent")
}

// A grant clicked while a turn holds the thread slot must not lose the parked
// message: the replay is deferred and delivered once the running turn releases
// the slot.
func TestAccess_GrantWhileThreadBusyDeliversAfterRelease(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator's mention dispatches")
	waitThreadIdle(t, a, "100.000")

	// Newcomer posts and is parked pending consent.
	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	fake.waitForPath(t, "chat.postEphemeral", 2)

	// The initiator starts a turn that keeps the thread slot held.
	hold := make(chan struct{})
	gw.mu.Lock()
	gw.hold = hold
	gw.mu.Unlock()
	sendEvent(t, srv, mention("U001", "long task", "300.000", "100.000"))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 },
		flowWait, 50*time.Millisecond, "the holding turn starts")

	// The initiator grants while the turn is still in flight: the replay must be
	// deferred, not rejected with the busy notice.
	sendAccessInteraction(t, srv, "U001", accessAllowAction, "100.000", "U999", fakeURL+"/response")
	fake.waitForPath(t, "response", 1)
	require.Never(t, func() bool { return gw.dispatchCount() > 2 }, 300*time.Millisecond, 20*time.Millisecond,
		"replay must wait for the running turn")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Still answering",
		"a deferred replay must not post the busy notice")

	// The running turn finishes; the deferred replay is delivered.
	close(hold)
	require.Eventually(t, func() bool { return gw.dispatchCount() == 3 },
		flowWait, 50*time.Millisecond, "the parked message is delivered once the slot frees")
}

// A transient token-mint failure for a newcomer is surfaced immediately instead
// of parking the message and deferring the error to a post-consent replay.
func TestAccess_NewcomerTransientTokenErrorSurfaced(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok", Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	// U999 is linked but minting fails transiently; U001 (the initiator) is
	// unlinked, so their own turn aborts at the sign-in prompt after they are
	// recorded as initiator.
	a.OBO = &fakeOBO{linkedUser: "U999", token: "tok", tokenErr: errors.New("refresh failed")}

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "the unlinked initiator is prompted to sign in")

	sendEvent(t, srv, mention("U999", "what broke?", "200.000", "100.000"))
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "sign-in could not be refreshed")
	}, flowWait, 50*time.Millisecond, "the token error is surfaced to the newcomer")
	require.NotContains(t, allText(fake.pathCalls("chat.postEphemeral")), "waiting for the thread owner",
		"a failing newcomer must not be parked pending consent")
	require.Zero(t, gw.dispatchCount(), "no message reaches the agent")
}

// A tool-approval prompt is surfaced for human approval and does not auto-resume.
func TestHITL_ToolPromptSurfacedForApproval(t *testing.T) {
	fake := newFakeSlackAPI()
	prompt := channels.OutboundDelta{
		Kind:   channels.DeltaPrompt,
		TaskID: "task-1",
		Prompt: &channels.HitlPrompt{ToolName: "kubectl_delete"},
	}
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{{prompt}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "400.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "clean up", "400.000"))

	fake.waitForPath(t, "chat.postMessage", 1)
	require.Contains(t, allText(fake.pathCalls("chat.postMessage")), "Approval required",
		"a tool prompt is surfaced for human approval")
	require.Equal(t, 1, gw.dispatchCount(), "the prompt is not resumed without a human decision")
}

// A turn resumed by an approval click has no message to react on. It posts no
// placeholder either: the working indicator shows the turn runs, and the answer
// is the next message in the thread.
func TestHITL_ApprovedResumePostsNoPlaceholder(t *testing.T) {
	fake := newFakeSlackAPI()
	prompt := channels.OutboundDelta{
		Kind:   channels.DeltaPrompt,
		TaskID: "task-1",
		Prompt: &channels.HitlPrompt{ToolName: "kubectl_delete"},
	}
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{{prompt}, {{Content: "deleted"}, {Done: true}}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "400.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "clean up", "400.000"))
	fake.waitForPath(t, "chat.postMessage", 1)
	waitThreadIdle(t, a, "400.000")
	posted := len(fake.pathCalls("chat.postMessage"))

	clickPosted(t, srv, fake, "hitl_approve", "400.000")
	fake.waitForPath(t, pathStopStream, 1)
	require.Contains(t, fake.streamedText(), "deleted")
	require.Len(t, fake.pathCalls("chat.postMessage"), posted, "the resume posts no message of its own")
	require.Len(t, fake.pathCalls("reactions.add"), 1, "only the typed turn gets a reaction")
}

// An access-consent click for a thread this process has no initiator for (pod
// restart, TTL sweep) must give the clicker visible feedback instead of
// leaving a live-looking button that does nothing.
func TestAccess_StaleConsentClickGetsFeedback(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{}
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	// No prior state: simulates the pod restarting after the prompt was posted.
	sendAccessInteraction(t, srv, "U1", accessAllowAction, "900.000", "U2", fakeURL+"/response")

	fake.waitForPath(t, "response", 1)
	response := allText(fake.pathCalls("response"))
	require.Contains(t, response, "request expired", "the prompt is rewritten to say it expired")
	require.Contains(t, response, "<@U2>", "the rewrite says whose message to resend")
	require.Zero(t, gw.dispatchCount(), "no grant and no replay from a stale click")
}

// When the initiator denies a newcomer, the newcomer (who was told their
// message is waiting) must be told the outcome instead of waiting forever.
func TestAccess_DeniedNewcomerNotified(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "hi", Done: true}}}
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode)

	gw.openConversation(t, "C1", "500.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "500.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "initiator dispatches")

	sendEvent(t, srv, mention("U999", "can I help", "501.000", "500.000"))
	fake.waitForPath(t, "chat.postEphemeral", 2) // consent prompt + waiting ack

	before := len(fake.pathCalls("chat.postEphemeral"))
	sendAccessInteraction(t, srv, "U001", accessDenyAction, "500.000", "U999", fakeURL+"/response")

	require.Eventually(t, func() bool {
		calls := fake.pathCalls("chat.postEphemeral")
		for _, c := range calls[before:] {
			user, _ := c.params["user"].(string)
			text, _ := c.params["text"].(string)
			// The outcome, and the way to a conversation of their own.
			if user == "U999" && strings.Contains(text, "declined") && strings.Contains(text, "Start your own conversation with `/swarmgeist`.") {
				return true
			}
		}
		return false
	}, flowWait, 50*time.Millisecond,
		"the denied newcomer must get a visible outcome, not wait forever")
}
