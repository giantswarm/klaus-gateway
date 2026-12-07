package slack_test

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	slackadapter "github.com/giantswarm/klaus-gateway/pkg/channels/slack"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

const helloText = "hello"

// signBody computes the x-slack-signature header value for body.
func signBody(t *testing.T, signingSecret string, body []byte) (ts, sig string) {
	t.Helper()
	ts = fmt.Sprintf("%d", time.Now().Unix())
	base := "v0:" + ts + ":" + string(body)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	mac.Write([]byte(base))
	sig = "v0=" + hex.EncodeToString(mac.Sum(nil))
	return ts, sig
}

// --- VerifySignature ---

func TestVerifySignature_Valid(t *testing.T) {
	body := []byte(`{"type":"url_verification","challenge":"abc"}`)
	ts, sig := signBody(t, "test-secret", body)
	h := http.Header{}
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", sig)
	require.NoError(t, slackadapter.VerifySignature("test-secret", h, body))
}

func TestVerifySignature_InvalidSig(t *testing.T) {
	body := []byte(`{}`)
	ts, _ := signBody(t, "test-secret", body)
	h := http.Header{}
	h.Set("X-Slack-Request-Timestamp", ts)
	h.Set("X-Slack-Signature", "v0=badbad")
	require.Error(t, slackadapter.VerifySignature("test-secret", h, body))
}

func TestVerifySignature_StaleTimestamp(t *testing.T) {
	body := []byte(`{}`)
	stale := fmt.Sprintf("%d", time.Now().Add(-10*time.Minute).Unix())
	base := "v0:" + stale + ":" + string(body)
	mac := hmac.New(sha256.New, []byte("test-secret"))
	mac.Write([]byte(base))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))
	h := http.Header{}
	h.Set("X-Slack-Request-Timestamp", stale)
	h.Set("X-Slack-Signature", sig)
	require.Error(t, slackadapter.VerifySignature("test-secret", h, body))
}

func TestVerifySignature_MissingHeaders(t *testing.T) {
	require.Error(t, slackadapter.VerifySignature("s", http.Header{}, []byte("x")))
}

// --- StripMention ---

func TestStripMention(t *testing.T) {
	cases := []struct {
		in, want string
	}{
		{"<@U12345> " + helloText, helloText},
		{"<@U12345>" + helloText, helloText},
		{"<@BOT> hi there", "hi there"},
		{"no mention here", "no mention here"},
		{"", ""},
		// Non-mention angle-bracket tokens are message content, not mention noise.
		{"<@BOT> <https://grafana.example/alert/123> explain this", "<https://grafana.example/alert/123> explain this"},
		{"<https://example.com|link> hi", "<https://example.com|link> hi"},
		{"<#C123|general> hello", "<#C123|general> hello"},
		{"<@U1><@U2> hi", "hi"},
	}
	for _, tc := range cases {
		t.Run(tc.in, func(t *testing.T) {
			require.Equal(t, tc.want, slackadapter.StripMention(tc.in))
		})
	}
}

// --- Events API handler ---

// channelMode configures the adapter to serve channels and redirect DMs. Used
// by tests that drive the adapter through a channel app_mention. The harness
// otherwise defaults to DM-only (see newEventsAdapter), since most tests use a
// 1:1 DM as a single-permitted-user surface.
func channelMode(a *slackadapter.Adapter) {
	a.DMMode = slackadapter.DMModeRedirect
	a.ChannelMode = slackadapter.ChannelModeAll
}

func newEventsAdapter(t *testing.T, gw channels.Gateway, fakeAPIBase string, opts ...func(*slackadapter.Adapter)) (*slackadapter.Adapter, *httptest.Server) {
	t.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	return newEventsAdapterIn(t, ctx, cancel, gw, fakeAPIBase, opts...)
}

// newEventsAdapterIn is newEventsAdapter started with ctx, which cancel ends:
// the process signal, for a test of what the adapter does once told to stop.
func newEventsAdapterIn(t *testing.T, ctx context.Context, cancel context.CancelFunc, gw channels.Gateway, fakeAPIBase string, opts ...func(*slackadapter.Adapter)) (*slackadapter.Adapter, *httptest.Server) {
	t.Helper()
	secrets := slackadapter.Secrets{ //nolint:gosec // G101 dummy values used only in tests
		BotToken:      "dummy-bot-token",
		SigningSecret: "signing-secret",
	}
	a := &slackadapter.Adapter{
		Mode:         slackadapter.ModeEvents,
		Secrets:      secrets,
		APIBase:      fakeAPIBase,
		DefaultAgent: "test-agent",
		// Default to serving DMs only: most tests drive the adapter through a
		// 1:1 DM. Channel-driven tests opt into channelMode.
		DMMode:      slackadapter.DMModeServe,
		ChannelMode: slackadapter.ChannelModeNone,
	}
	for _, opt := range opts {
		opt(a)
	}
	require.NoError(t, a.Start(ctx, gw))
	r := chi.NewRouter()
	a.Mount(r)
	ts := httptest.NewServer(r)
	// Cancel the adapter context first so dispatch goroutines exit, then close the HTTP server.
	t.Cleanup(cancel)
	t.Cleanup(ts.Close)
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	return a, ts
}

func TestEventsHandler_URLVerification(t *testing.T) {
	_, srv := newEventsAdapter(t, &stubGateway{}, "")

	body := []byte(`{"type":"url_verification","challenge":"test-challenge-xyz"}`)
	stamp, sig := signBody(t, "signing-secret", body)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	var got map[string]string
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(t, "test-challenge-xyz", got["challenge"])
}

func TestEventsHandler_InvalidSignature(t *testing.T) {
	_, srv := newEventsAdapter(t, &stubGateway{}, "")

	body := []byte(`{"type":"url_verification","challenge":"x"}`)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("X-Slack-Request-Timestamp", fmt.Sprintf("%d", time.Now().Unix()))
	req.Header.Set("X-Slack-Signature", "v0=badsig")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
}

func TestEventsHandler_AppMentionDispatch(t *testing.T) {
	var mu sync.Mutex
	var capturedMessages []channels.InboundMessage

	gw := &stubGateway{
		onDispatch: func(msg channels.InboundMessage) {
			mu.Lock()
			capturedMessages = append(capturedMessages, msg)
			mu.Unlock()
		},
	}

	// Fake Slack API server: returns ok=true for postMessage and chatUpdate.
	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	// Registered before the adapter, so it closes after the adapter has stopped
	// (cleanups run last-registered-first): a winding-down turn never posts
	// into a closed server.
	t.Cleanup(fakeSlack.Close)

	_, srv := newEventsAdapter(t, gw, fakeSlack.URL, channelMode)
	gw.openConversation(t, "C456", "1234.5678", "U123", "test-agent")

	payload := `{
		"type":"event_callback",
		"event":{
			"type":"app_mention",
			"user":"U123",
			"text":"<@BOT> hello",
			"channel":"C456",
			"ts":"1234.5678"
		}
	}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	// Wait for the async goroutine to fire.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(capturedMessages) > 0
	}, flowWait, 50*time.Millisecond, "expected dispatch to fire")

	mu.Lock()
	got := capturedMessages[0]
	mu.Unlock()
	require.Equal(t, "slack", got.Channel)
	require.Equal(t, "C456", got.ChannelID)
	require.Equal(t, "U123", got.SenderID, "SenderID carries the raw Slack user ID for access control")
	require.Equal(t, helloText, got.Text)
	require.Equal(t, "test-agent", got.AgentRef, "AgentRef is the thread's agent")
}

func TestEventsHandler_RedeliveredEventDropped(t *testing.T) {
	var dispatched atomic.Int32
	gw := &stubGateway{
		onDispatch: func(channels.InboundMessage) { dispatched.Add(1) },
	}

	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	_, srv := newEventsAdapter(t, gw, fakeSlack.URL)
	gw.openConversation(t, "C456", "1234.5678", "U123", "test-agent")

	body := []byte(`{
		"type":"event_callback",
		"event":{"type":"app_mention","user":"U123","text":"<@BOT> hello","channel":"C456","ts":"1234.5678"}
	}`)
	stamp, sig := signBody(t, "signing-secret", body)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	req.Header.Set("X-Slack-Retry-Num", "1")
	req.Header.Set("X-Slack-Retry-Reason", "http_timeout")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)
	require.Equal(t, "1", resp.Header.Get("X-Slack-No-Retry"))

	time.Sleep(200 * time.Millisecond)
	require.Zero(t, dispatched.Load(), "redelivered event must not start a duplicate turn")
}

// A newcomer who posts into a thread that already has an initiator is gated:
// their message does not reach the agent until the initiator approves them. The
// initiator's own launching mention dispatches normally.
func TestEventsHandler_NewcomerGatedAfterInitiator(t *testing.T) {
	gw := &stubGateway{}

	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	ctx, cancel := context.WithCancel(context.Background())
	a := &slackadapter.Adapter{
		Mode:         slackadapter.ModeEvents,
		Secrets:      slackadapter.Secrets{BotToken: "dummy-bot-token", SigningSecret: "signing-secret"}, //nolint:gosec
		APIBase:      fakeSlack.URL,
		DefaultAgent: "test-agent",
	}
	require.NoError(t, a.Start(ctx, gw))
	r := chi.NewRouter()
	a.Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(cancel)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	send := func(payload string) {
		body := []byte(payload)
		stamp, sig := signBody(t, "signing-secret", body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Slack-Request-Timestamp", stamp)
		req.Header.Set("X-Slack-Signature", sig)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	// U001 opened the thread's conversation and owns it.
	gw.openConversation(t, "C1", "111.222", "U001", "test-agent")
	send(`{"type":"event_callback","event":{"type":"app_mention","user":"U001","text":"<@BOT> hi","channel":"C1","ts":"111.222"}}`)
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 50*time.Millisecond, "the initiator's mention is dispatched")

	// U999 tries to instruct in the same thread: gated, not dispatched.
	send(`{"type":"event_callback","event":{"type":"app_mention","user":"U999","text":"<@BOT> me too","channel":"C1","ts":"333.444","thread_ts":"111.222"}}`)
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, 1, gw.dispatchCount(), "a newcomer must not reach the agent until approved")
}

// --- Batched writer via fake Slack API ---

func TestBatchedWriter_FlushesContent(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{
			{Content: helloText},
			{Content: " world"},
			{Done: true},
		},
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	gw.openConversation(t, "C1", "111.222", "U123", "test-agent")

	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> go","channel":"C1","ts":"111.222"}}`)

	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "hello world")
	}, flowWait, 20*time.Millisecond, "the answer is streamed")
}

// --- OBO injection ---

// fakeOBO is a test OBOTokenSource: it returns token for the configured Slack
// user and musterlink.ErrNotLinked for anyone else. When tokenErr is set it is
// returned for the linked user instead (a transient token-mint failure).
type fakeOBO struct {
	linkedUser string
	token      string
	tokenErr   error

	mu           sync.Mutex
	unlinked     []string
	linkURL      string
	notYetLinked bool // when true, linkedUser is treated as unlinked until completeLink
}

func (f *fakeOBO) TokenFor(_ context.Context, slackUserID string) (string, error) {
	f.mu.Lock()
	notYet := f.notYetLinked
	f.mu.Unlock()
	if slackUserID == f.linkedUser && !notYet {
		if f.tokenErr != nil {
			return "", f.tokenErr
		}
		return f.token, nil
	}
	return "", musterlink.ErrNotLinked
}

// completeLink flips the user from unlinked to linked, simulating a finished
// sign-in flow.
func (f *fakeOBO) completeLink() {
	f.mu.Lock()
	f.notYetLinked = false
	f.mu.Unlock()
}

func (f *fakeOBO) LinkURL(slackUserID string) string {
	if f.linkURL != "" {
		return f.linkURL
	}
	return "https://gw.example.com/auth/slack/link?u=signed-" + slackUserID
}

func (f *fakeOBO) Unlink(slackUserID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.unlinked = append(f.unlinked, slackUserID)
	return nil
}

// dispatchAndCaptureOBO posts an app_mention from slackUser and returns the
// InboundMessage seen by the gateway, with the adapter's OBO source set to obo.
func dispatchAndCaptureOBO(t *testing.T, obo slackadapter.OBOTokenSource, slackUser string) channels.InboundMessage {
	t.Helper()
	var mu sync.Mutex
	var captured []channels.InboundMessage
	gw := &stubGateway{onDispatch: func(msg channels.InboundMessage) {
		mu.Lock()
		captured = append(captured, msg)
		mu.Unlock()
	}}

	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "users.info") {
			_, _ = fmt.Fprintf(w, `{"ok":true,"user":{"profile":{"email":"u@example.com"}}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	ctx, cancel := context.WithCancel(context.Background())
	a := &slackadapter.Adapter{
		Mode:         slackadapter.ModeEvents,
		Secrets:      slackadapter.Secrets{BotToken: "dummy-bot-token", SigningSecret: "signing-secret"}, //nolint:gosec
		APIBase:      fakeSlack.URL,
		DefaultAgent: "test-agent",
		OBO:          obo,
	}
	require.NoError(t, a.Start(ctx, gw))
	r := chi.NewRouter()
	a.Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(cancel)
	t.Cleanup(srv.Close)
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	gw.openConversation(t, "C1", "111.222", slackUser, "test-agent")

	payload := fmt.Sprintf(`{"type":"event_callback","event":{"type":"app_mention","user":%q,"text":"<@BOT> hi","channel":"C1","ts":"111.222"}}`, slackUser)
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) > 0
	}, flowWait, 50*time.Millisecond, "expected dispatch to fire")

	mu.Lock()
	defer mu.Unlock()
	return captured[0]
}

func TestDispatch_OBO_LinkedUserSetsBearerToken(t *testing.T) {
	got := dispatchAndCaptureOBO(t, &fakeOBO{linkedUser: "U123", token: "human-muster-token"}, "U123")
	require.Equal(t, "human-muster-token", got.BearerToken, "linked user's turn must carry the human muster token")
}

func TestDispatch_OBO_DisabledLeavesBearerTokenEmpty(t *testing.T) {
	got := dispatchAndCaptureOBO(t, nil, "U123")
	require.Empty(t, got.BearerToken, "with OBO disabled the turn must run as M2M")
}

// With linking enabled, an unlinked user's turn is aborted with a sign-in
// prompt and never dispatched to the agent — no silent M2M service-account
// fallback (klaus-gateway#116).
func TestDispatch_OBO_UnlinkedUserPromptsSignInAndDoesNotDispatch(t *testing.T) {
	fake := newFakeSlackAPI()

	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	a.OBO = &fakeOBO{linkedUser: "U999", token: "x", linkURL: "https://gw.example.com/auth/slack/link?u=xyz"}
	gw.openConversation(t, "C1", "111.222", "U123", "test-agent")

	payload := `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> hi","channel":"C1","ts":"111.222"}}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "unlinked user must be prompted to sign in with a real message")
	// In a channel the prompt is ephemeral to its user and carries the link;
	// the public thread notice anchors it (a thread-scoped ephemeral in a
	// thread that shows no message is never surfaced by Slack), names who the
	// thread waits for, and never carries the link (klaus-gateway#185).
	prompt := fake.pathCalls("chat.postEphemeral")[0]
	require.Equal(t, "111.222", prompt.params["thread_ts"])
	require.Equal(t, "U123", prompt.params["user"])
	posts := threadPosts(fake.pathCalls("chat.postMessage"))
	notice := posts[0]
	require.Equal(t, "111.222", notice.params["thread_ts"])
	require.Contains(t, allText(posts), "Waiting for <@U123> to sign in to Giant Swarm (the sign-in link is in a direct message from the app)",
		"the notice says where the link waits for a person whose client was closed")
	require.NotContains(t, allText(posts), "http")
	// The ephemeral reaches only an open Slack client, so the card also waits
	// in the person's DM (klaus-gateway#406).
	dms := dmPosts(fake.pathCalls("chat.postMessage"))
	require.Len(t, dms, 1)
	require.Equal(t, "U123", dms[0].params["channel"])
	require.Contains(t, allBlockText(dms), "https://gw.example.com/auth/slack/link?u=xyz")
	require.Contains(t, allBlockText(dms), "Asked in a thread in \\u003c#C1\\u003e", "the DM card names where the sign-in was asked for")
	require.Zero(t, gw.dispatchCount(), "unlinked turn must not reach the agent (no M2M fallback)")
}

// An unlinked user's message is parked while they sign in and replayed through
// dispatch once linked, so the question is answered without being re-typed.
func TestDispatch_OBO_ParksUnlinkedMessageAndReplaysAfterLink(t *testing.T) {
	var mu sync.Mutex
	var captured []channels.InboundMessage
	gw := &stubGateway{onDispatch: func(msg channels.InboundMessage) {
		mu.Lock()
		captured = append(captured, msg)
		mu.Unlock()
	}}
	fake := newFakeSlackAPI()
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	obo := &fakeOBO{linkedUser: "U123", token: "human-token", notYetLinked: true, linkURL: "https://gw.example.com/link"}
	a.OBO = obo
	gw.openConversation(t, "C1", "111.222", "U123", "test-agent")

	payload := `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> what is failing?","channel":"C1","ts":"111.222"}}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "unlinked user must be prompted to sign in")
	require.Zero(t, gw.dispatchCount(), "the message must be parked, not dispatched, before linking")

	// The user completes sign-in; the callback hook replays the parked message.
	obo.completeLink()
	a.OnUserLinked(context.Background(), "U123", "u123@example.com")

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) == 1
	}, flowWait, 50*time.Millisecond, "the parked message must replay after linking")
	mu.Lock()
	got := captured[0]
	mu.Unlock()
	require.Equal(t, "human-token", got.BearerToken, "the replayed turn carries the human muster token")
	require.Contains(t, got.Text, "what is failing?")

	// A channel prompt is ephemeral, so the completed link is confirmed with a
	// fresh ephemeral to the same user. The email is not echoed in-thread; it is
	// confirmed on the private browser success page. The agent is never named
	// here: the replay's own output is the handoff signal.
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), "Signed in")
	}, flowWait, 50*time.Millisecond, "the link completion is confirmed to the user")
	var confirm recordedCall
	for _, call := range fake.pathCalls("chat.postEphemeral") {
		if text, _ := call.params["text"].(string); strings.Contains(text, "Signed in") {
			confirm = call
		}
	}
	text, _ := confirm.params["text"].(string)
	require.Equal(t, "U123", confirm.params["user"], "the confirmation reaches the linked user only")
	require.NotContains(t, text, "@", "the confirmation carries no email")
	require.NotContains(t, text, "test-agent", "the confirmation must not name the agent")
}

// multiUserOBO is a test OBOTokenSource with independent per-user link state, so
// a test can link one user while another stays unlinked.
type multiUserOBO struct {
	mu     sync.Mutex
	linked map[string]string // slackUser -> token
}

func (o *multiUserOBO) TokenFor(_ context.Context, slackUserID string) (string, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if tok, ok := o.linked[slackUserID]; ok {
		return tok, nil
	}
	return "", musterlink.ErrNotLinked
}

func (o *multiUserOBO) link(slackUserID, token string) {
	o.mu.Lock()
	o.linked[slackUserID] = token
	o.mu.Unlock()
}

func (o *multiUserOBO) LinkURL(string) string { return "https://gw.example.com/link" }
func (o *multiUserOBO) Unlink(string) error   { return nil }

// A newcomer who signs in mid-thread has their parked message replayed to the
// access-consent step, not dispatched to the agent: linking authenticates them,
// but the initiator must still approve before they can instruct the agent.
func TestDispatch_OBO_NewcomerReplaysToAccessPromptNotAgent(t *testing.T) {
	var mu sync.Mutex
	var captured []channels.InboundMessage
	gw := &stubGateway{onDispatch: func(msg channels.InboundMessage) {
		mu.Lock()
		captured = append(captured, msg)
		mu.Unlock()
	}}
	fake := newFakeSlackAPI()
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	obo := &multiUserOBO{linked: map[string]string{"U1": "tok1"}}
	a.OBO = obo

	send := func(payload string) {
		body := []byte(payload)
		stamp, sig := signBody(t, "signing-secret", body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Slack-Request-Timestamp", stamp)
		req.Header.Set("X-Slack-Signature", sig)
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		require.NoError(t, resp.Body.Close())
	}

	// The initiator (linked) opened the thread's conversation and is dispatched.
	gw.openConversation(t, "C1", "111.222", "U1", "test-agent")
	send(`{"type":"event_callback","event":{"type":"app_mention","user":"U1","text":"<@BOT> hi","channel":"C1","ts":"111.222"}}`)
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(captured) == 1
	}, flowWait, 50*time.Millisecond, "the initiator's turn is dispatched")

	// A newcomer (unlinked) tries to instruct in the same thread: parked + prompted
	// to sign in, not dispatched.
	send(`{"type":"event_callback","event":{"type":"app_mention","user":"U2","text":"<@BOT> me too","channel":"C1","ts":"333.444","thread_ts":"111.222"}}`)
	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "the newcomer is prompted to sign in")
	mu.Lock()
	require.Equal(t, 1, len(captured), "an unlinked newcomer must not reach the agent")
	mu.Unlock()

	// The newcomer signs in; the replay lands at the access-consent prompt
	// (ephemeral to the initiator), still not dispatched to the agent.
	obo.link("U2", "tok2")
	a.OnUserLinked(context.Background(), "U2", "u2@example.com")
	fake.waitForPath(t, "chat.postEphemeral", 1)
	mu.Lock()
	require.Equal(t, 1, len(captured), "a linked-but-unapproved newcomer must not reach the agent on replay")
	mu.Unlock()
}

// A linked user hitting a transient token-mint failure gets a clear error
// (ephemeral to them) and the turn is aborted — never run as the service account.
func TestDispatch_OBO_TokenErrorAbortsTurn(t *testing.T) {
	var mu sync.Mutex
	var messages int
	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "users.info") {
			_, _ = fmt.Fprintf(w, `{"ok":true,"user":{"profile":{"email":"u@example.com"}}}`)
			return
		}
		if strings.HasSuffix(r.URL.Path, "chat.postEphemeral") {
			mu.Lock()
			messages++
			mu.Unlock()
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeSlack.URL, channelMode)
	a.OBO = &fakeOBO{linkedUser: "U123", token: "x", tokenErr: errors.New("muster unreachable")}
	gw.openConversation(t, "C1", "111.222", "U123", "test-agent")

	payload := `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> hi","channel":"C1","ts":"111.222"}}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return messages >= 1
	}, flowWait, 50*time.Millisecond, "a transient token failure must surface an error message")
	require.Zero(t, gw.dispatchCount(), "a transient token failure must not reach the agent as the SA")
}

func TestLookupUserEmail_Caches(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "users.info") {
			mu.Lock()
			calls++
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"user":{"profile":{"email":"u@example.com"}}}`)
	}))
	defer srv.Close()

	a := &slackadapter.Adapter{
		Secrets: slackadapter.Secrets{BotToken: "dummy-bot-token"}, //nolint:gosec // G101 dummy value used only in tests
		APIBase: srv.URL,
	}
	for range 3 {
		got, err := a.LookupUserEmail(context.Background(), "U123")
		require.NoError(t, err)
		require.Equal(t, "u@example.com", got)
	}
	mu.Lock()
	defer mu.Unlock()
	require.Equal(t, 1, calls, "repeated lookups for the same user must hit users.info once")
}

// --- OBO sign-in UX ---

// captureEphemeral spins up a fake Slack API that records chat.postEphemeral
// request bodies and returns ok for everything else (placeholder, chat.update,
// users.info). It returns the server and an accessor for the captured bodies.
func captureEphemeral(t *testing.T) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var ephemeral []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "chat.postEphemeral") {
			body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
			var m map[string]any
			_ = json.Unmarshal(body, &m)
			mu.Lock()
			ephemeral = append(ephemeral, m)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "users.info") {
			_, _ = fmt.Fprintf(w, `{"ok":true,"user":{"profile":{"email":"u@example.com"}}}`)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), ephemeral...)
	}
}

func TestLogout_Unlinks(t *testing.T) {
	fakeSlack, _ := captureEphemeral(t)
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	obo := &fakeOBO{linkedUser: "U123", token: "human-token"}
	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeSlack.URL, channelMode)
	a.OBO = obo

	payload := `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> logout","channel":"C1","ts":"111.222"}}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		obo.mu.Lock()
		defer obo.mu.Unlock()
		return len(obo.unlinked) == 1 && obo.unlinked[0] == "U123"
	}, flowWait, 50*time.Millisecond, "/logout must unlink the Slack user")

	require.Zero(t, gw.dispatchCount(), "/logout must be consumed, not dispatched to the agent")
}

func TestLogin_PostsSignInPrompt(t *testing.T) {
	fake := newFakeSlackAPI()

	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	a.OBO = &fakeOBO{linkedUser: "U999", linkURL: "https://gw.example.com/auth/slack/link?u=xyz"}

	payload := `{"type":"event_callback","event":{"type":"app_mention","user":"U123","text":"<@BOT> login","channel":"C1","ts":"111.222"}}`
	body := []byte(payload)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	require.NoError(t, resp.Body.Close())

	require.Eventually(t, func() bool {
		return signInPrompted(fake)
	}, flowWait, 50*time.Millisecond, "/login must post a sign-in prompt")
	require.Zero(t, gw.dispatchCount(), "/login must be consumed, not dispatched to the agent")
}

// The account commands are plain words: Slack's composer keeps a message that
// starts with "/" for its own commands, so "logout" typed on its own is the
// command, with no slash and no mention.
func TestBareLogout_Unlinks(t *testing.T) {
	fakeSlack, _ := captureEphemeral(t)
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	obo := &fakeOBO{linkedUser: "U123", token: "human-token"}
	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeSlack.URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "111.222", "U123", "test-agent")
	sendEvent(t, srv, dmEvent("U123", "logout", "111.222"))

	require.Eventually(t, func() bool {
		obo.mu.Lock()
		defer obo.mu.Unlock()
		return len(obo.unlinked) == 1 && obo.unlinked[0] == "U123"
	}, flowWait, 50*time.Millisecond, "a plain logout must unlink the Slack user")

	require.Zero(t, gw.dispatchCount(), "a plain logout must be consumed, not dispatched to the agent")
}

// A plain "login" answers a signed-in person with their identity, the same as
// the slash form. Capitalisation and a full stop are how a person types a
// word, so they do not change what it means.
func TestBareLogin_ConfirmsSignedIn(t *testing.T) {
	fakeSlack, ephemerals := captureEphemeral(t)
	t.Cleanup(fakeSlack.Close)

	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeSlack.URL)
	a.OBO = &fakeOBO{linkedUser: "U123", token: "human-token"}

	gw.openConversation(t, "D1", "111.222", "U123", "test-agent")
	sendEvent(t, srv, dmEvent("U123", "Login.", "111.222"))

	require.Eventually(t, func() bool {
		for _, e := range ephemerals() {
			if text, _ := e["text"].(string); strings.HasPrefix(text, "Signed in") {
				return true
			}
		}
		return false
	}, flowWait, 50*time.Millisecond, "a plain login must confirm the sign-in to the caller only")

	require.Zero(t, gw.dispatchCount(), "a plain login must be consumed, not dispatched to the agent")
}

// The other surface the words serve: an unmentioned reply in a channel thread
// the bot is in. Slack sends it as a plain message, so nothing marks it as
// addressed to the bot.
func TestBareLogout_ChannelThreadReply(t *testing.T) {
	fake := newFakeSlackAPI()
	obo := &fakeOBO{linkedUser: "U123", token: "human-token"}
	gw := &stubGateway{}
	rec, _ := agingRecorder(t)
	gw.records = rec
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	a.OBO = obo

	gw.openConversation(t, "C1", "800.000", "U123", "test-agent")
	sendEvent(t, srv, mention("U123", "<@BOT> why is the cluster unhappy?", "800.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 20*time.Millisecond)
	waitThreadIdle(t, a, "800.000")

	sendEvent(t, srv, threadReply("U123", "logout", "800.001", "800.000"))

	require.Eventually(t, func() bool {
		obo.mu.Lock()
		defer obo.mu.Unlock()
		return len(obo.unlinked) == 1
	}, flowWait, 50*time.Millisecond, "a plain logout in a channel thread must unlink the Slack user")

	require.Equal(t, 1, gw.dispatchCount(), "the word must not reach the agent as a turn")
}

// The word is read before dispatch, so a thread with a turn running answers
// the command instead of the busy notice.
func TestBareLogout_DuringRunningTurn(t *testing.T) {
	fake := newFakeSlackAPI()
	hold := make(chan struct{})
	defer close(hold)
	obo := &fakeOBO{linkedUser: "U1", token: "human-token"}
	gw := &stubGateway{hold: hold}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "700.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "long task", "700.000"))
	fake.waitForPath(t, "reactions.add", 1)
	waitTurnStreaming(t, fake)

	sendEvent(t, srv, dmThreadEvent("U1", "logout", "701.000", "700.000"))

	require.Eventually(t, func() bool {
		obo.mu.Lock()
		defer obo.mu.Unlock()
		return len(obo.unlinked) == 1
	}, flowWait, 50*time.Millisecond, "a running turn must not hide the command")

	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Still answering",
		"the command is answered, not bounced as busy")
	require.Equal(t, 1, gw.dispatchCount(), "the word must not reach the agent as a turn")
}

// A thread paused on a question keeps the word for its answer: one word is the
// shape the question asks for, and the paused task has to be resolved. The
// command is reachable there as /login after a mention.
func TestBareCommand_PausedQuestionKeepsTheWord(t *testing.T) {
	fake := newFakeSlackAPI()
	obo := &fakeOBO{linkedUser: "U1", token: "human-token"}
	var mu sync.Mutex
	var answers []channels.InboundMessage
	gw := &stubGateway{
		onDispatch: func(msg channels.InboundMessage) {
			mu.Lock()
			answers = append(answers, msg)
			mu.Unlock()
		},
		sendQueue: [][]channels.OutboundDelta{
			{{Kind: channels.DeltaPrompt, TaskID: "task-1", Prompt: &channels.HitlPrompt{
				ToolName:  channels.AskUserToolName,
				Questions: []channels.HitlQuestion{{Question: "Which account do you use?"}},
			}}},
			{{Content: "done"}, {Done: true}},
		},
	}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "930.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "set me up", "930.000"))
	fake.waitForPath(t, "chat.postMessage", 1) // the question is up

	sendEvent(t, srv, dmThreadEvent("U1", "logout", "931.000", "930.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"the answer must reach the paused task")

	mu.Lock()
	defer mu.Unlock()
	last := answers[len(answers)-1]
	require.Equal(t, "task-1", last.TaskID, "the answer resumes the question's task")
	require.NotNil(t, last.Decision, "the word is read as the answer, not as a command")

	obo.mu.Lock()
	defer obo.mu.Unlock()
	require.Empty(t, obo.unlinked, "an answer to a question must not sign the person out")
}

// The exception holds for every command word, not only the account ones: the
// gateway serves usage from itself, and a paused question still keeps it.
func TestBareCommand_PausedQuestionKeepsUsage(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{
		{{Kind: channels.DeltaPrompt, TaskID: "task-1", Prompt: &channels.HitlPrompt{
			ToolName:  channels.AskUserToolName,
			Questions: []channels.HitlQuestion{{Question: "Which report do you mean?"}},
		}}},
		{{Content: "done"}, {Done: true}},
	}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "990.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "report on it", "990.000"))
	fake.waitForPath(t, "chat.postMessage", 1) // the question is up

	sendEvent(t, srv, dmThreadEvent("U1", "usage", "991.000", "990.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"the answer must reach the paused task")

	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Token usage",
		"the word answered the question instead of reporting tokens")
}

// A question needs no card to be a question. A turn can pause with no
// structured prompt, and a typed reply then reaches the agent as the answer
// itself, so the word belongs to that answer too.
func TestBareCommand_PausedQuestionWithoutACardKeepsTheWord(t *testing.T) {
	fake := newFakeSlackAPI()
	obo := &fakeOBO{linkedUser: "U1", token: "human-token"}
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{
		{{Kind: channels.DeltaPrompt, TaskID: "task-1", Content: "Which account should I use?"}},
		{{Content: "done"}, {Done: true}},
	}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "970.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "set me up", "970.000"))
	fake.waitForPath(t, "chat.postMessage", 1) // the question is up, without a card

	sendEvent(t, srv, dmThreadEvent("U1", "logout", "971.000", "970.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"the answer must reach the paused task")

	obo.mu.Lock()
	defer obo.mu.Unlock()
	require.Empty(t, obo.unlinked, "an answer to a question must not sign the person out")
}

// An approval card is not a question. Any text beside it is read as a
// rejection carrying that text, so the word stays the command: the person is
// signed out and the card is left for them to decide.
func TestBareCommand_ApprovalCardIsNotAQuestion(t *testing.T) {
	fake := newFakeSlackAPI()
	obo := &fakeOBO{linkedUser: "U1", token: "human-token"}
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{
		{{Kind: channels.DeltaPrompt, TaskID: "task-1", Prompt: &channels.HitlPrompt{ToolName: "restart_service", Hint: "Restart api-server?"}}},
		{{Content: "done"}, {Done: true}},
	}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "960.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "restart it", "960.000"))
	fake.waitForPath(t, "chat.postMessage", 1) // the approval card is up

	sendEvent(t, srv, dmThreadEvent("U1", "logout", "961.000", "960.000"))

	require.Eventually(t, func() bool {
		obo.mu.Lock()
		defer obo.mu.Unlock()
		return len(obo.unlinked) == 1
	}, flowWait, 50*time.Millisecond, "the word beside an approval card signs the person out")

	require.Equal(t, 1, gw.dispatchCount(), "the tool call is not rejected with the word as its reason")
}

// A word beside an upload is that file's caption. Consuming it would drop the
// file without a word to its sender.
func TestBareCommand_AttachmentCaptionReachesTheAgent(t *testing.T) {
	fake := newFakeSlackAPI()
	obo := &fakeOBO{linkedUser: "U1", token: "human-token"}
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "seen"}, {Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "940.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "here is the screenshot", "940.000"))
	fake.waitForPath(t, "reactions.remove", 1)
	sendEvent(t, srv, dmThreadFileEvent("U1", "logout", "941.000", "940.000", "login-page.png"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"a captioned upload must reach the agent")

	obo.mu.Lock()
	defer obo.mu.Unlock()
	require.Empty(t, obo.unlinked, "a caption must not sign the person out")
}

// A gateway without sign-in serves neither account word: its help reply
// lists no account command, so the word is a message like any other.
func TestBareCommand_WithoutSignInReachesTheAgent(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "hi"}, {Done: true}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "950.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "login", "950.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 50*time.Millisecond,
		"without sign-in the word belongs to the agent")
}

// The thread commands are words too: a message that is only "usage" answers
// with the thread's token report.
func TestBareUsage_AnswersInThread(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "980.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "Usage?", "980.000"))

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Token usage")
	}, flowWait, 50*time.Millisecond, "a plain usage must answer with the token report")

	require.Zero(t, gw.dispatchCount(), "a plain usage must be consumed, not dispatched to the agent")
}

// A message that is only "help" answers with the command list, the same as
// /help after a mention.
func TestBareHelp_AnswersWithTheCommandList(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	// A new chat, with no conversation: the word is still the command, and
	// its reply is the plain help, not the one a message that found no
	// conversation gets.
	sendEvent(t, srv, dmEvent("U1", "help", "981.000"))

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Commands: ")
	}, flowWait, 50*time.Millisecond, "a plain help must answer with the command list")

	require.Len(t, fake.pathCalls("chat.postMessage"), 1, "help is posted once")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "No conversation is open here",
		"the command's reply carries no no-conversation lead")
	require.Zero(t, gw.dispatchCount(), "a plain help must be consumed, not dispatched to the agent")
	_, ok, err := gw.rec().ThreadRecord(context.Background(), "slack", "D1", "981.000")
	require.NoError(t, err)
	require.False(t, ok, "help writes no row")
}

// "agents" lists the roster, the listing a bare /agent posts. Starting a
// conversation moves to the app's own slash command and the shortcut, so the
// listing is the one thing the word has to carry.
func TestBareAgents_ListsTheRoster(t *testing.T) {
	fake := newFakeSlackAPI()
	cards := &fakeCards{known: map[string]string{"kagent/sre-agent": "SRE Agent"}}
	roster := &fakeRoster{agents: []pkga2a.AgentInfo{{Name: "sre-agent", Namespace: "kagent"}}}
	gw := &stubGateway{}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, withSelection(roster, cards))

	sendEvent(t, srv, dmEvent("U1", "Agents?", "1000.000"))

	require.Eventually(t, func() bool {
		posted := allBlockText(fake.pathCalls("chat.postMessage"))
		return strings.Contains(posted, "Available agents") && strings.Contains(posted, "agent_select")
	}, flowWait, 50*time.Millisecond, "a plain agents must post the roster with its Select buttons")

	require.Zero(t, gw.dispatchCount(), "the listing must not reach the agent as a turn")
}

// A gateway with no roster source cannot list anything, and its help reply
// names no agent command, so the word belongs to the agent there.
func TestBareAgents_WithoutARosterReachesTheAgent(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "hi"}, {Done: true}}}
	// A card client alone cannot list agents, so only the roster half of the
	// gate keeps the word from being a command.
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, func(a *slackadapter.Adapter) { a.AgentCards = &fakeCards{} })
	require.Nil(t, a.Roster, "this gateway lists no agents")

	gw.openConversation(t, "D1", "1001.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "agents", "1001.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 50*time.Millisecond,
		"without a roster the word belongs to the agent")
}

// The exceptions hold for the new word too: a thread paused on a question
// keeps it for the answer.
func TestBareAgents_PausedQuestionKeepsTheWord(t *testing.T) {
	fake := newFakeSlackAPI()
	cards := &fakeCards{known: map[string]string{"kagent/sre-agent": "SRE Agent"}}
	roster := &fakeRoster{agents: []pkga2a.AgentInfo{{Name: "sre-agent", Namespace: "kagent"}}}
	gw := &stubGateway{sendQueue: [][]channels.OutboundDelta{
		{{Kind: channels.DeltaPrompt, TaskID: "task-1", Prompt: &channels.HitlPrompt{
			ToolName:  channels.AskUserToolName,
			Questions: []channels.HitlQuestion{{Question: "Which list do you mean?"}},
		}}},
		{{Content: "done"}, {Done: true}},
	}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, withSelection(roster, cards))

	gw.openConversation(t, "D1", "1002.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "list them", "1002.000"))
	fake.waitForPath(t, "chat.postMessage", 1) // the question is up

	sendEvent(t, srv, dmThreadEvent("U1", "agents", "1003.000", "1002.000"))

	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"the answer must reach the paused task")

	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Available agents",
		"the word answered the question instead of listing the roster")
}

// A word the gateway does not own, and a sentence that only contains one,
// stay messages for the agent.
func TestBareCommand_OnlyTheWordAlone(t *testing.T) {
	fakeSlack, _ := captureEphemeral(t)
	t.Cleanup(fakeSlack.Close)

	obo := &fakeOBO{linkedUser: "U123", token: "human-token"}
	gw := &stubGateway{}
	a, srv := newEventsAdapter(t, gw, fakeSlack.URL)
	a.OBO = obo

	gw.openConversation(t, "D1", "111.222", "U123", "test-agent")
	sendEvent(t, srv, dmEvent("U123", "how do I login to the cluster?", "111.222"))

	require.Eventually(t, func() bool {
		return gw.dispatchCount() == 1
	}, flowWait, 50*time.Millisecond, "a question that contains the word must reach the agent")

	obo.mu.Lock()
	defer obo.mu.Unlock()
	require.Empty(t, obo.unlinked, "the question must not sign the person out")
}

// --- stubGateway ---

type stubGateway struct {
	mu              sync.Mutex
	dispatchCount_  int
	reconcileCount_ int
	onDispatch      func(channels.InboundMessage)
	// dispatchErr, when set, is returned by every SendCompletion call.
	dispatchErr error
	deltas      []channels.OutboundDelta
	// sendQueue, when non-empty, supplies a distinct delta set per SendCompletion
	// call (popped in order), so a test can drive a multi-step turn such as a
	// prompt followed by its auto-approved continuation. Falls back to deltas.
	sendQueue [][]channels.OutboundDelta
	// hold, when non-nil, keeps a turn in flight: SendCompletion streams deltas
	// then blocks until hold is closed, so a test can hold the per-thread slot.
	hold chan struct{}
	// afterHold is streamed by the next turn once hold is closed, and taken by
	// it: a turn that writes, waits, then pauses on a prompt.
	afterHold []channels.OutboundDelta
	// interDeltaDelay, when set, pauses between streamed deltas so the
	// writer's batch ticker can flush mid-turn (e.g. content before an error).
	interDeltaDelay time.Duration
	// onReconcileBinding, when set, backs ReconcileBinding; nil reports the
	// binding as unverified.
	onReconcileBinding func(channels.InboundMessage) channels.BindingResult
	// onResetSession, when set, backs ResetSession; nil reports the reset as
	// unavailable (false, nil).
	onResetSession func(channels.InboundMessage) (bool, error)
	// failSends makes the next N SendCompletion calls return an error, so a test
	// can drive the resume-failure paths.
	failSends int
	// failSendsAfter delays failSends past this many leading successful sends, so
	// a test can fail an in-turn resume (e.g. an auto-approved continuation) that
	// follows an initial successful send within the same turn.
	failSendsAfter int
	// sendCauses records, per SendCompletion whose context ended before the
	// deltas were consumed, the context cause it ended with (a shutdown names
	// channels.ErrShutdown; a /stop is a plain cancellation).
	sendCauses []error
	// delivered counts the deltas the adapter has actually taken off the
	// stream. A turn is dispatched before its first delta is read, so a test
	// that needs the content to be in the writer (a shutdown flush, say)
	// waits on this rather than on the dispatch.
	delivered int
	// resumes, when set, backs the restart-recovery capability (TurnDeliveryRecords,
	// TurnDeliveryRecord, RecoverTurnDelivery); nil reports no turns left running.
	resumes *stubResumes
	// records backs the thread-record capability. Two adapters sharing one
	// recorder simulate a restart with a surviving routing store.
	records *slackadapter.MemoryRecorder
	// recordsErr, when set, fails every thread-record read and write: a
	// routing store that is down.
	recordsErr error
}

// rec is the stub's thread recorder, created on first use.
func (s *stubGateway) rec() *slackadapter.MemoryRecorder {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.records == nil {
		s.records = slackadapter.NewMemoryRecorder()
	}
	return s.records
}

// openConversation writes the thread row the agent picker leaves behind when
// it opens a conversation in threadID of channelID: user as the thread's
// initiator and agent as its agent. Only the picker opens a conversation (a
// mention or a new chat is answered with the help), and its own path is
// proved by the picker tests; a test of what happens inside a conversation
// starts from this state and drives the thread with plain messages.
func (s *stubGateway) openConversation(t *testing.T, channelID, threadID, user, agent string) {
	t.Helper()
	openConversationIn(t, s.rec(), channelID, threadID, user, agent)
}

// openConversationIn is openConversation on any thread recorder, for a test
// that drives the adapter with a real Facade.
func openConversationIn(t *testing.T, rec channels.Gateway, channelID, threadID, user, agent string) {
	t.Helper()
	require.NoError(t, rec.UpdateThreadRecord(context.Background(), "slack", channelID, threadID, func(e *store.Entry, _ bool) bool {
		e.Initiator, e.AgentRef = user, agent
		return true
	}))
}

func (s *stubGateway) ThreadRecord(ctx context.Context, ch, cid, tid string) (store.Entry, bool, error) {
	if s.recordsErr != nil {
		return store.Entry{}, false, s.recordsErr
	}
	return s.rec().ThreadRecord(ctx, ch, cid, tid)
}

func (s *stubGateway) UpdateThreadRecord(ctx context.Context, ch, cid, tid string, mutate func(e *store.Entry, found bool) bool) error {
	if s.recordsErr != nil {
		return s.recordsErr
	}
	return s.rec().UpdateThreadRecord(ctx, ch, cid, tid, mutate)
}

func (s *stubGateway) ThreadRecords(ctx context.Context, ch string) ([]store.KeyEntry, error) {
	if s.recordsErr != nil {
		return nil, s.recordsErr
	}
	return s.rec().ThreadRecords(ctx, ch)
}

func (s *stubGateway) ThreadState(ctx context.Context, ch, cid, tid string) (channels.ThreadState, error) {
	if s.recordsErr != nil {
		return channels.ThreadState{}, s.recordsErr
	}
	return s.rec().ThreadState(ctx, ch, cid, tid)
}

// stubResumes is the stubGateway's record of turns a previous process left
// running: the turns TurnDeliveryRecords lists (and TurnDeliveryRecord finds by thread),
// the deltas RecoverTurnDelivery streams for each task, and what was resumed.
type stubResumes struct {
	turns        []channels.TurnDeliveryRecord
	deltas       map[string][]channels.OutboundDelta // task id -> deltas
	resumeErr    error
	listFailures int // TurnDeliveryRecords fails this many times before it answers
	durable      bool
	resumed      []channels.InboundMessage
	resumedTasks []string
}

func (s *stubGateway) RecoversDeliveryAfterRestart() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.resumes != nil && s.resumes.durable
}

func (s *stubGateway) TurnDeliveryRecords(_ context.Context, channel string) ([]channels.TurnDeliveryRecord, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resumes == nil {
		return nil, nil
	}
	if s.resumes.listFailures > 0 {
		s.resumes.listFailures--
		return nil, errors.New("stub: routing store unreachable")
	}
	var out []channels.TurnDeliveryRecord
	for _, t := range s.resumes.turns {
		if t.Msg.Channel == channel {
			out = append(out, t)
		}
	}
	return out, nil
}

func (s *stubGateway) TurnDeliveryRecord(_ context.Context, msg channels.InboundMessage) (channels.TurnDeliveryRecord, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.resumes == nil {
		return channels.TurnDeliveryRecord{}, false, nil
	}
	for _, t := range s.resumes.turns {
		if t.Msg.Channel == msg.Channel && t.Msg.ChannelID == msg.ChannelID && t.Msg.ThreadID == msg.ThreadID {
			return t, true, nil
		}
	}
	return channels.TurnDeliveryRecord{}, false, nil
}

func (s *stubGateway) CancelTurn(context.Context, channels.InboundMessage, string) error {
	return errors.New("stub: no cancels configured")
}

func (s *stubGateway) AcknowledgeDelivery(context.Context, channels.InboundMessage, string) error {
	return nil
}

func (s *stubGateway) RecoverTurnDelivery(ctx context.Context, msg channels.InboundMessage, taskID string) (<-chan channels.OutboundDelta, error) {
	s.mu.Lock()
	if s.resumes == nil {
		s.mu.Unlock()
		return nil, errors.New("stub: no resumes configured")
	}
	if err := s.resumes.resumeErr; err != nil {
		s.mu.Unlock()
		return nil, err
	}
	s.resumes.resumed = append(s.resumes.resumed, msg)
	s.resumes.resumedTasks = append(s.resumes.resumedTasks, taskID)
	deltas := s.resumes.deltas[taskID]
	// The record is consumed: a later lookup finds no turn left running.
	kept := s.resumes.turns[:0]
	for _, t := range s.resumes.turns {
		if t.TaskID != taskID {
			kept = append(kept, t)
		}
	}
	s.resumes.turns = kept
	s.mu.Unlock()
	ch := make(chan channels.OutboundDelta)
	go func() {
		defer close(ch)
		for _, d := range deltas {
			if d.TaskID == "" {
				d.TaskID = taskID
			}
			select {
			case ch <- d:
			case <-ctx.Done():
				return
			}
		}
	}()
	return ch, nil
}

// deliveredDeltas returns how many deltas the adapter has taken off the
// streams of this gateway.
func (s *stubGateway) deliveredDeltas() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.delivered
}

// sendCauseList returns the recorded context causes of the ended sends.
func (s *stubGateway) sendCauseList() []error {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]error(nil), s.sendCauses...)
}

func (s *stubGateway) reconcileCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.reconcileCount_
}

func (s *stubGateway) ResetSession(_ context.Context, msg channels.InboundMessage) (bool, error) {
	s.mu.Lock()
	cb := s.onResetSession
	s.mu.Unlock()
	if cb == nil {
		return false, nil
	}
	return cb(msg)
}

func (s *stubGateway) ReconcileBinding(_ context.Context, msg channels.InboundMessage) channels.BindingResult {
	s.mu.Lock()
	s.reconcileCount_++
	cb := s.onReconcileBinding
	s.mu.Unlock()
	if cb == nil {
		return channels.BindingUnverified
	}
	return cb(msg)
}

func (s *stubGateway) dispatchCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dispatchCount_
}

func (s *stubGateway) SendCompletion(ctx context.Context, msg channels.InboundMessage) (<-chan channels.OutboundDelta, error) {
	s.mu.Lock()
	s.dispatchCount_++
	cb := s.onDispatch
	dispatchErr := s.dispatchErr
	s.mu.Unlock()
	if cb != nil {
		cb(msg)
	}
	if dispatchErr != nil {
		return nil, dispatchErr
	}
	s.mu.Lock()
	if s.failSendsAfter > 0 {
		s.failSendsAfter--
	} else if s.failSends > 0 {
		s.failSends--
		s.mu.Unlock()
		return nil, errors.New("stub: send completion failed")
	}
	var deltas []channels.OutboundDelta
	if len(s.sendQueue) > 0 {
		deltas = s.sendQueue[0]
		s.sendQueue = s.sendQueue[1:]
	} else {
		deltas = s.deltas
	}
	hold, afterHold := s.hold, s.afterHold
	s.afterHold = nil
	s.mu.Unlock()
	if msg.UpdateTaskRecord != nil {
		var mutationErr error
		err := s.UpdateThreadRecord(ctx, msg.Channel, msg.ChannelID, msg.ThreadID, func(entry *store.Entry, _ bool) bool {
			mutationErr = msg.UpdateTaskRecord(entry)
			if entry.TaskID == "" {
				entry.TaskID, entry.Recovery = "test-task", msg.Recovery
			}
			return mutationErr == nil
		})
		if err != nil {
			return nil, err
		}
		if mutationErr != nil {
			return nil, mutationErr
		}
	}
	if deltas == nil && hold == nil {
		deltas = []channels.OutboundDelta{{Done: true}}
	}
	var recordedTaskID string
	if entry, found, err := s.ThreadRecord(ctx, msg.Channel, msg.ChannelID, msg.ThreadID); err == nil && found {
		recordedTaskID = entry.TaskID
	}
	ch := make(chan channels.OutboundDelta)
	recordCause := func() {
		s.mu.Lock()
		s.sendCauses = append(s.sendCauses, context.Cause(ctx))
		s.mu.Unlock()
	}
	go func() {
		defer close(ch)
		for i, d := range deltas {
			if d.TaskID == "" {
				d.TaskID = recordedTaskID
			}
			if i > 0 && s.interDeltaDelay > 0 {
				select {
				case <-time.After(s.interDeltaDelay):
				case <-ctx.Done():
					recordCause()
					return
				}
			}
			select {
			case ch <- d:
				s.mu.Lock()
				s.delivered++
				s.mu.Unlock()
			case <-ctx.Done():
				recordCause()
				return
			}
		}
		if hold != nil {
			select {
			case <-hold:
			case <-ctx.Done():
				recordCause()
				return
			}
		}
		for _, d := range afterHold {
			select {
			case ch <- d:
			case <-ctx.Done():
				recordCause()
				return
			}
		}
	}()
	return ch, nil
}

// Ensure stubGateway satisfies channels.Gateway at compile time.
var _ channels.Gateway = (*stubGateway)(nil)

// Ensure batchedWriter output is correctly structured.
func TestBatchedWriter_CombinesDeltas(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{
			{Content: "foo"},
			{Content: "bar"},
			{Done: true},
		},
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	// A DM (channel_type "im"): top-level channel messages are intentionally
	// dropped now, so a DM is the right way to exercise the batched writer.
	gw.openConversation(t, "D1", "111.000", "U1", "test-agent")
	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"message","channel_type":"im","user":"U1","text":"hi","channel":"D1","ts":"111.000"}}`)

	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "foobar")
	}, flowWait, 50*time.Millisecond, "expected foobar in the streamed answer")
}

// --- Progress reactions & serialization (black-box via fake Slack Web API) ---

// recordedCall is one Slack Web API request captured by fakeSlackAPI, with its
// form or JSON body merged into params.
type recordedCall struct {
	path   string
	params map[string]any
	ts     string // the ts the fake answered with
}

// fakeSlackAPI is a structured fake Slack Web API: it records every request by
// method path with a decoded body and can inject an error code per path.
type fakeSlackAPI struct {
	mu          sync.Mutex
	calls       []recordedCall
	failWith    map[string]string // path (e.g. "reactions.add") -> slack error code
	respondWith map[string]string // path -> canned JSON response body
	// failIf, when set, is consulted per call with the parsed params; a
	// non-empty return fails that call with the given slack error code. For
	// conditional failures failWith cannot express (e.g. reject only branded
	// posts).
	failIf func(path string, params map[string]any) string
	// respondFn, when set for a path, builds that call's response from its
	// params. It serves what one canned body cannot: a paged
	// conversations.replies, or a users.info answering per user.
	respondFn map[string]func(params map[string]any) string
	// delayIf, when set, holds a call's answer back for as long as it returns,
	// so a test can watch a caller's budget run out: one user's users.info,
	// say, while every other lookup answers at once. The wait ends early when
	// the caller gives up.
	delayIf     func(path string, params map[string]any) time.Duration
	seq         int
	botUserID   string // returned as user_id from auth.test
	botUsername string // returned as user from auth.test
	botTeamID   string // returned as team_id from auth.test
	// streaming holds the ts of the messages chat.startStream opened and
	// chat.stopStream has not closed; an append or stop against any other ts is
	// refused the way Slack refuses it.
	streaming map[string]bool
	// stoppedByUser answers every append and stop with stopped_by_user, as
	// Slack does once the user has pressed the stop button.
	stoppedByUser bool
}

func newFakeSlackAPI() *fakeSlackAPI {
	return &fakeSlackAPI{
		failWith:    map[string]string{},
		respondWith: map[string]string{},
		respondFn:   map[string]func(map[string]any) string{},
		streaming:   map[string]bool{},
		botUserID:   "UBOT",
		botUsername: "swarmgeist",
		botTeamID:   "TWORKSPACE",
	}
}

func (f *fakeSlackAPI) server(t *testing.T) *httptest.Server {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Body = http.MaxBytesReader(w, r.Body, 1<<20)
		path := strings.TrimPrefix(r.URL.Path, "/")
		params := map[string]any{}
		if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			_ = json.NewDecoder(r.Body).Decode(&params)
		} else {
			_ = r.ParseForm()
			for k := range r.Form {
				params[k] = r.Form.Get(k)
			}
		}
		f.mu.Lock()
		f.calls = append(f.calls, recordedCall{path: path, params: params})
		code := f.failWith[path]
		if code == "" && f.failIf != nil {
			code = f.failIf(path, params)
		}
		canned := f.respondWith[path]
		if fn := f.respondFn[path]; fn != nil && code == "" {
			canned = fn(params)
		}
		f.seq++
		ts := fmt.Sprintf("1700000000.%06d", f.seq)
		f.calls[len(f.calls)-1].ts = ts
		botID := f.botUserID
		botName := f.botUsername
		botTeam := f.botTeamID
		// Model the streaming state: a stream is open between start and stop,
		// and only an open one accepts an append or a stop.
		if code == "" {
			target, _ := params["ts"].(string)
			switch path {
			case pathStartStream:
				f.streaming[ts] = true
			case pathAppendStream, pathStopStream:
				switch {
				case f.stoppedByUser:
					code = "stopped_by_user"
				case !f.streaming[target]:
					code = "message_not_in_streaming_state"
				case path == pathStopStream:
					delete(f.streaming, target)
				}
			}
		}
		var delay time.Duration
		if f.delayIf != nil {
			delay = f.delayIf(path, params)
		}
		f.mu.Unlock()

		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-r.Context().Done():
				return
			}
		}

		w.Header().Set("Content-Type", "application/json")
		if path == "auth.test" {
			_, _ = fmt.Fprintf(w, `{"ok":true,"user_id":%q,"user":%q,"team_id":%q}`, botID, botName, botTeam)
			return
		}
		if code != "" {
			_, _ = fmt.Fprintf(w, `{"ok":false,"error":%q}`, code)
			return
		}
		if canned != "" {
			_, _ = fmt.Fprint(w, canned)
			return
		}
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":%q}`, ts)
	}))
	t.Cleanup(srv.Close)
	return srv
}

func (f *fakeSlackAPI) setFail(path, code string) {
	f.mu.Lock()
	f.failWith[path] = code
	f.mu.Unlock()
}

func (f *fakeSlackAPI) setResponse(path, body string) {
	f.mu.Lock()
	f.respondWith[path] = body
	f.mu.Unlock()
}

// setDelayIf holds back only the calls fn picks, by path and parsed params.
func (f *fakeSlackAPI) setDelayIf(fn func(path string, params map[string]any) time.Duration) {
	f.mu.Lock()
	f.delayIf = fn
	f.mu.Unlock()
}

// setResponder makes the fake build path's response from each call's params.
func (f *fakeSlackAPI) setResponder(path string, fn func(params map[string]any) string) {
	f.mu.Lock()
	f.respondFn[path] = fn
	f.mu.Unlock()
}

// The streaming methods a turn's answer is rendered with.
const (
	pathStartStream  = "chat.startStream"
	pathAppendStream = "chat.appendStream"
	pathStopStream   = "chat.stopStream"
)

// chunkText concatenates the text of a streaming call's markdown_text chunks,
// which is where the agent's prose lands.
func chunkText(params map[string]any) string {
	var b strings.Builder
	for _, c := range chunksOf(params) {
		if c["type"] == "markdown_text" {
			s, _ := c["text"].(string)
			b.WriteString(s)
		}
	}
	return b.String()
}

// chunksOf returns a streaming call's chunks as decoded objects.
func chunksOf(params map[string]any) []map[string]any {
	raw, _ := params["chunks"].([]any)
	out := make([]map[string]any, 0, len(raw))
	for _, c := range raw {
		if m, ok := c.(map[string]any); ok {
			out = append(out, m)
		}
	}
	return out
}

// streamedText concatenates the prose of every streaming call, which is where
// the agent's answer lands.
func (f *fakeSlackAPI) streamedText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		switch c.path {
		case pathStartStream, pathAppendStream, pathStopStream:
			b.WriteString(chunkText(c.params))
		}
	}
	return b.String()
}

// streamedSteps returns every task_update chunk of the streaming calls, in
// call order.
func (f *fakeSlackAPI) streamedSteps() []map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []map[string]any
	for _, c := range f.calls {
		switch c.path {
		case pathStartStream, pathAppendStream, pathStopStream:
			for _, chunk := range chunksOf(c.params) {
				if chunk["type"] == "task_update" {
					out = append(out, chunk)
				}
			}
		}
	}
	return out
}

// threadText is everything the adapter sent, in call order: the fallback text
// and blocks of its posts plus the text of its streamed answer, so assertions
// can find content wherever the renderer put it — and tell what landed first.
func (f *fakeSlackAPI) threadText() string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var b strings.Builder
	for _, c := range f.calls {
		// The streamed text is written without a separator: one answer arrives
		// in as many pieces as the stream sent, and an assertion looks for the
		// answer, not for the pieces.
		b.WriteString(chunkText(c.params))
		if s, ok := c.params["text"].(string); ok {
			b.WriteString(s)
			b.WriteString("\n")
		}
		if blocks, ok := c.params["blocks"]; ok {
			raw, _ := json.Marshal(blocks)
			b.Write(raw)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// streamMethods returns the streaming calls' methods, in order.
func (f *fakeSlackAPI) streamMethods() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []string
	for _, c := range f.calls {
		switch c.path {
		case pathStartStream, pathAppendStream, pathStopStream:
			out = append(out, c.path)
		}
	}
	return out
}

func (f *fakeSlackAPI) pathCalls(path string) []recordedCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []recordedCall
	for _, c := range f.calls {
		if c.path == path {
			out = append(out, c)
		}
	}
	return out
}

func (f *fakeSlackAPI) waitForPath(t *testing.T, path string, n int) {
	t.Helper()
	require.Eventually(t, func() bool {
		return len(f.pathCalls(path)) >= n
	}, flowWait, 20*time.Millisecond, "expected >=%d call(s) to %s", n, path)
}

// signInPromptPrefix is the opening of the sign-in prompt, asserted on whichever
// surface carries it.
const signInPromptPrefix = "*Sign in to Giant Swarm*"

// signInPrompted reports whether the sign-in prompt reached its user: an
// ephemeral in a channel (klaus-gateway#185), a real threaded message in a DM.
func signInPrompted(fake *fakeSlackAPI) bool {
	return strings.Contains(allText(fake.pathCalls("chat.postEphemeral")), signInPromptPrefix) ||
		strings.Contains(allText(fake.pathCalls("chat.postMessage")), signInPromptPrefix)
}

// threadPosts and dmPosts split chat.postMessage calls by audience: a post
// addressed by user ID is a DM (the sign-in card a channel prompt sends along),
// every other post lands in a conversation.
func threadPosts(calls []recordedCall) []recordedCall {
	return slices.DeleteFunc(slices.Clone(calls), isDMPost)
}

func dmPosts(calls []recordedCall) []recordedCall {
	return slices.DeleteFunc(slices.Clone(calls), func(c recordedCall) bool { return !isDMPost(c) })
}

func isDMPost(c recordedCall) bool {
	channel, _ := c.params["channel"].(string)
	return strings.HasPrefix(channel, "U")
}

// allText concatenates the "text" param of the given calls.
func allText(calls []recordedCall) string {
	var b strings.Builder
	for _, c := range calls {
		if s, ok := c.params["text"].(string); ok {
			b.WriteString(s)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// slackRendered is what Slack shows of a message: the text of its section
// blocks and of its context blocks' mrkdwn elements, or its fallback text
// when no block shows any; the fallback of a message with blocks only goes
// to notifications.
func slackRendered(c recordedCall) string {
	var parts []string
	blocks, _ := c.params["blocks"].([]any)
	for _, block := range blocks {
		b, _ := block.(map[string]any)
		if t, ok := b["text"].(map[string]any); ok {
			if s, _ := t["text"].(string); s != "" {
				parts = append(parts, s)
			}
		}
		elements, _ := b["elements"].([]any)
		for _, e := range elements {
			if el, _ := e.(map[string]any); el["type"] == "mrkdwn" {
				if s, _ := el["text"].(string); s != "" {
					parts = append(parts, s)
				}
			}
		}
	}
	if len(parts) == 0 {
		s, _ := c.params["text"].(string)
		return s
	}
	return strings.Join(parts, "\n")
}

// allBlockText concatenates the fallback text and the raw blocks JSON of the
// given calls, so assertions can find content wherever a renderer put it
// (fallback text, markdown block, or context element).
func allBlockText(calls []recordedCall) string {
	var b strings.Builder
	for _, c := range calls {
		if s, ok := c.params["text"].(string); ok {
			b.WriteString(s)
			b.WriteString("\n")
		}
		if blocks, ok := c.params["blocks"]; ok {
			raw, _ := json.Marshal(blocks)
			b.Write(raw)
			b.WriteString("\n")
		}
	}
	return b.String()
}

// reactionNames returns the "name" param of each recorded reactions.* call.
func (f *fakeSlackAPI) reactionNames(path string) []string {
	var out []string
	for _, c := range f.pathCalls(path) {
		if s, ok := c.params["name"].(string); ok {
			out = append(out, s)
		}
	}
	return out
}

func sendEvent(t *testing.T, srv *httptest.Server, eventJSON string) int {
	t.Helper()
	body := []byte(eventJSON)
	stamp, sig := signBody(t, "signing-secret", body)
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	_ = resp.Body.Close()
	return resp.StatusCode
}

// dmEvent builds a DM message event (sender always permitted) for thread ts.
func dmEvent(user, text, ts string) string {
	return fmt.Sprintf(`{"type":"event_callback","event":{"type":"message","channel_type":"im","user":%q,"text":%q,"channel":"D1","ts":%q}}`, user, text, ts)
}

// dmThreadEvent builds a DM reply into an existing thread.
func dmThreadEvent(user, text, ts, threadTS string) string {
	return fmt.Sprintf(`{"type":"event_callback","event":{"type":"message","channel_type":"im","user":%q,"text":%q,"channel":"D1","ts":%q,"thread_ts":%q}}`, user, text, ts, threadTS)
}

// dmThreadFileEvent builds a DM thread reply carrying one file attachment.
// Slack sets subtype file_share on every human message with an upload, so the
// fixture carries it too.
func dmThreadFileEvent(user, text, ts, threadTS, filename string) string {
	return fmt.Sprintf(`{"type":"event_callback","event":{"type":"message","subtype":"file_share","channel_type":"im","user":%q,"text":%q,"channel":"D1","ts":%q,"thread_ts":%q,"files":[{"name":%q,"mimetype":"image/png","url_private":"https://files.slack.com/f.png","size":10}]}}`, user, text, ts, threadTS, filename)
}

func TestProgress_ReactionsLifecycle(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "222.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "222.000"))

	// working reaction added, then swapped to done (working removed, done added).
	fake.waitForPath(t, "reactions.remove", 1)
	fake.waitForPath(t, "reactions.add", 2)

	added := fake.reactionNames("reactions.add")
	require.Contains(t, added, "eyes", "working reaction added")
	require.Contains(t, added, "white_check_mark", "done reaction added")
	require.Equal(t, []string{"eyes"}, fake.reactionNames("reactions.remove"), "working reaction removed on completion")

	// The triggering message (ts 222.000) is the reaction target, not a reply.
	require.Equal(t, "222.000", fake.pathCalls("reactions.add")[0].params["timestamp"])
}

func TestProgress_ClearReactionOnDone(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	a.ClearReactionOnDone = true

	gw.openConversation(t, "D1", "222.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "222.000"))

	// Working reaction added, then removed on completion with no done reaction.
	fake.waitForPath(t, "reactions.remove", 1)
	require.Equal(t, []string{"eyes"}, fake.reactionNames("reactions.add"), "only the working reaction is added")
	require.Equal(t, []string{"eyes"}, fake.reactionNames("reactions.remove"), "working reaction removed on completion")
	require.NotContains(t, fake.reactionNames("reactions.add"), "white_check_mark", "no done reaction added")
}

// A turn that fails before any answer text gets the failed reaction AND the
// retry note in the thread: the emoji alone does not tell the user what to do,
// and on a conversation the gateway opened itself it sits on the bot's own
// root message where nobody looks for it.
func TestProgress_FailedReactionOnError(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New("boom")}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "333.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "333.000"))

	fake.waitForPath(t, "reactions.add", 2)
	require.Contains(t, fake.reactionNames("reactions.add"), "x", "failed reaction added on error delta")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "The turn failed")
	}, flowWait, 20*time.Millisecond, "the retry note is posted in the thread")
	for _, c := range fake.pathCalls("chat.postMessage") {
		if strings.Contains(fmt.Sprint(c.params["text"]), "The turn failed") {
			require.Equal(t, "333.000", c.params["thread_ts"], "the note lands in the turn's thread")
		}
	}
}

// A failure the gateway can name gets the note of its class instead of the
// generic retry invitation, whether the stream failed or the send was refused
// before it started; the generic note is left for what no class names.
func TestProgress_FailureNoteNamesTheClass(t *testing.T) {
	const toolSet = `failed to extract tools from the tool set "mcp_tool_set": failed to list MCP tools: failed to init MCP session: calling "initialize": read: connection reset by peer`
	for _, tc := range []struct {
		name      string
		gw        *stubGateway
		want      string
		wantNotIn string
	}{
		{"tools", &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New(toolSet)}}}, "could not connect to its tools", "The turn failed"},
		{"model", &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New(`anthropic API error: 529 {"type":"overloaded_error"}`)}}}, "The model behind this agent returned an error", "The turn failed"},
		{"policy", &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New("OpenAI chat completion request failed: 403 authorization failed")}}}, "A platform policy refused this request", "The turn failed"},
		{"platform, before the stream", &stubGateway{dispatchErr: errors.New("rpc error: code = Unavailable desc = connection refused")}, "agent platform could not be reached", "The turn failed"},
		{"agent not the sender's, before the stream", &stubGateway{dispatchErr: &pkga2a.AgentNotPermittedError{Ref: "org-acme/billing", Name: "billing", Tenant: "organization acme"}}, "You cannot use *billing* (organization acme)", "The turn failed"},
		{"connection required, by the runtime's reason", &stubGateway{deltas: []channels.OutboundDelta{{Err: reasonedFailure{reason: "connection_required", text: "Codex execution failed"}}}}, "Connect your ChatGPT subscription in the Dev Portal to talk to this agent, then send the message again.", "The turn failed"},
		{"connection required, by the egress's refusal", &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New("Codex execution failed: credential provider muster.giantswarm.io denied: the person holds no grant for the provider")}}}, "Connect your ChatGPT subscription in the Dev Portal", "The turn failed"},
		{"unknown", &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New("boom")}}}, "The turn failed before an answer", "⚠️"},
		// The controller refuses an oversize request on the stream's first
		// read, before SendCompletion returns.
		{"oversize, before the stream", &stubGateway{dispatchErr: fmt.Errorf("%w: rpc error: code = ResourceExhausted", pkga2a.ErrPayloadTooLarge)}, "That was too large for the agent to accept, so it was not sent.", "The turn failed"},
		{"oversize, in the stream", &stubGateway{deltas: []channels.OutboundDelta{{Err: fmt.Errorf("%w: rpc error: code = ResourceExhausted", pkga2a.ErrPayloadTooLarge)}}}, "That was too large for the agent to accept, so it was not sent.", "The turn failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fake := newFakeSlackAPI()
			_, srv := newEventsAdapter(t, tc.gw, fake.server(t).URL)
			tc.gw.openConversation(t, "D1", "335.000", "U1", "test-agent")

			sendEvent(t, srv, dmEvent("U1", "hi", "335.000"))

			require.Eventually(t, func() bool {
				return strings.Contains(allText(fake.pathCalls("chat.postMessage")), tc.want)
			}, flowWait, 20*time.Millisecond, "the class's note is posted in the thread")
			require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), tc.wantNotIn)
		})
	}
}

// reasonedFailure is a failure that carries the runtime's own class of it,
// as a task kagent ended with a failure reason does.
type reasonedFailure struct{ reason, text string }

func (f reasonedFailure) Error() string         { return f.text }
func (f reasonedFailure) FailureReason() string { return f.reason }

// Once the reply has streamed, a failure with a reaction marks it with the
// failed emoji and posts the interrupted note under it: the incomplete reply
// alone does not say the turn is over. The note before an answer is not used.
func TestProgress_FailureAfterContentPostsInterruptedNote(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{{Content: "partial answer"}, {Err: errors.New("boom")}},
		// Well past the writer's batch interval, so the content is flushed
		// before the error arrives even on a slow runner under the race detector.
		interDeltaDelay: time.Second,
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "444.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "444.000"))

	fake.waitForPath(t, "reactions.add", 2)
	require.Equal(t, []string{"eyes", "x"}, fake.reactionNames("reactions.add"))
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "partial answer")
	}, flowWait, 20*time.Millisecond, "the streamed content reached the thread")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "The turn ended with an error before the agent finished")
	}, flowWait, 20*time.Millisecond, "the interrupted note is posted under the streamed content")
	for _, c := range fake.pathCalls("chat.postMessage") {
		if strings.Contains(fmt.Sprint(c.params["text"]), "The turn ended") {
			require.Equal(t, "444.000", c.params["thread_ts"], "the note lands in the turn's thread")
		}
	}
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "The turn failed before an answer")
}

// Slack refusing reactions for lack of scope leaves the turn with the working
// indicator alone: no placeholder message stands in for the emoji, and later
// turns skip the doomed reactions.add.
func TestProgress_MissingScopePostsNoPlaceholder(t *testing.T) {
	fake := newFakeSlackAPI()
	fake.setFail("reactions.add", "missing_scope")
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "answer"}, {Done: true}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "444.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "first", "444.000"))
	fake.waitForPath(t, pathStopStream, 1)
	require.Contains(t, fake.streamedText(), "answer")
	require.Empty(t, fake.pathCalls("chat.postMessage"), "no placeholder is posted")
	require.Empty(t, fake.pathCalls("chat.delete"), "no placeholder to retire")

	// Second turn must not retry reactions.add (the refusal is cached).
	gw.openConversation(t, "D1", "445.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "second", "445.000"))
	fake.waitForPath(t, pathStopStream, 2)
	require.Len(t, fake.pathCalls("reactions.add"), 1, "reactions.add attempted once, then skipped")
}

func TestNoReaction_EmptyOutputPostsNote(t *testing.T) {
	fake := newFakeSlackAPI()
	fake.setFail("reactions.add", "missing_scope")
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Done: true}}} // no content
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "777.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "777.000"))

	fake.waitForPath(t, "chat.postMessage", 1)
	require.Contains(t, allText(fake.pathCalls("chat.postMessage")), "finished without a reply")
	require.Empty(t, fake.pathCalls("chat.update"), "no placeholder to replace")
}

func TestReactionsMode_EmptyOutputPostsNote(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Done: true}}} // no content
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)              // default: auto (reactions)

	gw.openConversation(t, "D1", "660.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "660.000"))

	// There is no placeholder, so a zero-output turn must still post a
	// note rather than leaving only a done emoji.
	fake.waitForPath(t, "chat.postMessage", 1)
	require.Contains(t, allText(fake.pathCalls("chat.postMessage")), "finished without a reply")
	require.Contains(t, fake.reactionNames("reactions.add"), "white_check_mark")
}

// A failed turn without a reaction has no failed emoji to show it, so the
// failure note is what tells the thread.
func TestNoReaction_FailedTurnPostsNote(t *testing.T) {
	fake := newFakeSlackAPI()
	fake.setFail("reactions.add", "missing_scope")
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Err: errors.New("boom")}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "778.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "778.000"))

	fake.waitForPath(t, "chat.postMessage", 1)
	require.Contains(t, allText(fake.pathCalls("chat.postMessage")), "The turn failed")
	require.Empty(t, fake.pathCalls("chat.update"), "no placeholder to replace")
}

// A turn without a reaction that fails after part of the answer was already
// streamed must not overwrite the streamed content with the failure note; the
// note posts as a new message instead.
func TestNoReaction_FailedTurnAfterContentPostsNewNote(t *testing.T) {
	fake := newFakeSlackAPI()
	fake.setFail("reactions.add", "missing_scope")
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{{Content: "partial answer"}, {Err: errors.New("boom")}},
		// Longer than the writer's batch interval so the content flushes
		// before the error arrives.
		interDeltaDelay: 600 * time.Millisecond,
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "779.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "779.000"))

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "The turn ended with an error")
	}, flowWait, 50*time.Millisecond, "the failure note posts as a new message")
	require.Contains(t, fake.streamedText(), "partial answer", "the streamed content reached the thread")
	require.NotContains(t, allText(fake.pathCalls("chat.update")), "The turn ended with an error",
		"the note must not overwrite streamed content")
}

// An error arriving in the same batch window as the text (no tick in between)
// must still preserve the content: the writer flushes buffered text before
// surfacing the error, so the note posts as a new message rather than
// overwriting it.
func TestNoReaction_FailedTurnFlushesBufferedContentBeforeNote(t *testing.T) {
	fake := newFakeSlackAPI()
	fake.setFail("reactions.add", "missing_scope")
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{{Content: "partial answer"}, {Err: errors.New("boom")}},
		// No interDeltaDelay: the error follows the text with no batch tick, so
		// the content is only surfaced by the flush on the error path.
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "780.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "780.000"))

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "The turn ended with an error")
	}, flowWait, 50*time.Millisecond, "the failure note posts as a new message")
	require.Contains(t, fake.streamedText(), "partial answer", "buffered content is flushed before the error")
	require.NotContains(t, allText(fake.pathCalls("chat.update")), "The turn ended with an error",
		"the note must not overwrite streamed content")
}

// sendInteraction posts a signed block_actions interaction for actionID on
// threadID (channel D1, user U1) to the interactions endpoint.
func sendInteraction(t *testing.T, srv *httptest.Server, actionID, threadID string) {
	t.Helper()
	sendInteractionOn(t, srv, actionID, threadID, threadID, "prompt.000")
}

// clickPosted clicks the button actionID of the last message the gateway
// posted with one, as Slack sends it: the button's own value and the
// message's ts.
func clickPosted(t *testing.T, srv *httptest.Server, fake *fakeSlackAPI, actionID, threadID string) {
	t.Helper()
	calls := fake.pathCalls("chat.postMessage")
	for i := len(calls) - 1; i >= 0; i-- {
		if value, ok := blockValue(calls[i].params["blocks"], actionID); ok {
			sendInteractionOn(t, srv, actionID, threadID, value, calls[i].ts)
			return
		}
	}
	t.Fatalf("no posted message has a %s button", actionID)
}

// blockValue finds the value of the element actionID in blocks, decoded or
// as the JSON string a form-encoded call carries.
func blockValue(blocks any, actionID string) (string, bool) {
	if raw, ok := blocks.(string); ok {
		var decoded any
		if json.Unmarshal([]byte(raw), &decoded) != nil {
			return "", false
		}
		blocks = decoded
	}
	switch v := blocks.(type) {
	case []any:
		for _, e := range v {
			if value, ok := blockValue(e, actionID); ok {
				return value, true
			}
		}
	case map[string]any:
		if v["action_id"] == actionID {
			value, _ := v["value"].(string)
			return value, true
		}
		for _, e := range v {
			if value, ok := blockValue(e, actionID); ok {
				return value, true
			}
		}
	}
	return "", false
}

func sendInteractionOn(t *testing.T, srv *httptest.Server, actionID, threadID, value, messageTS string) {
	t.Helper()
	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U1"},
		"channel":   map[string]any{"id": "D1"},
		"container": map[string]any{"message_ts": messageTS},
		"message":   map[string]any{"thread_ts": threadID},
		"actions":   []any{map[string]any{"action_id": actionID, "value": value}},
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

func TestSerializeResumeWhileTurnInFlight(t *testing.T) {
	fake := newFakeSlackAPI()
	hold := make(chan struct{})
	gw := &stubGateway{hold: hold}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	// A typed turn holds the thread.
	gw.openConversation(t, "D1", "999.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "first", "999.000"))
	fake.waitForPath(t, "reactions.add", 1)

	// A HITL button click for the same thread must be rejected, not resumed
	// concurrently, and must not consume the pending task or reach the agent.
	sendInteraction(t, srv, "hitl_approve", "999.000")
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Still answering")
	}, flowWait, 20*time.Millisecond, "expected a busy notice for the concurrent button click")
	require.Equal(t, 1, gw.dispatchCount(), "resume rejected before reaching the agent")

	close(hold)
}

// queuedNote is what the sender of a message that waits for the thread's
// running turn is told, privately.
const queuedNote = "Queued. It runs after the reply in progress."

// Turns on a thread run one at a time. A message written while a turn runs
// waits in the thread's inbox: its sender is told so, nobody is told the
// thread is busy, and once the turn ends the waiting messages run in the order
// they came, each as its own sender's turn.
func TestSerializeTurnsPerThread(t *testing.T) {
	fake := newFakeSlackAPI()
	hold := make(chan struct{})
	gw, dispatched := capturingGateway()
	gw.deltas, gw.hold = []channels.OutboundDelta{{Content: "working"}}, hold
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)
	gw.openConversation(t, "C1", "666.000", "U1", "test-agent")
	require.NoError(t, gw.rec().UpdateThreadRecord(t.Context(), "slack", "C1", "666.000", func(e *store.Entry, _ bool) bool {
		e.Granted = []string{"U2"}
		return true
	}))

	// Turn A holds the thread (blocks in SendCompletion until hold closes).
	sendEvent(t, srv, mention("U1", "first", "666.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 20*time.Millisecond)

	sendEvent(t, srv, threadReply("U2", "second", "667.000", "666.000"))
	sendEvent(t, srv, threadReply("U1", "third", "668.000", "666.000"))
	require.Eventually(t, func() bool {
		return ephemeralTo(fake, "U2", queuedNote) && ephemeralTo(fake, "U1", queuedNote)
	}, flowWait, 20*time.Millisecond, "each sender is told the message waits")
	require.Equal(t, 1, gw.dispatchCount(), "a queued message waits for the running turn")

	close(hold)
	require.Eventually(t, func() bool { return gw.dispatchCount() == 3 }, flowWait, 20*time.Millisecond,
		"the queued messages run once the turn ends")
	got := dispatched()
	require.Equal(t, []string{"second", "third"}, []string{got[1].Text, got[2].Text}, "in the order they came")
	require.Equal(t, []string{"U2", "U1"}, []string{got[1].SenderID, got[2].SenderID}, "each turn is its sender's")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "Still answering", "nobody is told the thread is busy")
}

// Five messages wait behind a running turn at most. The sixth is not queued,
// and its sender is told; the five run once the turn ends, in order.
func TestSerializeTurnsPerThread_SixthQueuedMessageIsRefused(t *testing.T) {
	fake := newFakeSlackAPI()
	hold := make(chan struct{})
	gw, dispatched := capturingGateway()
	gw.deltas, gw.hold = []channels.OutboundDelta{{Content: "working"}}, hold
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)
	gw.openConversation(t, "D1", "666.000", "U1", "test-agent")

	sendEvent(t, srv, dmEvent("U1", "first", "666.000"))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 20*time.Millisecond)
	for i := 1; i <= 6; i++ {
		sendEvent(t, srv, dmThreadEvent("U1", fmt.Sprintf("q%d", i), fmt.Sprintf("666.%03d", i), "666.000"))
	}
	require.Eventually(t, func() bool {
		return ephemeralTo(fake, "U1", "5 messages already wait for the agent in this thread, so this one was not queued.")
	}, flowWait, 20*time.Millisecond, "the sixth sender is told the message was not queued")

	close(hold)
	require.Eventually(t, func() bool { return gw.dispatchCount() == 6 }, flowWait, 20*time.Millisecond)
	require.Never(t, func() bool { return gw.dispatchCount() > 6 }, 300*time.Millisecond, 20*time.Millisecond,
		"the refused message never runs")
	var texts []string
	for _, m := range dispatched()[1:] {
		texts = append(texts, m.Text)
	}
	require.Equal(t, []string{"q1", "q2", "q3", "q4", "q5"}, texts)
}

// A turn that dies before its stream starts (the agent lookup or the send fails) must
// post the failure note: streamResponse only covers errors after the stream is
// running, so a kagent outage was previously complete silence.
func TestDispatch_PreStreamFailurePostsNote(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{dispatchErr: errors.New("kagent unreachable")}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "100.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "hi", "100.000"))

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "The turn failed")
	}, flowWait, 20*time.Millisecond, "a pre-stream dispatch failure must post the failure note")
}

// The gateway owns no slash command, so a message that starts with one is
// text: it reaches the agent, and nothing is intercepted. Only the app's own
// slash command (/swarmgeist) still belongs to the gateway, and Slack delivers
// that on its own endpoint.
func TestHandleInbound_SlashMessageReachesTheAgent(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "/etc/hosts on node X is broken", "100.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 1 },
		flowWait, 20*time.Millisecond, "a path-shaped prompt dispatches")

	// The gateway owns no slash command any more, so the spelling of a retired
	// one is text like any other: the agent answers it, and nothing in the
	// gateway intercepts it.
	gw.openConversation(t, "C1", "101.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "/agent sre-agent what broke?", "101.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 },
		flowWait, 20*time.Millisecond, "a retired slash form reaches the agent")

	gw.openConversation(t, "C1", "102.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "/login", "102.000", ""))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 3 },
		flowWait, 20*time.Millisecond, "so does a retired account command")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "is not a command",
		"no notice is posted for a slash message")
}

// A plain (non-mention) reply in a thread the bot has no trace of stays fully
// silent: no dispatch, no hint (a served channel's unrelated threads must not
// be pinged).
func TestHandleInbound_UnrelatedThreadReplyStaysSilent(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)

	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"message","channel_type":"channel","user":"U1","text":"lunch anyone?","channel":"C1","ts":"200.000","thread_ts":"100.000"}}`)
	time.Sleep(150 * time.Millisecond)
	require.Zero(t, gw.dispatchCount())
	require.Empty(t, fake.pathCalls("chat.postEphemeral"), "no hint for a thread with no bot trace")
	require.Empty(t, fake.pathCalls("chat.postMessage"))
}

// A thread_broadcast reply ("also send to #channel") into an active bot
// thread is a deliberate user message and must reach the agent like any other
// reply; other subtypes stay rejected.
func TestHandleInbound_ThreadBroadcastReplyDispatches(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "answer-text"}, {Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)

	gw.openConversation(t, "C1", "400.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "start", "400.000", ""))
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "answer-text")
	}, flowWait, 50*time.Millisecond, "the mention's turn completes")

	broadcast := `{"type":"event_callback","event":{"type":"message","subtype":"thread_broadcast","user":"U1","text":"and then?","channel":"C1","ts":"401.000","thread_ts":"400.000"}}`
	waitThreadIdle(t, a, "400.000")
	sendEvent(t, srv, broadcast)
	require.Eventually(t, func() bool { return gw.dispatchCount() >= 2 },
		flowWait, 50*time.Millisecond,
		"a broadcast thread reply must reach the agent like any other reply")

	// Other subtypes must stay rejected: an edit in the same active thread
	// never starts a turn.
	waitThreadIdle(t, a, "400.000")
	before := gw.dispatchCount()
	edited := `{"type":"event_callback","event":{"type":"message","subtype":"message_changed","user":"U1","text":"edited","channel":"C1","ts":"402.000","thread_ts":"400.000"}}`
	sendEvent(t, srv, edited)
	time.Sleep(150 * time.Millisecond)
	require.Equal(t, before, gw.dispatchCount(), "a message_changed subtype must not start a turn")
}

// A file_share reply (an upload without a bot mention) into an active bot
// thread is a deliberate user message and must reach the agent like any other
// reply. Slack sets subtype file_share on every human message carrying a file,
// and such a reply has no app_mention twin to route it.
func TestHandleInbound_FileShareReplyDispatches(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{{Content: "answer-text"}, {Done: true}}}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)

	gw.openConversation(t, "C1", "500.000", "U1", "test-agent")
	sendEvent(t, srv, mention("U1", "start", "500.000", ""))
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "answer-text")
	}, flowWait, 50*time.Millisecond, "the mention's turn completes")

	// The file has no url_private, so dispatch drops it by name (posting the
	// dropped-attachments notice) without touching the network; the caption
	// still runs the turn. Routing, not downloading, is under test here.
	reply := `{"type":"event_callback","event":{"type":"message","subtype":"file_share","user":"U1","text":"look at this","channel":"C1","ts":"501.000","thread_ts":"500.000","files":[{"name":"shot.png","mimetype":"image/png","size":10}]}}`
	waitThreadIdle(t, a, "500.000")
	sendEvent(t, srv, reply)
	require.Eventually(t, func() bool { return gw.dispatchCount() >= 2 },
		flowWait, 50*time.Millisecond,
		"a file_share thread reply must reach the agent like any other reply")

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "shot.png")
	}, flowWait, 50*time.Millisecond,
		"the attachment metadata travelled into dispatch (named in the dropped-attachments notice)")
}

// A retried delivery whose original never reached the handler (pod restart,
// ingress failure) is the only delivery of that user message: it must be
// processed, not dropped, as long as its event_id is unseen.
func TestEventsHandler_RetryWithUnseenEventIDProcessed(t *testing.T) {
	var dispatched atomic.Int32
	gw := &stubGateway{
		onDispatch: func(channels.InboundMessage) { dispatched.Add(1) },
	}

	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	_, srv := newEventsAdapter(t, gw, fakeSlack.URL, channelMode)
	gw.openConversation(t, "C456", "1234.5678", "U123", "test-agent")

	body := []byte(`{
		"type":"event_callback",
		"event_id":"Ev-retry-only",
		"event":{"type":"app_mention","user":"U123","text":"<@BOT> hello","channel":"C456","ts":"1234.5678"}
	}`)
	stamp, sig := signBody(t, "signing-secret", body)

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Slack-Request-Timestamp", stamp)
	req.Header.Set("X-Slack-Signature", sig)
	req.Header.Set("X-Slack-Retry-Num", "1")
	req.Header.Set("X-Slack-Retry-Reason", "http_error")

	resp, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	require.Equal(t, http.StatusOK, resp.StatusCode)

	require.Eventually(t, func() bool { return dispatched.Load() == 1 },
		flowWait, 10*time.Millisecond,
		"a retry whose original delivery was lost must be processed")
}

// A second delivery of an already-seen event_id must be dropped so a duplicate
// delivery never starts a duplicate turn.
func TestEventsHandler_DuplicateEventIDDropped(t *testing.T) {
	var dispatched atomic.Int32
	gw := &stubGateway{
		onDispatch: func(channels.InboundMessage) { dispatched.Add(1) },
	}

	fakeSlack := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(fakeSlack.Close) // closed after the adapter has stopped; cleanups run LIFO

	_, srv := newEventsAdapter(t, gw, fakeSlack.URL, channelMode)
	gw.openConversation(t, "C456", "1234.5678", "U123", "test-agent")

	body := []byte(`{
		"type":"event_callback",
		"event_id":"Ev-dup",
		"event":{"type":"app_mention","user":"U123","text":"<@BOT> hello","channel":"C456","ts":"1234.5678"}
	}`)

	deliver := func(retryNum string) *http.Response {
		stamp, sig := signBody(t, "signing-secret", body)
		req, _ := http.NewRequest(http.MethodPost, srv.URL+"/channels/slack/events", bytes.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Slack-Request-Timestamp", stamp)
		req.Header.Set("X-Slack-Signature", sig)
		if retryNum != "" {
			req.Header.Set("X-Slack-Retry-Num", retryNum)
		}
		resp, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		return resp
	}

	first := deliver("")
	_ = first.Body.Close()
	require.Equal(t, http.StatusOK, first.StatusCode)

	second := deliver("1")
	_ = second.Body.Close()
	require.Equal(t, http.StatusOK, second.StatusCode)

	// Dedup runs in the shared handleInbound pipeline (after the ack), so the
	// duplicate is dropped there rather than pre-ack: both deliveries return 200,
	// but only one turn is dispatched.
	require.Eventually(t, func() bool { return dispatched.Load() >= 1 },
		flowWait, 10*time.Millisecond)
	time.Sleep(200 * time.Millisecond)
	require.Equal(t, int32(1), dispatched.Load(), "duplicate delivery must not start a second turn")
}

// toolActivityDeltas is a turn that invokes a tool and then answers.
func toolActivityDeltas() []channels.OutboundDelta {
	return []channels.OutboundDelta{
		{Kind: channels.DeltaToolActivity, Tool: &channels.ToolActivity{
			Name: "list_pods", Kind: channels.ToolCall,
			Args: map[string]any{"namespace": "kube-system"},
		}},
		{Content: "Found 3 pods."},
		{Done: true},
	}
}

// A tool call puts nothing on the thread; only the answer lands there.
func TestToolActivity_PutsOnlyTheAnswerOnTheThread(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: toolActivityDeltas()}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "111.000", "U1", "test-agent")
	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"message","channel_type":"im","user":"U1","text":"list pods","channel":"D1","ts":"111.000"}}`)

	require.Eventually(t, func() bool {
		return strings.Contains(fake.threadText(), "Found 3 pods.")
	}, flowWait, 20*time.Millisecond, "the answer should render")
	require.Empty(t, fake.streamedSteps(), "and no step goes with it")
}

// continuedThread records thread 100.000 in D1 as a conversation with an
// agent, so a reply into it continues the conversation rather than opening one.
func continuedThread(t *testing.T, gw *stubGateway) {
	t.Helper()
	require.NoError(t, gw.rec().UpdateThreadRecord(t.Context(), "slack", "D1", "100.000", func(e *store.Entry, _ bool) bool {
		e.AgentRef = "test-agent"
		return true
	}))
}

func startingFreshNotices(fake *fakeSlackAPI) int {
	return strings.Count(allText(fake.pathCalls("chat.postMessage")), "starts fresh")
}

// The starting-fresh notice is posted by the reply whose reconcile cleared the
// thread's binding, and by no other.
func TestStartingFresh_PostedOnlyWhenTheBindingIsCleared(t *testing.T) {
	for result, notices := range map[channels.BindingResult]int{
		channels.BindingCleared:    1,
		channels.BindingConfirmed:  0,
		channels.BindingAbsent:     0,
		channels.BindingUnverified: 0,
	} {
		t.Run(result.String(), func(t *testing.T) {
			fake := newFakeSlackAPI()
			gw := &stubGateway{onReconcileBinding: func(channels.InboundMessage) channels.BindingResult { return result }}
			continuedThread(t, gw)
			a, srv := newEventsAdapter(t, gw, fake.server(t).URL)

			sendEvent(t, srv, dmThreadEvent("U1", "hi again", "201.000", "100.000"))
			require.Eventually(t, func() bool { return gw.dispatchCount() == 1 }, flowWait, 20*time.Millisecond)
			waitThreadIdle(t, a, "100.000")

			require.Equal(t, notices, startingFreshNotices(fake))
			require.Equal(t, 1, gw.reconcileCount())
		})
	}
}

// Every reply that continues a conversation reconciles its binding, so a
// binding left unverified is reconciled again on the next reply, and a Session
// lost after several turns is announced on the reply that finds it gone.
func TestStartingFresh_EveryReplyReconcilesTheBinding(t *testing.T) {
	for name, results := range map[string][]channels.BindingResult{
		"unverified, then cleared": {channels.BindingUnverified, channels.BindingCleared},
		"lost mid-conversation":    {channels.BindingConfirmed, channels.BindingConfirmed, channels.BindingCleared},
		"cleared, then absent":     {channels.BindingCleared, channels.BindingAbsent},
	} {
		t.Run(name, func(t *testing.T) {
			fake := newFakeSlackAPI()
			var replies atomic.Int32
			gw := &stubGateway{onReconcileBinding: func(channels.InboundMessage) channels.BindingResult {
				return results[replies.Add(1)-1]
			}}
			continuedThread(t, gw)
			a, srv := newEventsAdapter(t, gw, fake.server(t).URL)

			for reply := range results {
				sendEvent(t, srv, dmThreadEvent("U1", "and now?", fmt.Sprintf("%d.000", 201+reply), "100.000"))
				require.Eventually(t, func() bool { return gw.dispatchCount() == reply+1 }, flowWait, 20*time.Millisecond)
				waitThreadIdle(t, a, "100.000")
			}

			require.Equal(t, len(results), gw.reconcileCount())
			require.Equal(t, 1, startingFreshNotices(fake), "the reply that cleared the binding posts the notice once")
		})
	}
}

// A reply that answers a paused task is using its Session: its binding is not
// reconciled.
func TestStartingFresh_ReplyToAPausedTaskIsNotReconciled(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{
		sendQueue: [][]channels.OutboundDelta{
			{{Kind: channels.DeltaPrompt, TaskID: "task-1", Content: "Which account should I use?"}},
			{{Content: "done"}, {Done: true}},
		},
		onReconcileBinding: func(channels.InboundMessage) channels.BindingResult { return channels.BindingCleared },
	}
	a, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "970.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "set me up", "970.000"))
	fake.waitForPath(t, "chat.postMessage", 1)
	waitThreadIdle(t, a, "970.000")
	before := gw.reconcileCount()

	sendEvent(t, srv, dmThreadEvent("U1", "the staging one", "971.000", "970.000"))
	require.Eventually(t, func() bool { return gw.dispatchCount() == 2 }, flowWait, 50*time.Millisecond,
		"the answer must reach the paused task")
	waitThreadIdle(t, a, "970.000")

	require.Equal(t, before, gw.reconcileCount())
}

// A top-level /usage in a DM keys a brand-new thread (its own ts, no
// thread_ts); the reply must still report the DM's usage instead of "not
// available yet".
func TestUsage_DMTopLevelReportsSession(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{
		{Content: "3 pods running."},
		{Usage: &channels.TurnUsage{InputTokens: 10, OutputTokens: 5, TotalTokens: 15}},
		{Done: true},
	}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	// A completed DM turn records usage under its thread root ("100.000").
	gw.openConversation(t, "D1", "100.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "count pods", "100.000"))
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "3 pods running.")
	}, flowWait, 20*time.Millisecond, "the turn must complete before /usage is sent")

	// /usage typed as a new top-level DM message: its own ts is the threadID.
	gw.openConversation(t, "D1", "200.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "usage", "200.000"))
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Last turn — in 10 · out 5")
	}, flowWait, 20*time.Millisecond, "a top-level DM /usage must report the channel's usage")
}

// /usage mentioned in a channel thread no turn ever ran in replies with
// guidance to run it inside the agent's thread, not "not available yet".
func TestUsage_ChannelFreshThreadGetsGuidance(t *testing.T) {
	fake := newFakeSlackAPI()
	_, srv := newEventsAdapter(t, &stubGateway{}, fake.server(t).URL, channelMode)

	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"app_mention","user":"U1","text":"<@UBOT> usage","channel":"C1","ts":"300.000"}}`)

	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "counts the agent's answers in the thread it is sent in")
	}, flowWait, 20*time.Millisecond)
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "not available yet")
}

// /usage as a reply inside the agent's thread keeps working: the thread-keyed
// lookup hits directly.
func TestUsage_InThreadStillWorks(t *testing.T) {
	fake := newFakeSlackAPI()
	gw := &stubGateway{deltas: []channels.OutboundDelta{
		{Content: "done."},
		{Usage: &channels.TurnUsage{InputTokens: 7, OutputTokens: 3, TotalTokens: 10}},
		{Done: true},
	}}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL, channelMode)

	gw.openConversation(t, "C1", "100.000", "U1", "test-agent")
	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"app_mention","user":"U1","text":"<@UBOT> count pods","channel":"C1","ts":"100.000"}}`)
	require.Eventually(t, func() bool {
		return strings.Contains(fake.streamedText(), "done.")
	}, flowWait, 20*time.Millisecond, "the turn must complete before /usage is sent")

	sendEvent(t, srv, `{"type":"event_callback","event":{"type":"message","user":"U1","text":"usage","channel":"C1","ts":"101.000","thread_ts":"100.000"}}`)
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Last turn — in 7 · out 3")
	}, flowWait, 20*time.Millisecond)
}

// Slack refusing the reply's rendering does not fail a turn the agent
// completed: the thread gets the failed reaction and a note that the reply is
// incomplete, not the generic failure note, and the dispatch succeeds — so the
// completed task is not cancelled server-side (klaus-gateway#242). A refusal
// no retry fixes is sent once, not retried until the turn ends
// (klaus-gateway#529).
func TestTurn_RenderFailureAfterCompletionIsNotAFailedTurn(t *testing.T) {
	fake := newFakeSlackAPI()
	// Every rendering of the reply is refused; other posts (the note) land.
	fake.setFail(pathStartStream, "msg_too_long")
	gw := &stubGateway{
		deltas: []channels.OutboundDelta{
			{Kind: channels.DeltaText, Content: "first half of the answer"},
			{Kind: channels.DeltaText, Content: ", second half of the answer"},
			{Done: true},
		},
		interDeltaDelay: 400 * time.Millisecond,
	}
	_, srv := newEventsAdapter(t, gw, fake.server(t).URL)

	gw.openConversation(t, "D1", "555.000", "U1", "test-agent")
	sendEvent(t, srv, dmEvent("U1", "how many nodes?", "555.000"))
	require.Eventually(t, func() bool {
		return strings.Contains(allText(fake.pathCalls("chat.postMessage")), "Slack refused the rest of the reply: msg_too_long")
	}, flowWait, 20*time.Millisecond, "the thread is told the reply is incomplete")

	require.Equal(t, []string{"eyes", "x"}, fake.reactionNames("reactions.add"), "the failed reaction marks the incomplete reply")
	require.NotContains(t, allText(fake.pathCalls("chat.postMessage")), "turn failed", "a completed turn is not reported as failed")
	require.Len(t, fake.pathCalls(pathStartStream), 1, "msg_too_long on a message that holds nothing yet is permanent")
}

// errTaskGone is the controller's answer for a task it no longer has, as the
// a2a package surfaces it.
var errTaskGone = a2apkg.ErrTaskNotFound
