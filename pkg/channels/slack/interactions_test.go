package slack

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// signRequest adds the Slack signature headers to a request using signingSecret.
func signRequest(t *testing.T, req *http.Request, body []byte, signingSecret string) {
	t.Helper()
	ts := strconv.FormatInt(time.Now().Unix(), 10)
	base := "v0:" + ts + ":" + string(body)
	mac := hmac.New(sha256.New, []byte(signingSecret))
	_, _ = mac.Write([]byte(base))
	sig := "v0=" + hex.EncodeToString(mac.Sum(nil))
	req.Header.Set("X-Slack-Request-Timestamp", ts)
	req.Header.Set("X-Slack-Signature", sig)
}

// slackInteractionPayload builds a minimal block_actions payload encoded as
// the Slack interactions form field.
func slackInteractionPayload(t *testing.T, actionID, threadID, channelID, messageTS, userID string) []byte {
	t.Helper()
	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": userID},
		"channel":   map[string]any{"id": channelID},
		"container": map[string]any{"message_ts": messageTS},
		"message":   map[string]any{"thread_ts": threadID},
		"actions": []any{
			map[string]any{
				"action_id": actionID,
				"value":     threadID,
			},
		},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	return []byte("payload=" + url.QueryEscape(string(data)))
}

// fakeGateway captures SendCompletion calls. The embedded memory facade
// answers every other Gateway call.
type fakeGateway struct {
	*channels.Facade
	deltas []channels.OutboundDelta
	// dispatchErr, when set, is returned by every SendCompletion call.
	dispatchErr error
	// sendErr, when set, is returned by every SendCompletion call.
	sendErr error
	// onResetSession, when set, backs ResetSession; nil reports the reset as
	// unavailable (false, nil).
	onResetSession func(msg channels.InboundMessage) (bool, error)

	mu      sync.Mutex
	sent    []channels.InboundMessage
	sends   int
	lastMsg channels.InboundMessage
}

func (g *fakeGateway) ResetSession(_ context.Context, msg channels.InboundMessage) (bool, error) {
	if g.onResetSession == nil {
		return false, nil
	}
	return g.onResetSession(msg)
}

func (g *fakeGateway) SendCompletion(ctx context.Context, msg channels.InboundMessage) (<-chan channels.OutboundDelta, error) {
	g.mu.Lock()
	g.sent = append(g.sent, msg)
	g.sends++
	g.lastMsg = msg
	g.mu.Unlock()
	if g.dispatchErr != nil {
		return nil, g.dispatchErr
	}
	if g.sendErr != nil {
		return nil, g.sendErr
	}
	if msg.UpdateTaskRecord != nil {
		var mutationErr error
		err := g.UpdateThreadRecord(ctx, msg.Channel, msg.ChannelID, msg.ThreadID, func(entry *store.Entry, _ bool) bool {
			mutationErr = msg.UpdateTaskRecord(entry)
			entry.TaskID, entry.Recovery = "test-task", msg.Recovery
			return mutationErr == nil
		})
		if err != nil {
			return nil, err
		}
		if mutationErr != nil {
			return nil, mutationErr
		}
	}
	ch := make(chan channels.OutboundDelta, len(g.deltas)+1)
	for _, d := range g.deltas {
		ch <- d
	}
	close(ch)
	return ch, nil
}

func (g *fakeGateway) sentMessages() []channels.InboundMessage {
	g.mu.Lock()
	defer g.mu.Unlock()
	return append([]channels.InboundMessage(nil), g.sent...)
}

// sendCount reports how many times SendCompletion (a task resume) was called.
func (g *fakeGateway) sendCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.sends
}

// lastCompletion returns the message of the most recent SendCompletion call.
func (g *fakeGateway) lastCompletion() channels.InboundMessage {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.lastMsg
}

func TestInteractionsHandler_Approve(t *testing.T) {
	const secret = "test-secret"

	// The interactions handler processes the approval asynchronously (Slack
	// requires a fast ack), so the mock server runs in a separate goroutine
	// from the assertions below. Guard the captured calls with a mutex.
	var (
		mu          sync.Mutex
		postCalls   []map[string]any
		updateCalls []map[string]any
	)

	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		buf := new(bytes.Buffer)
		buf.ReadFrom(r.Body) //nolint:errcheck,gosec

		switch r.URL.Path {
		case "/chat.postMessage":
			var v map[string]any
			_ = json.Unmarshal(buf.Bytes(), &v)
			mu.Lock()
			postCalls = append(postCalls, v)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1000.0001"})
		case "/chat.update":
			var v map[string]any
			_ = json.Unmarshal(buf.Bytes(), &v)
			mu.Lock()
			updateCalls = append(updateCalls, v)
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "2000.0001"})
		case "/users.info":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"user": map[string]any{"profile": map[string]any{"email": "clicker@example.com"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": false, "error": fmt.Sprintf("unknown path %s", r.URL.Path)})
		}
	}))
	t.Cleanup(apiSrv.Close)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{
		{Content: "done"},
		{Done: true},
	}}

	a := &Adapter{
		APIBase:      apiSrv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	// The clicker must be permitted in the thread (the initiator, here, whose
	// turn created the pending task) or the decision is refused.
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")

	// Seed a pending task.
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
	})

	body := slackInteractionPayload(t, "hitl_approve", "T001", "C001", "MSG001", "U001")
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)

	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	// The goroutine runs synchronously-enough for the test but let's give it a moment.
	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return len(updateCalls) > 0
	}, flowWait, 10*time.Millisecond)

	// chat.update keeps the card's section and replaces the buttons with who
	// approved.
	mu.Lock()
	gotText := updateCalls[0]["text"]
	gotBlocks, _ := updateCalls[0]["blocks"].([]any)
	mu.Unlock()
	require.Len(t, gotBlocks, 2)
	section := gotBlocks[0].(map[string]any)
	require.Equal(t, "section", section["type"])
	require.Equal(t, "*Approval required*", section["text"].(map[string]any)["text"])
	decided := gotBlocks[1].(map[string]any)
	require.Equal(t, "context", decided["type"])
	require.Equal(t, gotText, decided["elements"].([]any)[0].(map[string]any)["text"])
	require.True(t, strings.HasPrefix(gotText.(string), "Approved by <@U001> · <!date^"), "the card names who approved, and when: %v", gotText)

	// Pending task should be cleared.
	require.Nil(t, takeTask(t, a, "C001", "T001"))
}

// linkedOBO returns a fixed token for one linked Slack user and
// musterlink.ErrNotLinked for everyone else.
type linkedOBO struct {
	user  string
	token string
}

func (o linkedOBO) TokenFor(_ context.Context, slackUserID string) (string, error) {
	if slackUserID == o.user {
		return o.token, nil
	}
	return "", musterlink.ErrNotLinked
}
func (o linkedOBO) LinkURL(string) string { return "https://gw.example.com/link" }
func (o linkedOBO) Unlink(string) error   { return nil }

// newDecisionAdapter builds an adapter whose Slack API accepts every call,
// recording request paths, with a pending task seeded on thread T001.
func newDecisionAdapter(t *testing.T, gw channels.Gateway, obo OBOTokenSource) (*Adapter, func() []string) {
	t.Helper()
	var (
		mu    sync.Mutex
		paths []string
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		paths = append(paths, r.URL.Path)
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/users.info" {
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"user": map[string]any{"profile": map[string]any{"email": "clicker@example.com"}},
			})
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1000.0001"})
	}))
	t.Cleanup(apiSrv.Close)

	a := &Adapter{
		APIBase:      apiSrv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: "test-secret"}, //nolint:gosec
		DefaultAgent: "worker",
		OBO:          obo,
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	// The clicker must be permitted; the first user to interact becomes the
	// thread initiator.
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
	})
	return a, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), paths...)
	}
}

// multiUserOBO mints a distinct token per Slack user; a user absent from the
// map is treated as not linked.
type multiUserOBO map[string]string

func (o multiUserOBO) TokenFor(_ context.Context, slackUserID string) (string, error) {
	if tok, ok := o[slackUserID]; ok {
		return tok, nil
	}
	return "", musterlink.ErrNotLinked
}
func (multiUserOBO) LinkURL(string) string { return "https://gw.example.com/link" }
func (multiUserOBO) Unlink(string) error   { return nil }

// A granted collaborator's button decision resumes the initiator's session
// under the clicker's own token, marked as a collaborator's with the
// initiator's token as the owner's, and the clicker attached as attribution —
// matching the typed-turn path in dispatch.
func TestHandleDecision_CollaboratorClickRunsAsTheClicker(t *testing.T) {
	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	// newDecisionAdapter makes U001 the initiator; U002 is a granted collaborator.
	a, _ := newDecisionAdapter(t, gw, multiUserOBO{"U001": "tok-initiator", "U002": "tok-collab"})
	a.accessPolicy().Grant(t.Context(), "C001", "T001", "U002")

	err := a.handleDecision(t.Context(), "C001", "T001", "MSG001", "U002", hitlAction{kind: hitlApprove})
	require.NoError(t, err)

	sent := gw.sentMessages()
	require.Len(t, sent, 1)
	require.Equal(t, "tok-collab", sent[0].BearerToken, "the click runs under the clicker's own token")
	require.True(t, sent[0].Collaborator)
	require.Equal(t, "tok-initiator", sent[0].OwnerToken)
	require.Equal(t, "clicker@example.com", sent[0].Author,
		"the clicker is attached as attribution")
}

// When the initiator's token cannot be minted (unlinked), a granted
// collaborator's click still runs as the clicker, without an owner token.
func TestHandleDecision_CollaboratorClickFallsBackWhenInitiatorUnavailable(t *testing.T) {
	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	// U001 is the initiator but unlinked; U002 is a granted, linked collaborator.
	a, _ := newDecisionAdapter(t, gw, multiUserOBO{"U002": "tok-collab"})
	a.accessPolicy().Grant(t.Context(), "C001", "T001", "U002")

	err := a.handleDecision(t.Context(), "C001", "T001", "MSG001", "U002", hitlAction{kind: hitlApprove})
	require.NoError(t, err)

	sent := gw.sentMessages()
	require.Len(t, sent, 1)
	require.Equal(t, "tok-collab", sent[0].BearerToken)
	require.True(t, sent[0].Collaborator)
	require.Empty(t, sent[0].OwnerToken, "the unlinked initiator has no token to lend")
}

// errCorruptHistoryUnit mimics the model API rejection kagent relays for a
// session whose history has a tool_use with no tool_result.
var errCorruptHistoryUnit = errors.New("a2a error -32603: Error code: 400 - {'type': 'error', 'error': {'type': 'invalid_request_error', 'message': '`tool_use` ids were found without `tool_result` blocks'}}")

// newCorruptDecisionAdapter is newDecisionAdapter plus capture of every
// chat.postMessage text, so a test can assert which notice was posted.
func newCorruptDecisionAdapter(t *testing.T, gw channels.Gateway, obo OBOTokenSource) (*Adapter, func() []string) {
	t.Helper()
	var (
		mu    sync.Mutex
		posts []string
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/chat.postMessage" {
			text, _ := requestText(r)
			mu.Lock()
			posts = append(posts, text)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1000.0001"})
	}))
	t.Cleanup(apiSrv.Close)

	a := &Adapter{
		APIBase:      apiSrv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: "test-secret"}, //nolint:gosec
		DefaultAgent: "worker",
		OBO:          obo,
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001", TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001"})
	return a, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return append([]string(nil), posts...)
	}
}

// A corrupt-history failure on a button resume resets the session like a
// typed turn does, and the reset presents the identities the turn ran with:
// the clicker's own token, and the initiator's as the owner of the session
// the reset deletes.
func TestHandleDecision_CorruptSessionResetsUnderTurnIdentity(t *testing.T) {
	var (
		mu     sync.Mutex
		resets []channels.InboundMessage
	)
	gw := &fakeGateway{Facade: newMemoryRecorder(),
		deltas: []channels.OutboundDelta{{Err: errCorruptHistoryUnit}},
		onResetSession: func(msg channels.InboundMessage) (bool, error) {
			mu.Lock()
			resets = append(resets, msg)
			mu.Unlock()
			return true, nil
		},
	}
	a, posts := newCorruptDecisionAdapter(t, gw, multiUserOBO{"U001": "tok-initiator", "U002": "tok-collab"})
	a.accessPolicy().Grant(t.Context(), "C001", "T001", "U002")

	err := a.handleDecision(t.Context(), "C001", "T001", "MSG001", "U002", hitlAction{kind: hitlApprove})
	require.Error(t, err)

	mu.Lock()
	defer mu.Unlock()
	require.Len(t, resets, 1, "the corrupt session is deleted once")
	require.Equal(t, "T001", resets[0].ThreadID)
	require.Equal(t, "tok-collab", resets[0].BearerToken)
	require.True(t, resets[0].Collaborator)
	require.Equal(t, "tok-initiator", resets[0].OwnerToken,
		"the reset deletes the initiator's session under the initiator's token")
	require.Contains(t, strings.Join(posts(), "\n"), "The session is reset",
		"the thread is told the session was reset")
	require.False(t, a.hasInterruptedTask(t.Context(), "C001", "T001"),
		"a task inside the deleted session must not stay pending")
}

// A corrupt-history failure that surfaces before the stream (a synchronous
// SendCompletion error) must not leave the pending task behind: the failure
// branch re-stores it, but the recovery deletes the session it points into,
// so the handle is dropped and the retry-inviting failure note is replaced by
// the reset notice.
func TestHandleDecision_CorruptSessionPreStreamDropsInterruptedTask(t *testing.T) {
	gw := &fakeGateway{Facade: newMemoryRecorder(),
		sendErr:        errCorruptHistoryUnit,
		onResetSession: func(channels.InboundMessage) (bool, error) { return true, nil },
	}
	a, posts := newCorruptDecisionAdapter(t, gw, linkedOBO{user: "U001", token: "human-token"})

	err := a.handleDecision(t.Context(), "C001", "T001", "MSG001", "U001", hitlAction{kind: hitlApprove})
	require.Error(t, err)

	require.False(t, a.hasInterruptedTask(t.Context(), "C001", "T001"),
		"the re-stored task points into the deleted session and must be dropped")
	all := strings.Join(posts(), "\n")
	require.Contains(t, all, "The session is reset", "the reset notice is posted")
	require.NotContains(t, all, "try again",
		"the failure note must not invite a retry into the deleted session")
}

// The sign-in URL button opens its link in the browser; its block_actions
// payload is acked without action: no Slack API call, no pending-task
// consumption.
func TestSignInClickIsBareAck(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), &fakeGateway{Facade: newMemoryRecorder()}))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001", TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001"})

	serveInteraction(t, a, secret, oboSignIn, "T001", "C001", "MSG001", "U001")

	time.Sleep(100 * time.Millisecond)
	posts, updates, ephemeral := sink.counts()
	require.Zero(t, posts+updates+ephemeral, "a sign-in click must trigger no Slack call")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "a sign-in click must not consume the pending task")
}

// A button decision that fails before the stream starts must tell the thread:
// the prompt message already shows the decision text, so silence reads as
// success while the task quietly went nowhere.
func TestHandleDecision_ResumeFailurePostsNote(t *testing.T) {
	gw := &fakeGateway{Facade: newMemoryRecorder(), dispatchErr: errors.New("kagent down")}
	a, paths := newDecisionAdapter(t, gw, linkedOBO{user: "U001", token: "human-token"})

	err := a.handleDecision(t.Context(), "C001", "T001", "MSG001", "U001", hitlAction{kind: hitlApprove})
	require.Error(t, err)
	require.NotNil(t, takeTask(t, a, "C001", "T001"), "the task must be re-stored so a typed reply can retry")
	require.Contains(t, paths(), "/chat.postMessage", "a failure note must reach the thread")
}

func TestInteractionsHandler_InvalidSignature(t *testing.T) {
	a := &Adapter{
		Secrets:      Secrets{SigningSecret: "correct-secret"},
		DefaultAgent: "worker",
	}
	a.ixHandler = &interactionsHandler{signingSecret: "correct-secret", adapter: a}

	body := []byte("payload=%7B%7D")
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("X-Slack-Request-Timestamp", "1000000")
	req.Header.Set("X-Slack-Signature", "v0=badhash")

	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusUnauthorized, rr.Code)
}

// --- OBO-enabled button-resume (handleDecision) ---

// ixSink records the Slack Web API calls the interactions path makes.
type ixSink struct {
	mu        sync.Mutex
	posts     []map[string]any
	updates   []map[string]any
	ephemeral []map[string]any
}

func (s *ixSink) counts() (posts, updates, ephemeral int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.posts), len(s.updates), len(s.ephemeral)
}

func (s *ixSink) updateTexts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.updates))
	for _, u := range s.updates {
		if t, ok := u["text"].(string); ok {
			out = append(out, t)
		}
	}
	return out
}

func (s *ixSink) ephemeralTexts() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, 0, len(s.ephemeral))
	for _, e := range s.ephemeral {
		if t, ok := e["text"].(string); ok {
			out = append(out, t)
		}
	}
	return out
}

// newIxSlackServer starts a fake Slack Web API that records chat.postMessage,
// chat.update, and chat.postEphemeral calls and acks everything.
func newIxSlackServer(t *testing.T) (*httptest.Server, *ixSink) {
	t.Helper()
	s := &ixSink{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		buf := new(bytes.Buffer)
		buf.ReadFrom(r.Body) //nolint:errcheck,gosec
		var v map[string]any
		_ = json.Unmarshal(buf.Bytes(), &v)
		switch {
		case strings.HasSuffix(r.URL.Path, "chat.postMessage"):
			s.mu.Lock()
			s.posts = append(s.posts, v)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1000.0001"})
		case strings.HasSuffix(r.URL.Path, "chat.update"):
			s.mu.Lock()
			s.updates = append(s.updates, v)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "2000.0001"})
		case strings.HasSuffix(r.URL.Path, "chat.postEphemeral"):
			s.mu.Lock()
			s.ephemeral = append(s.ephemeral, v)
			s.mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case strings.HasSuffix(r.URL.Path, "users.info"):
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":   true,
				"user": map[string]any{"profile": map[string]any{"email": "clicker@example.com"}},
			})
		default:
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		}
	}))
	t.Cleanup(srv.Close)
	return srv, s
}

// serveInteraction signs and drives a block_actions payload through the
// interactions HTTP handler.
func serveInteraction(t *testing.T, a *Adapter, secret, actionID, threadID, channelID, messageTS, userID string) {
	t.Helper()
	body := slackInteractionPayload(t, actionID, threadID, channelID, messageTS, userID)
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)
}

// A button click whose clicker cannot mint a human token (here: an unlinked /
// different clicker) must leave the pending task AND its buttons intact and drive
// the sign-in prompt, so the click stays retryable — never consume the task or
// rewrite the message to "Approved" before the token gate.
func TestHandleDecision_OBO_TokenMintFailurePreservesTask(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
		OBO:          linkedOBO{user: "U_LINKED", token: "human-token"},
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U_OTHER") // clicker owns the thread; isolate the token gate
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
	})

	serveInteraction(t, a, secret, "hitl_approve", "T001", "C001", "MSG001", "U_OTHER")

	// The sign-in prompt (ephemeral to the clicker, anchored by a thread
	// notice) is the terminal action on the failure path.
	require.Eventually(t, func() bool {
		return strings.Contains(strings.Join(sink.ephemeralTexts(), "\n"), signInForClickLine)
	}, flowWait, 10*time.Millisecond, "token-mint failure must drive a sign-in prompt")

	_, updates, _ := sink.counts()
	require.Zero(t, updates, "buttons must not be rewritten on token-mint failure")
	sink.mu.Lock()
	var threadPosts []map[string]any
	for _, p := range sink.posts {
		if p["channel"] != "U_OTHER" { // the sign-in card in the clicker's DM
			threadPosts = append(threadPosts, p)
		}
	}
	sink.mu.Unlock()
	require.Len(t, threadPosts, 1, "the thread notice must be the only message posted in the thread (no resume placeholder)")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "pending task must be preserved for retry")
	require.Zero(t, gw.sendCount(), "the paused task must not be resumed on token-mint failure")
}

// On a successful token mint the button-resume path is unchanged: the message is
// rewritten to the approval text, the task is consumed, and the resume carries
// the clicker's human token.
func TestHandleDecision_OBO_SuccessResumes(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
		OBO:          linkedOBO{user: "U_LINKED", token: "human-token"},
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U_LINKED") // clicker owns the thread
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
	})

	serveInteraction(t, a, secret, "hitl_approve", "T001", "C001", "MSG001", "U_LINKED")

	require.Eventually(t, func() bool {
		return gw.sendCount() >= 1
	}, flowWait, 10*time.Millisecond, "a linked clicker must resume the paused task")

	require.True(t, slices.ContainsFunc(sink.updateTexts(), func(s string) bool { return strings.HasPrefix(s, "Approved by <@U_LINKED> · ") }), "success path must rewrite the card to name who approved")
	require.False(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "resumed task must be consumed")
	require.Equal(t, "human-token", gw.lastCompletion().BearerToken, "the resume must carry the clicker's human token")
	require.NotNil(t, gw.lastCompletion().Decision, "the resume carries the decision")
}

func TestInteractionsHandler_OnlookerCannotDecide(t *testing.T) {
	const secret = "test-secret"

	var (
		mu        sync.Mutex
		ephemeral int
		resumes   int
	)
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postEphemeral":
			mu.Lock()
			ephemeral++
			mu.Unlock()
		case "/chat.update", "/chat.postMessage":
			mu.Lock()
			resumes++
			mu.Unlock()
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1.1"})
	}))
	t.Cleanup(apiSrv.Close)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	a := &Adapter{
		APIBase:      apiSrv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	// U001 owns the thread; a pending tool call awaits a decision.
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001", TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001"})

	// An onlooker (U999) clicks Approve.
	serveInteraction(t, a, secret, "hitl_approve", "T001", "C001", "MSG001", "U999")

	require.Eventually(t, func() bool {
		mu.Lock()
		defer mu.Unlock()
		return ephemeral > 0
	}, flowWait, 10*time.Millisecond, "onlooker gets an ephemeral refusal")

	// Give any erroneous resume a chance to land, then confirm none did and the
	// pending task is intact for the real owner.
	time.Sleep(150 * time.Millisecond)
	mu.Lock()
	require.Zero(t, resumes, "an onlooker click must not resume or cancel the task")
	mu.Unlock()
	require.NotNil(t, takeTask(t, a, "C001", "T001"), "pending task left intact for the owner")
}

func TestSelectedChoiceIndices(t *testing.T) {
	raw := `{"values":{
		"` + hitlGroupBlock + `":{"` + hitlGroup + `":{
			"selected_options":[{"value":"2"},{"value":"0"}]}},
		"` + hitlGroupBlock + `_1":{"` + hitlGroup + `":{
			"selected_option":{"value":"1"}}},
		"noise":{"other":{"selected_option":{"value":"not-an-index"}}}
	}}`
	var state struct {
		Values map[string]map[string]blockActionState `json:"values"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	flat, _, _ := submitState(state)
	require.Equal(t, []int{0, 1, 2}, flat)
}

func TestSelectedChoicesByQuestion(t *testing.T) {
	raw := `{"values":{
		"` + hitlQGroupPrefix + `_0":{"` + hitlGroup + `":{
			"selected_options":[{"value":"2"},{"value":"0"}]}},
		"` + hitlQGroupPrefix + `_1":{"` + hitlGroup + `":{
			"selected_option":{"value":"1"}}},
		"` + hitlGroupBlock + `":{"` + hitlGroup + `":{"selected_option":{"value":"9"}}},
		"noise":{"other":{"selected_option":{"value":"3"}}}
	}}`
	var state struct {
		Values map[string]map[string]blockActionState `json:"values"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	_, byQuestion, _ := submitState(state)
	require.Equal(t, map[int][]int{0: {0, 2}, 1: {1}}, byQuestion, "only hitl_q_<qi> blocks are grouped per question")
}

func TestSubmitStateTexts(t *testing.T) {
	raw := `{"values":{
		"` + hitlQGroupPrefix + `_1":{"` + hitlText + `":{"type":"plain_text_input","value":"  It is what we run \n"}},
		"` + hitlQGroupPrefix + `_2":{"` + hitlText + `":{"type":"plain_text_input","value":null}},
		"` + hitlQGroupPrefix + `_0":{"` + hitlGroup + `":{"selected_option":{"value":"1"}}},
		"` + hitlGroupBlock + `":{"` + hitlText + `":{"value":"not a form question"}}
	}}`
	var state struct {
		Values map[string]map[string]blockActionState `json:"values"`
	}
	require.NoError(t, json.Unmarshal([]byte(raw), &state))
	_, byQuestion, texts := submitState(state)
	require.Equal(t, map[int]string{1: "It is what we run"}, texts)
	require.Equal(t, map[int][]int{0: {1}}, byQuestion)
}

// A form question without choices is answered in its text input: the Submit
// resumes with the typed text in its slot, or an empty slot when it was left
// empty.
func TestHandleDecision_FormResumesWithTypedAnswer(t *testing.T) {
	const secret = "test-secret"
	for _, tc := range []struct {
		name  string
		text  any
		want1 []string
	}{
		{"typed", "Nothing, thanks", []string{"Nothing, thanks"}},
		{"left empty", nil, []string{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv, _ := newIxSlackServer(t)
			gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
			a := &Adapter{
				APIBase:      srv.URL,
				Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
				DefaultAgent: "worker",
			}
			require.NoError(t, a.Start(t.Context(), gw))
			a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
			storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
				TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
				Prompt: &channels.HitlPrompt{
					ToolName: channels.AskUserToolName,
					Questions: []channels.HitlQuestion{
						{Question: "Which do you like best?", Choices: []string{"Option A", "Option B"}},
						{Question: "Anything else?"},
					},
				},
			})

			inner := map[string]any{
				"type":      "block_actions",
				"user":      map[string]any{"id": "U001"},
				"channel":   map[string]any{"id": "C001"},
				"container": map[string]any{"message_ts": "MSG001"},
				"message":   map[string]any{"thread_ts": "T001"},
				"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": "T001"}},
				"state": map[string]any{"values": map[string]any{
					hitlQGroupPrefix + "_0": map[string]any{hitlGroup: map[string]any{
						"selected_option": map[string]any{"value": "1"},
					}},
					hitlQGroupPrefix + "_1": map[string]any{hitlText: map[string]any{
						"type": "plain_text_input", "value": tc.text,
					}},
				}},
			}
			data, err := json.Marshal(inner)
			require.NoError(t, err)
			body := []byte("payload=" + url.QueryEscape(string(data)))
			req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			signRequest(t, req, body, secret)
			rr := httptest.NewRecorder()
			a.ixHandler.ServeHTTP(rr, req)
			require.Equal(t, http.StatusOK, rr.Code)

			require.Eventually(t, func() bool { return gw.sendCount() >= 1 }, flowWait, 10*time.Millisecond)
			msg := gw.lastCompletion()
			require.NotNil(t, msg.Decision)
			require.Equal(t, [][]string{{"Option B"}, tc.want1}, msg.Decision.AskUserAnswers)
		})
	}
}

// A multi-question ask_user form resumes with one answer slot per question, in
// question order, read out of the per-question state.values blocks.
func TestHandleDecision_FormResumesWithPerQuestionAnswers(t *testing.T) {
	const secret = "test-secret"
	srv, _ := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
		Prompt: &channels.HitlPrompt{
			ToolName: channels.AskUserToolName,
			Questions: []channels.HitlQuestion{
				{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
				{Question: "Features?", Multiple: true, Choices: []string{"Auth", "Logging", "Caching"}},
			},
		},
	})

	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U001"},
		"channel":   map[string]any{"id": "C001"},
		"container": map[string]any{"message_ts": "MSG001"},
		"message":   map[string]any{"thread_ts": "T001"},
		"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": "T001"}},
		"state": map[string]any{"values": map[string]any{
			hitlQGroupPrefix + "_0": map[string]any{hitlGroup: map[string]any{
				"selected_option": map[string]any{"value": "1"},
			}},
			hitlQGroupPrefix + "_1": map[string]any{hitlGroup: map[string]any{
				"selected_options": []any{
					map[string]any{"value": "0"},
					map[string]any{"value": "2"},
				},
			}},
		}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	require.Eventually(t, func() bool { return gw.sendCount() >= 1 }, flowWait, 10*time.Millisecond)

	msg := gw.lastCompletion()
	require.NotNil(t, msg.Decision)
	require.Equal(t, channels.DecisionApprove, msg.Decision.Type)
	require.Equal(t, [][]string{{"MySQL"}, {"Auth", "Caching"}}, msg.Decision.AskUserAnswers)
}

// A Submit on a multi-question form with a question still unanswered must leave
// the task pending and nudge, not resume with an empty answer slot.
func TestHandleDecision_FormIncompleteNudges(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
		Prompt: &channels.HitlPrompt{
			ToolName: channels.AskUserToolName,
			Questions: []channels.HitlQuestion{
				{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
				{Question: "Features?", Choices: []string{"Auth", "Logging"}},
			},
		},
	})

	// Only the first question is answered.
	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U001"},
		"channel":   map[string]any{"id": "C001"},
		"container": map[string]any{"message_ts": "MSG001"},
		"message":   map[string]any{"thread_ts": "T001"},
		"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": "T001"}},
		"state": map[string]any{"values": map[string]any{
			hitlQGroupPrefix + "_0": map[string]any{hitlGroup: map[string]any{
				"selected_option": map[string]any{"value": "0"},
			}},
		}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	require.Eventually(t, func() bool {
		_, _, eph := sink.counts()
		return eph >= 1
	}, flowWait, 10*time.Millisecond, "incomplete form must nudge the user")
	require.Zero(t, gw.sendCount(), "incomplete form must not resume the task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "incomplete form must leave the task pending")
	require.Contains(t, sink.ephemeralTexts(), formIncompleteNudge, "partial form must use the answer-every-question nudge")
	posts, updates, _ := sink.counts()
	require.Zero(t, posts, "incomplete form must not mint a token or prompt sign-in")
	require.Zero(t, updates, "incomplete form must not overwrite the form message")
}

// A multi-question form Submit with nothing selected at all must use the
// answer-every-question nudge, not the single-question pick-an-option nudge.
func TestHandleDecision_FormEmptyUsesFormNudge(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
		Prompt: &channels.HitlPrompt{
			ToolName: channels.AskUserToolName,
			Questions: []channels.HitlQuestion{
				{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
				{Question: "Features?", Choices: []string{"Auth", "Logging"}},
			},
		},
	})

	// hitl_submit with no state → nothing selected on any question.
	serveInteraction(t, a, secret, hitlSubmit, "T001", "C001", "MSG001", "U001")

	require.Eventually(t, func() bool {
		return slices.Contains(sink.ephemeralTexts(), formIncompleteNudge)
	}, flowWait, 10*time.Millisecond, "empty form must use the answer-every-question nudge")
	require.Zero(t, gw.sendCount(), "empty form must not resume the task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "empty form must leave the task pending")
}

// A Submit whose selected indices are all out of range for the pending prompt
// (e.g. a click on a stale form message) must be treated as incomplete and
// nudged, never resumed with an empty answer slot.
func TestHandleDecision_FormStaleSelectionNudges(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
		Prompt: &channels.HitlPrompt{
			ToolName: channels.AskUserToolName,
			Questions: []channels.HitlQuestion{
				{Question: "Database?", Choices: []string{"PostgreSQL", "MySQL"}},
				{Question: "Features?", Choices: []string{"Auth", "Logging"}},
			},
		},
	})

	// Both questions "answered", but every index is out of range for the two
	// two-choice questions of the current prompt.
	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U001"},
		"channel":   map[string]any{"id": "C001"},
		"container": map[string]any{"message_ts": "MSG001"},
		"message":   map[string]any{"thread_ts": "T001"},
		"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": "T001"}},
		"state": map[string]any{"values": map[string]any{
			hitlQGroupPrefix + "_0": map[string]any{hitlGroup: map[string]any{
				"selected_option": map[string]any{"value": "5"},
			}},
			hitlQGroupPrefix + "_1": map[string]any{hitlGroup: map[string]any{
				"selected_option": map[string]any{"value": "9"},
			}},
		}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	require.Eventually(t, func() bool {
		return slices.Contains(sink.ephemeralTexts(), formIncompleteNudge)
	}, flowWait, 10*time.Millisecond, "stale form selection must nudge, not resume")
	require.Zero(t, gw.sendCount(), "stale form selection must not resume the task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "stale form selection must leave the task pending")
}

// A Submit click on a multi-select ask_user widget resumes the paused task with
// the selected choice labels, read out of state.values.
func TestHandleDecision_SubmitResumesWithSelectedAnswers(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-abc",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
		Prompt:    askUserPrompt(true, "Auth", "Logging", "Caching"),
	})

	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U001"},
		"channel":   map[string]any{"id": "C001"},
		"container": map[string]any{"message_ts": "MSG001"},
		"message":   map[string]any{"thread_ts": "T001"},
		"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": "T001"}},
		"state": map[string]any{"values": map[string]any{
			hitlGroupBlock: map[string]any{hitlGroup: map[string]any{
				"selected_options": []any{
					map[string]any{"value": "0"},
					map[string]any{"value": "2"},
				},
			}},
		}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	require.Eventually(t, func() bool { return gw.sendCount() >= 1 }, flowWait, 10*time.Millisecond)

	msg := gw.lastCompletion()
	require.NotNil(t, msg.Decision)
	require.Equal(t, channels.DecisionApprove, msg.Decision.Type)
	require.Equal(t, [][]string{{"Auth", "Caching"}}, msg.Decision.AskUserAnswers)
	require.True(t, slices.ContainsFunc(sink.updateTexts(), func(s string) bool {
		return strings.HasPrefix(s, "Auth, Caching · answered by <@U001> · <!date^")
	}), "the question is rewritten to name the answer, who gave it and when")
}

// A Submit click with nothing selected must leave the task pending and nudge the
// user, not resume with an empty answer.
func TestHandleDecision_SubmitWithNoSelectionIsNudged(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
		Prompt: askUserPrompt(false, "A", "B"),
	})

	// hitl_submit with no state → no selection.
	serveInteraction(t, a, secret, hitlSubmit, "T001", "C001", "MSG001", "U001")

	require.Eventually(t, func() bool {
		_, _, eph := sink.counts()
		return eph >= 1
	}, flowWait, 10*time.Millisecond, "empty submit must nudge the user")
	require.Contains(t, sink.ephemeralTexts(), choiceSelectNudge, "the nudge asks for a choice")
	require.Zero(t, gw.sendCount(), "empty submit must not resume the task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "empty submit must leave the task pending")
}

// An onlooker clicking Submit with nothing selected must be refused by the
// access gate in handleDecision, not handed the incomplete-form nudge (which
// would let them probe the pending widget). Mirrors
// TestInteractionsHandler_OnlookerCannotDecide for the empty-submit path.
func TestHandleDecision_OnlookerEmptySubmitIsRefused(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
		Prompt: askUserPrompt(false, "A", "B"),
	})

	// U999 does not own the thread and was never granted access.
	serveInteraction(t, a, secret, hitlSubmit, "T001", "C001", "MSG001", "U999")

	require.Eventually(t, func() bool {
		_, _, eph := sink.counts()
		return eph >= 1
	}, flowWait, 10*time.Millisecond, "onlooker gets an ephemeral response")
	require.Contains(t, sink.ephemeralTexts(), accessDecisionRefusal, "onlooker must be refused, not nudged")
	require.NotContains(t, sink.ephemeralTexts(), choiceSelectNudge, "onlooker must not see the choice-select nudge")
	require.Zero(t, gw.sendCount(), "onlooker submit must not resume the task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "onlooker submit must leave the task pending")
}

func TestThreadGate_Active(t *testing.T) {
	a := &Adapter{}
	a.gw = newMemoryRecorder()
	active := func(threadID string) bool {
		got, _, _, _, err := a.threadGate(t.Context(), "C001", threadID)
		require.NoError(t, err)
		return got
	}

	require.False(t, active("T001"))

	// An initiator alone (a command word claimed the thread) is no
	// conversation; the agent the picker binds is.
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	require.False(t, active("T001"))
	require.NoError(t, a.bindThreadAgent(t.Context(), "C001", "T001", "sre-agent"))
	require.True(t, active("T001"))

	// Pending task on a different thread.
	storeTask(t, a, "T002", &interruptedTask{TaskID: "x", Channel: "C001"})
	require.True(t, active("T002"))
	require.False(t, a.hasInterruptedTask(t.Context(), "C002", "T002"))
	require.False(t, active("T003"))
}

func TestThreadReplyRoutedWithoutMention(t *testing.T) {
	// A message event with thread_ts set to an active thread should pass
	// toInboundMessage with threadReplyOnly=true.
	ev := slackInnerEvent{
		Type:     "message",
		User:     "U001",
		Text:     "yes please",
		Channel:  "C001",
		TS:       "2000.001",
		ThreadTS: "1000.001",
	}
	msg, ok := ev.toInboundMessage(true)
	require.True(t, ok)
	require.Equal(t, "1000.001", msg.ThreadID)
	require.Equal(t, "yes please", msg.Text)
}

func TestThreadReplyDroppedWhenNotInThread(t *testing.T) {
	// Top-level message.channels event should be dropped in threadReplyOnly mode.
	ev := slackInnerEvent{
		Type:    "message",
		User:    "U001",
		Text:    "hello",
		Channel: "C001",
		TS:      "2000.001",
	}
	_, ok := ev.toInboundMessage(true)
	require.False(t, ok)
}

// TestParkForAccountLink_OrderedAndCappedPerThread verifies the row keeps a
// sender's messages per thread in arrival order, caps each thread's queue
// (dropping the oldest), and isolates threads from one another.
func TestParkForAccountLink_OrderedAndCappedPerThread(t *testing.T) {
	a, _ := newTestAdapter(t)
	for i := 1; i <= maxParkedMessages+2; i++ {
		dropped, err := a.parkForAccountLink(t.Context(), channels.InboundMessage{ThreadID: "T1", MessageID: fmt.Sprintf("1.%d", i), Text: fmt.Sprintf("m%d", i)}, "C1", "U1")
		require.NoError(t, err)
		require.Equal(t, i > maxParkedMessages, dropped)
	}
	_, err := a.parkForAccountLink(t.Context(), channels.InboundMessage{ThreadID: "T2", MessageID: "2.1", Text: "other"}, "C1", "U1")
	require.NoError(t, err)

	first, err := a.readHeld(t.Context(), "C1", "T1")
	require.NoError(t, err)
	var texts []string
	for _, m := range first.AwaitingLink["U1"] {
		texts = append(texts, m.Msg.Text)
	}
	require.Equal(t, []string{"m3", "m4", "m5", "m6", "m7"}, texts, "oldest dropped past the cap, order preserved")
	second, err := a.readHeld(t.Context(), "C1", "T2")
	require.NoError(t, err)
	require.Len(t, second.AwaitingLink["U1"], 1, "other threads are independent")
}

// captureChatUpdates spins up a fake Slack API that records chat.update JSON
// bodies and returns ok for everything else.
func captureChatUpdates(t *testing.T) (*httptest.Server, func() []map[string]any) {
	t.Helper()
	var mu sync.Mutex
	var updates []map[string]any
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "chat.update") {
			var v map[string]any
			_ = json.NewDecoder(r.Body).Decode(&v)
			mu.Lock()
			updates = append(updates, v)
			mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(srv.Close)
	return srv, func() []map[string]any {
		mu.Lock()
		defer mu.Unlock()
		return append([]map[string]any(nil), updates...)
	}
}

// A recorded sign-in prompt is rewritten in place (chat.update on its anchor)
// once the link completes, and the anchor is drained so a second link event is
// a no-op.
func TestOnUserLinkedRewritesSignInAnchor(t *testing.T) {
	srv, updates := captureChatUpdates(t)

	a := &Adapter{
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase: srv.URL,
	}
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})

	a.OnUserLinked(t.Context(), "U001", "alice@example.com")
	require.Eventually(t, func() bool { return len(updates()) == 1 },
		flowWait, 10*time.Millisecond, "the anchor must be rewritten after linking")
	call := updates()[0]
	require.Equal(t, "C1", call["channel"])
	require.Equal(t, "111.111", call["ts"])
	text, _ := call["text"].(string)
	require.Contains(t, text, "Signed in")
	require.NotContains(t, text, "@", "the in-thread rewrite carries no email; identity is confirmed on the browser page")
	require.NotContains(t, text, "Bringing in", "no parked replay, no handoff wording")

	// Anchors are drained on first use.
	a.OnUserLinked(t.Context(), "U001", "alice@example.com")
	time.Sleep(100 * time.Millisecond)
	require.Len(t, updates(), 1, "a second link event must not rewrite again")
}

// A failed anchor rewrite re-records the anchor: the drained entry would
// otherwise leave a live sign-in button for a linked user forever, with no
// later pass able to converge it.
func TestOnUserLinkedFailedRewriteRerecordsAnchor(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
	}))
	t.Cleanup(srv.Close)

	a := &Adapter{
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase: srv.URL,
		Logger:  slog.New(slog.DiscardHandler),
	}
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})

	a.OnUserLinked(t.Context(), "U001", "alice@example.com")
	require.Eventually(t, func() bool {
		a.signInPromptedMu.Lock()
		defer a.signInPromptedMu.Unlock()
		entry, ok := a.signInPrompted[userThreadKey("C1", "T1", "U001")]
		return ok && entry.value.ts == "111.111"
	}, flowWait, 10*time.Millisecond, "the anchor must survive a failed rewrite")
}

// An anchor re-recorded after a failed rewrite is converged by the user's next
// successful token use, so the stale "Sign in" button does not outlive the
// transient Slack error that stranded it.
func TestTokenUseConvergesFailedAnchorRewrite(t *testing.T) {
	var updates atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if strings.HasSuffix(r.URL.Path, "chat.update") && updates.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"ts":"1234.5678"}`))
	}))
	t.Cleanup(srv.Close)

	a := &Adapter{
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase: srv.URL,
		Logger:  slog.New(slog.DiscardHandler),
		OBO:     linkedOBO{user: "U001", token: "human-token"},
	}
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})

	a.OnUserLinked(t.Context(), "U001", "alice@example.com")
	// updates==1 proves the link-time rewrite drained the anchor and failed;
	// an entry present after that is therefore the re-record, not the original.
	require.Eventually(t, func() bool {
		if updates.Load() != 1 {
			return false
		}
		a.signInPromptedMu.Lock()
		defer a.signInPromptedMu.Unlock()
		entry, ok := a.signInPrompted[userThreadKey("C1", "T1", "U001")]
		return ok && entry.value.ts == "111.111"
	}, flowWait, 10*time.Millisecond, "the first rewrite fails and re-records the anchor")

	_, ok, _ := a.humanToken(t.Context(), "C1", "T1", "U001")
	require.True(t, ok)
	require.Eventually(t, func() bool {
		if updates.Load() != 2 {
			return false
		}
		a.signInPromptedMu.Lock()
		defer a.signInPromptedMu.Unlock()
		_, stillThere := a.signInPrompted[userThreadKey("C1", "T1", "U001")]
		return !stillThere
	}, flowWait, 10*time.Millisecond, "a successful token use must retry the rewrite and drain the anchor")
}

// The rewritten confirmation is one fixed phrase: even a link that is about to
// replay a parked question to the agent must not name the agent. The replay's
// own output is the handoff signal, so every rewrite path (the link callback
// and the convergence re-checks) produces identical text.
func TestOnUserLinkedAnchorNeverNamesAgent(t *testing.T) {
	srv, updates := captureChatUpdates(t)

	a := &Adapter{
		Secrets:      Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase:      srv.URL,
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), &fakeGateway{Facade: newMemoryRecorder()}))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	a.accessPolicy().SetInitiator(t.Context(), "C1", "T1", "U001") // the parked user owns the thread, so the replay reaches the agent
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})
	_, err := a.parkForAccountLink(t.Context(), channels.InboundMessage{SenderID: "U001", ThreadID: "T1", MessageID: "T1", Text: "what failed?"}, "C1", "U001")
	require.NoError(t, err)

	a.OnUserLinked(t.Context(), "U001", "alice@example.com")
	require.Eventually(t, func() bool { return len(updates()) == 1 },
		flowWait, 10*time.Millisecond, "the anchor must be rewritten after linking")
	text, _ := updates()[0]["text"].(string)
	require.Contains(t, text, "Signed in")
	require.NotContains(t, text, "@", "the in-thread rewrite carries no email")
	require.NotContains(t, text, "worker", "the rewrite must not name the agent")
	require.NotContains(t, text, "Bringing in", "the rewrite must not announce a handoff")
}

// OnUserLinked is the musterlink OnLinked hook, whose contract is that it must
// not block: HandleCallback renders the "signed in, close this tab" page only
// after it returns. The anchor rewrite is a Slack round-trip (up to a 10s
// client timeout), so it must run off the callback goroutine — a slow or hung
// Slack API must not delay the user's success page.
func TestOnUserLinkedDoesNotBlockOnAnchorRewrite(t *testing.T) {
	release := make(chan struct{})
	hit := make(chan struct{}, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "chat.update") {
			select {
			case hit <- struct{}{}:
			default:
			}
			<-release // hold the call open, mimicking a slow Slack API
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true,"ts":"1234.5678"}`)
	}))
	t.Cleanup(func() {
		close(release)
		srv.Close()
	})

	a := &Adapter{
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase: srv.URL,
	}
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})

	returned := make(chan struct{})
	go func() {
		a.OnUserLinked(context.Background(), "U001", "alice@example.com")
		close(returned)
	}()

	select {
	case <-returned:
	case <-time.After(2 * time.Second):
		t.Fatal("OnUserLinked blocked on the anchor rewrite")
	}

	// The rewrite still fires, just asynchronously.
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("anchor rewrite never ran")
	}
}

// A link path that cannot resolve the email (the park-after-link re-check)
// still rewrites the prompt, with a generic confirmation.
func TestOnUserLinkedEmptyEmailUsesGenericText(t *testing.T) {
	srv, updates := captureChatUpdates(t)

	a := &Adapter{
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		APIBase: srv.URL,
	}
	a.recordSignInAnchor("C1", "U001", "T1", signInAnchor{channel: "C1", ts: "111.111"})
	a.OnUserLinked(t.Context(), "U001", "")

	require.Eventually(t, func() bool { return len(updates()) == 1 },
		flowWait, 10*time.Millisecond)
	text, _ := updates()[0]["text"].(string)
	require.Contains(t, text, "Signed in")
	require.NotContains(t, text, "Signed in as")
}

func TestTakeSignInAnchorsSkipsExpiredAndUnposted(t *testing.T) {
	a := &Adapter{signInPrompted: map[userThread]ttlEntry[signInAnchor]{
		userThreadKey("C1", "T1", "U1"): {value: signInAnchor{channel: "C1", ts: "1.1"}, expires: time.Now().Add(-time.Minute)},
		userThreadKey("C1", "T2", "U1"): {expires: time.Now().Add(time.Hour)}, // reserved but the post failed: no ts
		userThreadKey("C1", "T3", "U1"): {value: signInAnchor{channel: "C1", ts: "3.3"}, expires: time.Now().Add(time.Hour)},
		userThreadKey("C1", "T1", "U2"): {value: signInAnchor{channel: "C1", ts: "9.9"}, expires: time.Now().Add(time.Hour)},
	}}
	require.Equal(t, []signInAnchor{{channel: "C1", ts: "3.3", threadID: "T3", originChannel: "C1"}}, a.takeSignInAnchors("U1"))
	require.Empty(t, a.takeSignInAnchors("U1"), "take clears the user's entries")
	require.Len(t, a.takeSignInAnchors("U2"), 1, "other users' entries are untouched")
}

func TestRecordSignInAnchorRePromptOverwrites(t *testing.T) {
	a := &Adapter{}
	a.recordSignInAnchor("C1", "U1", "T1", signInAnchor{channel: "C1", ts: "1.1"})
	a.recordSignInAnchor("C1", "U1", "T1", signInAnchor{channel: "C1", ts: "2.2"})
	anchors := a.takeSignInAnchors("U1")
	require.Len(t, anchors, 1)
	require.False(t, anchors[0].nudgedAt.IsZero(), "recording arms the nudge throttle")
	anchors[0].nudgedAt = time.Time{}
	require.Equal(t, []signInAnchor{{channel: "C1", ts: "2.2", threadID: "T1", originChannel: "C1"}}, anchors)
}

// A click on a prompt message whose task was already resumed (the thread
// paused again on a different prompt) must be refused as superseded: its raw
// selection indices would otherwise map onto the newer prompt's choices and
// deliver answers the user never saw.
func TestHandleDecision_StaleSubmitRefusedAsSuperseded(t *testing.T) {
	const secret = "test-secret"
	srv, sink := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	// The thread's CURRENT pending prompt (task-B): one question, choices x/y.
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID:    "task-B",
		AgentRef:  "worker",
		Channel:   "C001",
		ChannelID: "C001",
		Prompt: &channels.HitlPrompt{
			ToolName:  channels.AskUserToolName,
			Questions: []channels.HitlQuestion{{Question: "Proceed how?", Choices: []string{"x-fast", "y-safe"}}},
		},
	})

	// Submit clicked on the OLD form message rendered for task-A, with an
	// in-range selection that would resolve against task-B's choices.
	inner := map[string]any{
		"type":      "block_actions",
		"user":      map[string]any{"id": "U001"},
		"channel":   map[string]any{"id": "C001"},
		"container": map[string]any{"message_ts": "MSG-OLD-FORM"},
		"message":   map[string]any{"thread_ts": "T001"},
		"actions":   []any{map[string]any{"action_id": hitlSubmit, "value": encodeHitlValue("T001", "task-A", "")}},
		"state": map[string]any{"values": map[string]any{
			hitlQGroupPrefix + "_0": map[string]any{hitlGroup: map[string]any{
				"selected_option": map[string]any{"value": "0"},
			}},
		}},
	}
	data, err := json.Marshal(inner)
	require.NoError(t, err)
	body := []byte("payload=" + url.QueryEscape(string(data)))
	req := httptest.NewRequest(http.MethodPost, "/channels/slack/interactions", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	signRequest(t, req, body, secret)
	rr := httptest.NewRecorder()
	a.ixHandler.ServeHTTP(rr, req)
	require.Equal(t, http.StatusOK, rr.Code)

	require.Eventually(t, func() bool {
		for _, text := range sink.updateTexts() {
			if strings.Contains(text, "newer prompt replaced") {
				return true
			}
		}
		return false
	}, flowWait, 10*time.Millisecond, "the stale prompt message is rewritten as superseded")
	require.Zero(t, gw.sendCount(), "a stale click must not resume the newer pending task")
	require.True(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "the pending task stays resumable")
}

// A legacy button value (raw threadID, no task binding) still routes: the
// staleness check is skipped, not failed closed, so buttons posted by older
// gateway versions keep working across a deploy.
func TestHandleDecision_LegacyRawValueStillRoutes(t *testing.T) {
	const secret = "test-secret"
	srv, _ := newIxSlackServer(t)

	gw := &fakeGateway{Facade: newMemoryRecorder()}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
		DefaultAgent: "worker",
	}
	require.NoError(t, a.Start(t.Context(), gw))

	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001",
		TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001",
	})

	serveInteraction(t, a, secret, hitlApprove, "T001", "C001", "MSG001", "U001")

	require.Eventually(t, func() bool { return gw.sendCount() == 1 },
		flowWait, 10*time.Millisecond, "the legacy approve click resumes the task")
	require.Equal(t, "task-abc", gw.lastCompletion().TaskID)
}

// newReplicaPair starts two adapters on one store, as two gateway processes
// sharing the routing store run, each with its own gateway counting what it
// resumes.
func newReplicaPair(t *testing.T, secret string) (a, b *Adapter, gwA, gwB *fakeGateway) {
	t.Helper()
	srv, _ := newIxSlackServer(t)
	shared := newMemoryRecorder()
	start := func() (*Adapter, *fakeGateway) {
		gw := &fakeGateway{Facade: shared, deltas: []channels.OutboundDelta{{Content: "done"}, {Done: true}}}
		replica := &Adapter{
			APIBase:      srv.URL,
			Secrets:      Secrets{BotToken: "test-bot-token", SigningSecret: secret}, //nolint:gosec
			DefaultAgent: "worker",
			OBO:          linkedOBO{user: "U_LINKED", token: "human-token"},
		}
		require.NoError(t, replica.Start(t.Context(), gw))
		t.Cleanup(func() { _ = replica.Stop(context.Background()) })
		return replica, gw
	}
	a, gwA = start()
	b, gwB = start()
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U_LINKED")
	return a, b, gwA, gwB
}

// A click that reaches another process than the one that posted the prompt
// resumes the task: the interrupted task is the thread's row's, not a
// process's.
func TestHandleDecision_ClickOnAnotherReplicaResumes(t *testing.T) {
	const secret = "test-secret"
	a, b, gwA, gwB := newReplicaPair(t, secret)
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001", TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001"})

	serveInteraction(t, b, secret, "hitl_approve", "T001", "C001", "MSG001", "U_LINKED")

	require.Eventually(t, func() bool { return gwB.sendCount() == 1 }, flowWait, 10*time.Millisecond,
		"the replica that got the click resumes the task the other one stored")
	require.Zero(t, gwA.sendCount())
	require.False(t, a.hasInterruptedTask(t.Context(), "C001", "T001"), "the resumed task leaves the row for both replicas")
}

// Two clicks on one prompt, each reaching another process, resume the task
// once: taking it from the row is a compare-and-set only one of them wins.
func TestHandleDecision_ClicksOnTwoReplicasResumeOnce(t *testing.T) {
	const secret = "test-secret"
	a, b, gwA, gwB := newReplicaPair(t, secret)
	storeTask(t, a, "T001", &interruptedTask{PromptTS: "MSG001", TaskID: "task-abc", AgentRef: "worker", Channel: "C001", ChannelID: "C001"})

	var clicks sync.WaitGroup
	for _, replica := range []*Adapter{a, b} {
		clicks.Go(func() { serveInteraction(t, replica, secret, "hitl_approve", "T001", "C001", "MSG001", "U_LINKED") })
	}
	clicks.Wait()

	sends := func() int { return gwA.sendCount() + gwB.sendCount() }
	require.Eventually(t, func() bool { return sends() == 1 }, flowWait, 10*time.Millisecond, "one click resumes the task")
	require.Never(t, func() bool { return sends() > 1 }, 200*time.Millisecond, 10*time.Millisecond, "the other click resumes nothing")
}
