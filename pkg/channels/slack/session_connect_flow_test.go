package slack_test

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	slackadapter "github.com/giantswarm/klaus-gateway/pkg/channels/slack"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
)

const sessionConnectLink = "https://muster.example/oauth/proxy/start?state=abc"

func TestSessionConnect_ReturnOnAnotherAdapterRunsOriginalMessage(t *testing.T) {
	shared := reviewStores(t)["valkey"]
	sent := &dispatches{}
	gateway := &stubGateway{dispatchErr: sessionConnectChallenge(), deltas: []channels.OutboundDelta{{Content: "finished"}, {Done: true}}, onDispatch: sent.record}
	accepter := &fakeAccepter{}
	var first *slackadapter.Adapter
	configure := func(adapter *slackadapter.Adapter) {
		adapter.OBO = &fakeOBO{linkedUser: "U1", token: "person-token"}
		adapter.URLElicitations = accepter
		adapter.ConnectorPrompts = true
		adapter.ElicitationPrompts = shared
		adapter.MusterURL = "https://muster.example"
		adapter.ElicitationReturnURL = gatewayReturnURL
	}
	fake, server, _ := sessionConnectAdapter(t, gateway, accepter, configure, func(adapter *slackadapter.Adapter) { first = adapter })
	gateway.openConversation(t, "C1", "181.000", "U1", "test-agent")
	sendEvent(t, server, mention("U1", "preserve this original message", "181.000", ""))
	var link string
	require.Eventually(t, func() bool {
		var found bool
		link, _, found = connectButton(fake)
		return found
	}, flowWait, 10*time.Millisecond)
	restart(t, first, server)
	gateway.mu.Lock()
	gateway.dispatchErr = nil
	gateway.mu.Unlock()
	second, _ := newEventsAdapter(t, gateway, fake.server(t).URL, channelMode, configure)
	response := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, mustersReturn(t, link, nil), nil)
	second.HandleElicitationReturn(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Eventually(t, func() bool { return gateway.dispatchCount() == 2 }, flowWait, 10*time.Millisecond)
	sent.mu.Lock()
	replayed := sent.msgs[len(sent.msgs)-1]
	sent.mu.Unlock()
	require.Equal(t, "preserve this original message", replayed.Text)
	require.Equal(t, "U1", replayed.SenderID)
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "U1")), "Your message is on its way") &&
			strings.Contains(allText(updatesIn(fake, "C1")), "<@U1> is done.")
	}, flowWait, 10*time.Millisecond)
	entry, found, err := gateway.ThreadRecord(t.Context(), "slack", "C1", "181.000")
	require.NoError(t, err)
	require.True(t, found)
	require.NotContains(t, string(entry.Held), "session_connects")
}

func sessionConnectChallenge() *pkga2a.ConnectRequiredError {
	return &pkga2a.ConnectRequiredError{URLElicitation: &muster.URLElicitation{Message: "Sign in to agent-manager to continue.", URL: sessionConnectLink}}
}

// sessionConnectAdapter is connectorAdapter in channel mode with the adapter's
// log captured, accepter accepting sign-ins, and a users.info that answers the
// person's e-mail, so the turn rewrites the sender the way it does on an
// installation.
func sessionConnectAdapter(t *testing.T, gw *stubGateway, accepter *fakeAccepter, opts ...func(*slackadapter.Adapter)) (*fakeSlackAPI, *httptest.Server, *syncBuffer) {
	t.Helper()
	fake := newFakeSlackAPI()
	fake.setResponse("users.info", `{"ok":true,"user":{"id":"U1","profile":{"email":"u1@example.com"}}}`)
	logs := &syncBuffer{}
	opts = append([]func(*slackadapter.Adapter){channelMode, func(a *slackadapter.Adapter) {
		a.OBO = &fakeOBO{linkedUser: "U1", token: "tok"}
		a.ConnectorPrompts = true
		a.URLElicitations = accepter
		a.Logger = slog.New(slog.NewTextHandler(logs, nil))
	}}, opts...)
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, opts...)
	return fake, srv, logs
}

// logLine is the first captured log line that carries every needle.
func logLine(logs *syncBuffer, needles ...string) string {
	for _, line := range strings.Split(logs.String(), "\n") {
		found := true
		for _, needle := range needles {
			if !strings.Contains(line, needle) {
				found = false
				break
			}
		}
		if found {
			return line
		}
	}
	return ""
}

// connectButtonIn walks calls for the Connect button and returns its url and
// value, with the call it was found in.
func connectButtonIn(calls []recordedCall) (buttonURL, buttonValue string, call recordedCall, ok bool) {
	for _, c := range calls {
		blocks, _ := c.params["blocks"].([]any)
		for _, block := range blocks {
			blockMap, _ := block.(map[string]any)
			elements, _ := blockMap["elements"].([]any)
			for _, element := range elements {
				button, _ := element.(map[string]any)
				if button["action_id"] == "connector_connect" {
					buttonURL, _ = button["url"].(string)
					buttonValue, _ = button["value"].(string)
					return buttonURL, buttonValue, c, true
				}
			}
		}
	}
	return "", "", recordedCall{}, false
}

// postsTo are the chat.postMessage calls into channel.
func postsTo(fake *fakeSlackAPI, channel string) []recordedCall {
	var calls []recordedCall
	for _, c := range fake.pathCalls("chat.postMessage") {
		if c.params["channel"] == channel {
			calls = append(calls, c)
		}
	}
	return calls
}

// updatesIn are the chat.update calls into channel.
func updatesIn(fake *fakeSlackAPI, channel string) []recordedCall {
	var calls []recordedCall
	for _, c := range fake.pathCalls("chat.update") {
		if c.params["channel"] == channel {
			calls = append(calls, c)
		}
	}
	return calls
}

// A Session start muster asks a sign-in for, in a channel thread: the Connect
// prompt goes to the person as an ephemeral, the same card goes to their DM
// led by where it was asked, and a line everyone sees says whom the thread
// waits for and where the button is. No failure note. Every button opens
// muster's link unchanged and carries the prompt's id. The person's click
// accepts the sign-in as them, rewrites the ephemeral, the line and the card,
// and runs the held message as the thread's first turn, with nothing retyped,
// also when the turn had resolved the sender to their e-mail.
func TestSessionConnect_ChannelThreadPromptsEverywhereAndRunsTheHeldMessage(t *testing.T) {
	var dispatched struct {
		mu   sync.Mutex
		msgs []channels.InboundMessage
	}
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	gw.onDispatch = func(msg channels.InboundMessage) {
		dispatched.mu.Lock()
		dispatched.msgs = append(dispatched.msgs, msg)
		dispatched.mu.Unlock()
	}
	accepter := &fakeAccepter{}
	fake, srv, logs := sessionConnectAdapter(t, gw, accepter)
	responseSrv, capturedBody := newResponseURLCapture(t)

	gw.openConversation(t, "C1", "140.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "140.000", ""))

	var buttonURL, promptID string
	var ok bool
	require.Eventually(t, func() bool {
		buttonURL, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the ephemeral Connect prompt is posted")
	ephemeral := allText(fake.pathCalls("chat.postEphemeral"))
	require.Contains(t, ephemeral, "*Sign in to agent-manager to continue.*\nAsked by *muster* before the conversation can start.")
	require.Contains(t, ephemeral, "Opens *muster.example*\n`"+sessionConnectLink+"`", "the whole link, its domain in bold")
	require.Contains(t, ephemeral, "Open it, then choose *Done*: your message goes to the agent.")
	require.Equal(t, sessionConnectLink, buttonURL, "muster's link, unchanged")
	require.NotEmpty(t, promptID, "the button value is the prompt's id")

	dmURL, dmValue, dmCard, ok := connectButtonIn(postsTo(fake, "U1"))
	require.True(t, ok, "the same card goes to the person's DM")
	require.Equal(t, sessionConnectLink, dmURL)
	require.Equal(t, promptID, dmValue, "the card's button carries the same prompt id")
	require.Contains(t, fmt.Sprint(dmCard.params["blocks"]), "Asked in a thread in <#C1>.", "the card says where it was asked")
	require.Equal(t, false, dmCard.params["unfurl_links"], "Slack does not fetch the sign-in link")
	require.Equal(t, false, dmCard.params["unfurl_media"])
	require.Len(t, postsTo(fake, "U1"), 1)

	line := allText(postsTo(fake, "C1"))
	require.Contains(t, line, "Waiting for <@U1> at *muster*'s link (the prompt is in a direct message from the app)")
	require.NotContains(t, line, "muster.example", "the line carries no link")
	require.NotContains(t, line, "The turn failed", "a consent to give is not a failure")
	for _, c := range postsTo(fake, "C1") {
		require.Equal(t, "140.000", c.params["thread_ts"], "the line is in the thread")
	}
	require.Equal(t, 1, gw.dispatchCount())
	dispatched.mu.Lock()
	require.Equal(t, "u1@example.com", dispatched.msgs[0].SenderEmail)
	require.Equal(t, "U1", dispatched.msgs[0].SenderID)
	dispatched.mu.Unlock()

	record := logLine(logs, "record=session_connect_required")
	require.Contains(t, record, "slack_user=U1")
	complete := logLine(logs, "record=turn_complete")
	require.Contains(t, complete, "outcome=connect_required")
	require.NotContains(t, complete, "failure_class", "a consent to give is no failure class")
	require.Zero(t, accepter.count(), "nothing is accepted before the click")

	// Signed in: the next start succeeds.
	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, responseSrv.URL)

	require.Eventually(t, func() bool { return accepter.count() == 1 }, flowWait, 20*time.Millisecond, "the click accepts the sign-in")
	accepter.mu.Lock()
	require.Equal(t, sessionConnectLink, accepter.accepted[0].URL, "the sign-in the start was asked")
	require.Equal(t, "tok", accepter.bearers[0], "as the person")
	accepter.mu.Unlock()
	require.Eventually(t, func() bool {
		return strings.Contains(capturedBody(), "Done. What waited for it goes ahead.")
	}, flowWait, 20*time.Millisecond, "the clicked ephemeral says what the click started")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "C1")), "<@U1> is done.") &&
			strings.Contains(allText(updatesIn(fake, "U1")), "Done. Your message is on its way to the agent.")
	}, flowWait, 20*time.Millisecond, "the line and the DM card are rewritten")
	require.Eventually(t, func() bool {
		dispatched.mu.Lock()
		defer dispatched.mu.Unlock()
		return len(dispatched.msgs) == 2
	}, flowWait, 20*time.Millisecond, "the held message runs once the person has signed in")
	dispatched.mu.Lock()
	replayed := dispatched.msgs[1]
	dispatched.mu.Unlock()
	require.Equal(t, "how many nodes in example?", replayed.Text, "the held message itself, not a synthetic continuation")
	require.Equal(t, "u1@example.com", replayed.SenderEmail)
	require.Equal(t, "U1", replayed.SenderID)
	require.NotContains(t, allText(fake.pathCalls("chat.postEphemeral")), "Sign in to Giant Swarm", "no sign-in prompt: the replay knows the person")
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "ok")
	}, flowWait, 20*time.Millisecond, "the agent's answer lands in the thread")
	require.Len(t, updatesIn(fake, "C1"), 1, "the replayed turn finds nothing left to settle")

	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, responseSrv.URL)
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, accepter.count(), "a second click accepts nothing more")
	require.Equal(t, 2, gw.dispatchCount(), "and runs the held message no second time")
}

// A second message in the thread before the person connects posts the
// ephemeral again, and refreshes the DM card in place instead of stacking
// cards; the line, unchanged, is left alone.
func TestSessionConnect_RepromptRefreshesTheCard(t *testing.T) {
	gw := &stubGateway{dispatchErr: sessionConnectChallenge()}
	fake, srv, _ := sessionConnectAdapter(t, gw, &fakeAccepter{})

	gw.openConversation(t, "C1", "150.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "150.000", ""))
	require.Eventually(t, func() bool { _, _, ok := connectButton(fake); return ok },
		flowWait, 20*time.Millisecond, "the first prompt is posted")
	_, firstState, _, ok := connectButtonIn(postsTo(fake, "U1"))
	require.True(t, ok)

	sendEvent(t, srv, mention("U1", "still there?", "151.000", "150.000"))
	require.Eventually(t, func() bool { return len(fake.pathCalls("chat.postEphemeral")) == 2 },
		flowWait, 20*time.Millisecond, "the second message gets the ephemeral again")
	require.Len(t, postsTo(fake, "U1"), 1, "the DM holds one card")
	require.Len(t, postsTo(fake, "C1"), 1, "the thread holds one line")

	var refreshedState string
	require.Eventually(t, func() bool {
		_, refreshedState, _, ok = connectButtonIn(updatesIn(fake, "U1"))
		return ok
	}, flowWait, 20*time.Millisecond, "the DM card is refreshed")
	require.NotEqual(t, firstState, refreshedState, "with a fresh prompt id")
	require.Empty(t, updatesIn(fake, "C1"), "the line reads the same, so it is not rewritten")
}

// A person who connected some other way (another thread's prompt, another
// muster client) sends again: the start goes through, and the thread's line
// and the DM card settle without any click. The held message stays unsent,
// so the card does not say it is on its way, and the stale button's click
// runs nothing.
func TestSessionConnect_NextTurnSettlesTheSurfaces(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter)

	gw.openConversation(t, "C1", "170.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "170.000", ""))
	var promptID string
	require.Eventually(t, func() bool {
		var ok bool
		_, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the prompt is posted")

	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendEvent(t, srv, mention("U1", "connected, try again", "171.000", "170.000"))
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "C1")), "<@U1> is done.") &&
			strings.Contains(allText(updatesIn(fake, "U1")), "Done.")
	}, flowWait, 20*time.Millisecond, "the line and the card settle on the turn that went through")
	require.NotContains(t, allText(updatesIn(fake, "U1")), "on its way", "the held message stays unsent")
	require.Eventually(t, func() bool { return strings.Contains(fake.streamedText(), "ok") },
		flowWait, 20*time.Millisecond, "the agent answers")

	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, "")
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, accepter.count(), "the stale prompt's state is gone")
	require.Equal(t, 2, gw.dispatchCount(), "the held message is not run after the fact")
}

// In a direct message with the app the Connect card is a message of the
// conversation: one reader, so no ephemeral, no DM card and no line. A later
// message gets a card of its own and the earlier one loses its button. The
// card's click accepts the sign-in, rewrites the card in place and runs the
// held message; nothing goes through the card's response_url.
func TestSessionConnect_DMPostsTheCardAsAMessage(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{}
	fake := newFakeSlackAPI()
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, func(a *slackadapter.Adapter) {
		a.OBO = &fakeOBO{linkedUser: "U1", token: "tok"}
		a.ConnectorPrompts = true
		a.URLElicitations = accepter
	})
	responseSrv, capturedBody := newResponseURLCapture(t)

	gw.openConversation(t, "D1", "160.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "how many nodes in example?", "160.000"))

	var firstState string
	var card recordedCall
	var ok bool
	require.Eventually(t, func() bool {
		_, firstState, card, ok = connectButtonIn(fake.pathCalls("chat.postMessage"))
		return ok
	}, flowWait, 20*time.Millisecond, "the card is posted as a message")
	require.Equal(t, "D1", card.params["channel"])
	require.Contains(t, allText([]recordedCall{card}), "Asked by *muster* before the conversation can start.")
	require.NotContains(t, fmt.Sprint(card.params["blocks"]), "Asked in", "the conversation is where it was asked")
	require.Empty(t, fake.pathCalls("chat.postEphemeral"), "no ephemeral in a DM")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Waiting for", "no line in a DM")

	sendEvent(t, srv, dmThreadEvent("U1", "still there?", "161.000", "160.000"))
	require.Eventually(t, func() bool { return len(postsTo(fake, "D1")) == 2 },
		flowWait, 20*time.Millisecond, "the later message gets a card of its own under it")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "D1")), "Use the newer prompt below.")
	}, flowWait, 20*time.Millisecond, "the earlier card loses its button")
	_, _, _, hasButton := connectButtonIn(updatesIn(fake, "D1"))
	require.False(t, hasButton)
	secondURL, promptID, _, ok := connectButtonIn(postsTo(fake, "D1")[1:])
	require.True(t, ok)
	require.Equal(t, sessionConnectLink, secondURL)
	require.NotEqual(t, firstState, promptID)

	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendClick(t, srv, "elicitation_done", promptID, responseSrv.URL, false)
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "D1")), "Done. Your message is on its way to the agent.")
	}, flowWait, 20*time.Millisecond, "the card is rewritten in place")
	require.Eventually(t, func() bool { return gw.dispatchCount() == 3 },
		flowWait, 20*time.Millisecond, "the held message runs")
	require.Equal(t, 1, accepter.count())
	require.Empty(t, capturedBody(), "nothing is sent through the card's response_url")
}

// A collaborator's turn that starts the thread owner's Session meets the
// owner's challenge: the link is the owner's to follow, so the collaborator
// gets a private note naming them and no button, nothing is held, and the
// thread gets no waiting line.
func TestSessionConnect_CollaboratorIsToldTheOwnerMustConnect(t *testing.T) {
	fake := newFakeSlackAPI()
	fakeURL := fake.server(t).URL
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok", Done: true}}}
	obo := perUserOBO{tokens: map[string]string{"U001": "tok-initiator", "U002": "tok-collab"}}
	_, srv := newEventsAdapter(t, gw, fakeURL, channelMode, func(a *slackadapter.Adapter) {
		a.OBO = obo
		a.ConnectorPrompts = true
	})

	gw.openConversation(t, "C1", "100.000", "U001", "test-agent")
	sendEvent(t, srv, mention("U001", "start", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "the initiator's turn runs")
	sendEvent(t, srv, mention("U002", "what broke?", "200.000", "100.000"))
	fake.waitForPath(t, "chat.postEphemeral", 1)
	require.Contains(t, allText(fake.pathCalls("chat.postEphemeral")), "wants to join this thread")

	gw.mu.Lock()
	gw.dispatchErr = sessionConnectChallenge()
	gw.mu.Unlock()
	sendAccessInteraction(t, srv, "U001", accessAllowAction, "100.000", "U002", fakeURL+"/response")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "*muster* asks <@U001> first")
	}, flowWait, 50*time.Millisecond, "the collaborator is told the owner must connect")
	for _, c := range fake.pathCalls("chat.postEphemeral") {
		if strings.Contains(allText([]recordedCall{c}), "asks <@U001> first") {
			require.Equal(t, "U002", c.params["user"], "the note goes to the collaborator")
		}
	}
	_, _, ok := connectButton(fake)
	require.False(t, ok, "the owner's link is not offered to the collaborator")
	_, _, _, ok = connectButtonIn(fake.pathCalls("chat.postMessage"))
	require.False(t, ok, "and goes to no DM")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Waiting for", "no line for a consent that is not the sender's")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "The turn failed")
}

// Not now on a Session start's Connect prompt declines the sign-in to muster
// as the person, drops the held message, and rewrites the ephemeral, the
// line and the DM card; the Sign in button then continues nothing.
func TestSessionConnect_NotNowDeclinesAndDropsTheHeldMessage(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{}
	fake, srv, logs := sessionConnectAdapter(t, gw, accepter)
	responseSrv, capturedBody := newResponseURLCapture(t)

	gw.openConversation(t, "C1", "141.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "141.000", ""))

	var promptID string
	require.Eventually(t, func() bool {
		var ok bool
		_, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the ephemeral Connect prompt is posted")
	require.Contains(t, fmt.Sprint(fake.pathCalls("chat.postEphemeral")[0].params["blocks"]), "action_id:connector_decline", "the prompt offers Not now")

	sendConnectorInteractionURL(t, srv, "connector_decline", promptID, responseSrv.URL)
	require.Eventually(t, func() bool { return accepter.declines() == 1 }, flowWait, 20*time.Millisecond, "Not now declines the sign-in")
	accepter.mu.Lock()
	require.Equal(t, sessionConnectLink, accepter.declined[0].URL)
	require.Equal(t, "tok", accepter.bearers[0], "as the person")
	accepter.mu.Unlock()
	require.Eventually(t, func() bool {
		return strings.Contains(capturedBody(), "Not now.") &&
			strings.Contains(allText(updatesIn(fake, "C1")), "<@U1> chose not now.") &&
			strings.Contains(allText(updatesIn(fake, "U1")), "Not now.")
	}, flowWait, 20*time.Millisecond, "the ephemeral, the line and the DM card say so")
	require.NotEmpty(t, logLine(logs, "record=connector_declined", "user=U1"))

	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, responseSrv.URL)
	time.Sleep(100 * time.Millisecond)
	require.Zero(t, accepter.count(), "the declined prompt's Sign in accepts nothing")
	require.Equal(t, 1, gw.dispatchCount(), "and the held message never runs")
}

// An accept that fails says nothing of the sign-in: the surfaces do not claim
// it, and the replayed start, still asked for a sign-in, prompts again.
func TestSessionConnect_FailedAcceptDoesNotClaimTheElicitation(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{err: errors.New("muster unreachable")}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter)

	gw.openConversation(t, "C1", "180.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "180.000", ""))
	var promptID string
	require.Eventually(t, func() bool {
		var ok bool
		_, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the prompt is posted")

	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, "")
	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 20*time.Millisecond, "the held message is replayed")
	require.Eventually(t, func() bool {
		_, refreshed, _, ok := connectButtonIn(updatesIn(fake, "U1"))
		return ok && refreshed != promptID
	}, flowWait, 20*time.Millisecond, "the replayed start refreshes the DM card with a fresh prompt")
	require.NotContains(t, allText(updatesIn(fake, "U1")), "Done. Your message", "the card claims nothing done")
	require.NotContains(t, allText(updatesIn(fake, "C1")), "is done", "nor does the thread's line")
}

// A Done whose retry muster answers with a tool error (the person declined
// the approval on muster's page, it expired or was refused) is not a
// delivery: the held message is not replayed, which would only ask again,
// the surfaces do not say it is on its way, and the person reads muster's
// words (code review M1-KG-C-02).
func TestSessionConnect_RefusedRetryIsNotDelivered(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{result: muster.Result{IsError: true, Dispatched: true, Text: "declined: the person declined x_agentmanager_start_session. It did not run."}}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter)

	gw.openConversation(t, "C1", "181.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "181.000", ""))
	var promptID string
	require.Eventually(t, func() bool {
		var ok bool
		_, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the prompt is posted")

	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, "")
	require.Eventually(t, func() bool { return accepter.count() == 1 }, flowWait, 20*time.Millisecond)
	require.Eventually(t, func() bool {
		return strings.Contains(allText(updatesIn(fake, "U1")), "Your message was not sent: declined: the person declined x_agentmanager_start_session. It did not run.")
	}, flowWait, 20*time.Millisecond, "the card says why the message was not sent")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "Your message was not sent: declined")
	}, flowWait, 20*time.Millisecond, "so does a note to the person in the thread")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, gw.dispatchCount(), "the held message is not replayed")
	require.NotContains(t, allText(updatesIn(fake, "U1")), "on its way")
	require.Contains(t, allText(updatesIn(fake, "C1")), "<@U1> is done; the conversation did not start.")
}

// muster still asks on the accepted retry of a held start (an approval not
// decided yet): the person gets the prompt again for the elicitation muster
// answered the retry with, and the held message is not replayed, which would
// only call the start again to be asked the same (code review M1-KG-N-02).
func TestSessionConnect_StillAskedAfterDonePromptsAgainWithoutReplay(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	again := &muster.URLElicitation{Message: "Confirm Start session in agent-manager.", URL: "https://muster.example/approvals/2"}
	accepter := &fakeAccepter{result: muster.Result{URLElicitation: again}}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter)

	gw.openConversation(t, "C1", "182.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "182.000", ""))
	var promptID string
	require.Eventually(t, func() bool {
		var ok bool
		_, promptID, ok = connectButton(fake)
		return ok
	}, flowWait, 20*time.Millisecond, "the prompt is posted")

	sendConnectorInteractionURL(t, srv, "elicitation_done", promptID, "")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "Confirm Start session in agent-manager.")
	}, flowWait, 20*time.Millisecond, "the prompt is posted again for the elicitation muster still asks")
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, 1, gw.dispatchCount(), "the held message is not replayed")

	_, againState, ok := lastConnectButton(fake)
	require.True(t, ok)
	require.NotEqual(t, promptID, againState)
	sendConnectorInteractionURL(t, srv, "elicitation_done", againState, "")
	require.Eventually(t, func() bool { return accepter.count() == 2 }, flowWait, 20*time.Millisecond)
	accepter.mu.Lock()
	defer accepter.mu.Unlock()
	require.Equal(t, again, accepter.accepted[1], "the new prompt answers the elicitation muster still asks")
}

// sessionConnectLockDown takes every lock but the Session start prompt's,
// which fails as a Valkey that does not answer.
type sessionConnectLockDown struct{}

func (sessionConnectLockDown) TryWithContext(ctx context.Context, _ string) (context.Context, context.CancelFunc, error) {
	return ctx, func() {}, nil
}

func (sessionConnectLockDown) WithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	if strings.HasPrefix(name, "session-connect:") {
		return nil, nil, errors.New("valkey: dial tcp: connection refused")
	}
	return ctx, func() {}, nil
}

// A Session start prompt that cannot take its presentation lock posts no
// prompt, and the person is told to try again instead of hearing nothing.
func TestSessionConnect_PresentationLockFailureTellsThePerson(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	fake, srv, _ := sessionConnectAdapter(t, gw, &fakeAccepter{}, func(a *slackadapter.Adapter) { a.Locker = sessionConnectLockDown{} })

	gw.openConversation(t, "C1", "190.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "how many nodes in example?", "190.000", ""))
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "could not be read or saved right now")
	}, flowWait, 20*time.Millisecond, "the person is told the prompt is unavailable")
	_, _, ok := connectButton(fake)
	require.False(t, ok, "no prompt is posted")
}

// heldStartThreads has U1 mention the agent in two threads and U2 in a third
// while muster asks each start for a sign-in, and returns each thread's
// prompt id.
func heldStartThreads(t *testing.T, gw *stubGateway, fake *fakeSlackAPI, srv *httptest.Server) map[string]string {
	t.Helper()
	for i, m := range []struct{ user, text, thread string }{
		{"U1", "how many nodes in gazelle?", "300.000"},
		{"U1", "and in glean?", "310.000"},
		{"U2", "who is on call?", "330.000"},
	} {
		gw.openConversation(t, "C1", m.thread, m.user, "test-agent")
		sendEvent(t, srv, mention(m.user, m.text, m.thread, ""))
		require.Eventually(t, func() bool { return len(fake.pathCalls("chat.postEphemeral")) == i+1 },
			flowWait, 20*time.Millisecond, "the prompt of thread %s is posted", m.thread)
	}
	prompts := map[string]string{}
	for _, c := range fake.pathCalls("chat.postEphemeral") {
		_, value, _, ok := connectButtonIn([]recordedCall{c})
		require.True(t, ok)
		thread, _ := c.params["thread_ts"].(string)
		prompts[thread] = value
	}
	return prompts
}

// What muster asked one thread's start for may be the person's, not the
// thread's: once the Done of one prompt ran its start, the person's other
// thread waiting on a Session start runs its held message as a new call, once,
// as the person, and its line and card settle as on a turn that went through.
// Its own Done then continues nothing. Only the clicked prompt's elicitation is
// accepted, and another person's thread is not touched.
func TestSessionConnect_DoneRetriesThePersonsOtherHeldStarts(t *testing.T) {
	var dispatched struct {
		mu   sync.Mutex
		msgs []channels.InboundMessage
	}
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	gw.onDispatch = func(msg channels.InboundMessage) {
		dispatched.mu.Lock()
		dispatched.msgs = append(dispatched.msgs, msg)
		dispatched.mu.Unlock()
	}
	accepter := &fakeAccepter{}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter, func(a *slackadapter.Adapter) {
		a.OBO = perUserOBO{tokens: map[string]string{"U1": "tok", "U2": "tok-2"}}
	})
	prompts := heldStartThreads(t, gw, fake, srv)

	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendConnectorInteractionURL(t, srv, "elicitation_done", prompts["300.000"], "")

	require.Eventually(t, func() bool {
		dispatched.mu.Lock()
		defer dispatched.mu.Unlock()
		return len(dispatched.msgs) == 5
	}, flowWait, 20*time.Millisecond, "both of the person's held messages run")
	dispatched.mu.Lock()
	replays := map[string]channels.InboundMessage{}
	for _, msg := range dispatched.msgs[3:] {
		replays[msg.ThreadID] = msg
	}
	dispatched.mu.Unlock()
	require.Len(t, replays, 2, "each held message once, in its own thread")
	require.Equal(t, "how many nodes in gazelle?", replays["300.000"].Text)
	require.Equal(t, "and in glean?", replays["310.000"].Text)
	for _, msg := range replays {
		require.Equal(t, "U1", msg.SenderID, "run as the person")
	}
	require.Equal(t, 1, accepter.count(), "only the clicked prompt's elicitation is accepted")
	accepter.mu.Lock()
	require.Equal(t, "tok", accepter.bearers[0])
	accepter.mu.Unlock()

	require.Eventually(t, func() bool {
		return strings.Count(allText(updatesIn(fake, "C1")), "<@U1> is done.") == 2 &&
			strings.Contains(allText(updatesIn(fake, "U1")), "Done. Your message is on its way to the agent.")
	}, flowWait, 20*time.Millisecond, "both lines settle, and both cards")
	require.Len(t, updatesIn(fake, "U1"), 2, "each card once")

	sendConnectorInteractionURL(t, srv, "elicitation_done", prompts["310.000"], "")
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 1, accepter.count(), "the other thread's own Done accepts nothing")
	require.Equal(t, 5, gw.dispatchCount(), "and runs nothing")
	require.Empty(t, updatesIn(fake, "U2"), "another person's card is not touched")
	require.Len(t, updatesIn(fake, "C1"), 2, "nor their line")
}

// muster answers the other thread's new call with an elicitation of its own
// (an approval of that call, say): that thread is prompted again for it, and
// its held message waits behind the new prompt.
func TestSessionConnect_OtherHeldStartStillAskedIsPromptedAgain(t *testing.T) {
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	accepter := &fakeAccepter{}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter, func(a *slackadapter.Adapter) {
		a.OBO = perUserOBO{tokens: map[string]string{"U1": "tok", "U2": "tok-2"}}
	})
	prompts := heldStartThreads(t, gw, fake, srv)

	sendConnectorInteractionURL(t, srv, "elicitation_done", prompts["300.000"], "")
	promptsIn := func(thread string) int {
		n := 0
		for _, c := range fake.pathCalls("chat.postEphemeral") {
			if c.params["thread_ts"] == thread {
				n++
			}
		}
		return n
	}
	require.Eventually(t, func() bool { return promptsIn("310.000") == 2 },
		flowWait, 20*time.Millisecond, "the other thread is prompted again")
	time.Sleep(100 * time.Millisecond)
	require.Equal(t, 2, promptsIn("310.000"), "once")
	require.Equal(t, 1, promptsIn("330.000"), "another person's thread is not retried")

	var again string
	for _, c := range fake.pathCalls("chat.postEphemeral") {
		if _, value, _, ok := connectButtonIn([]recordedCall{c}); ok && c.params["thread_ts"] == "310.000" {
			again = value
		}
	}
	require.NotEqual(t, prompts["310.000"], again, "a new prompt")
	sendConnectorInteractionURL(t, srv, "elicitation_done", prompts["310.000"], "")
	sendConnectorInteractionURL(t, srv, "elicitation_done", again, "")
	require.Eventually(t, func() bool { return accepter.count() == 2 }, flowWait, 20*time.Millisecond,
		"the new prompt's Done accepts, the earlier one's does not")
}

// The person's next turn in one thread goes through without a Done (they
// signed in elsewhere): that thread's held message stays unsent, and the
// person's other thread waiting on a Session start runs its held message as a
// new call, with no elicitation accepted.
func TestSessionConnect_NextTurnRetriesThePersonsOtherHeldStarts(t *testing.T) {
	var dispatched struct {
		mu   sync.Mutex
		msgs []channels.InboundMessage
	}
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	gw.dispatchErr = sessionConnectChallenge()
	gw.onDispatch = func(msg channels.InboundMessage) {
		dispatched.mu.Lock()
		dispatched.msgs = append(dispatched.msgs, msg)
		dispatched.mu.Unlock()
	}
	accepter := &fakeAccepter{}
	fake, srv, _ := sessionConnectAdapter(t, gw, accepter, func(a *slackadapter.Adapter) {
		a.OBO = perUserOBO{tokens: map[string]string{"U1": "tok", "U2": "tok-2"}}
	})
	heldStartThreads(t, gw, fake, srv)

	gw.mu.Lock()
	gw.dispatchErr = nil
	gw.mu.Unlock()
	sendEvent(t, srv, mention("U1", "and now?", "301.000", "300.000"))

	require.Eventually(t, func() bool {
		dispatched.mu.Lock()
		defer dispatched.mu.Unlock()
		return len(dispatched.msgs) == 5
	}, flowWait, 20*time.Millisecond, "the new turn and the other thread's held message run")
	time.Sleep(100 * time.Millisecond)
	dispatched.mu.Lock()
	texts := map[string]string{}
	for _, msg := range dispatched.msgs[3:] {
		texts[msg.ThreadID] = msg.Text
	}
	dispatched.mu.Unlock()
	require.Equal(t, map[string]string{"300.000": "and now?", "310.000": "and in glean?"}, texts)
	require.Equal(t, 5, gw.dispatchCount(), "the first thread's held message stays unsent")
	require.Zero(t, accepter.count(), "no elicitation is accepted")
	require.Eventually(t, func() bool {
		return strings.Count(allText(updatesIn(fake, "C1")), "<@U1> is done.") == 2
	}, flowWait, 20*time.Millisecond, "both lines settle")
	require.Empty(t, updatesIn(fake, "U2"), "another person's card is not touched")
}
