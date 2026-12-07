package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// The help reply is a header, one group per activity — how a conversation
// starts first, then the command words, with agent selection and sign-in only
// when the gateway has them — how the command words reach the bot, and the
// Inspect shortcut; the mention names the bot when its name is known. The
// start group names the configured slash command as typed and the shortcut by
// its name, not as something to type.
func TestHelpBlocks(t *testing.T) {
	contextText := func(b any) string {
		return b.(map[string]any)[bkElements].([]any)[0].(map[string]any)[bkText].(string)
	}
	// groups returns the group titles of the rich_text block, and the first
	// item of each group as "label|style".
	groups := func(rich any) (titles, firsts []string) {
		for _, el := range rich.(map[string]any)[bkElements].([]any) {
			m := el.(map[string]any)
			switch m[bkType] {
			case "rich_text_section":
				titles = append(titles, m[bkElements].([]any)[0].(map[string]any)[bkText].(string))
			case "rich_text_list":
				first := m[bkElements].([]any)[0].(map[string]any)[bkElements].([]any)[0].(map[string]any)
				style := ""
				for k := range first[bkStyle].(map[string]any) {
					style = k
				}
				firsts = append(firsts, first[bkText].(string)+"|"+style)
			}
		}
		return titles, firsts
	}

	text, blocks := helpBlocks("swarmgeist", "/swarmgeist", true, true, "")
	require.Len(t, blocks, 4)
	require.Equal(t, "header", blocks[0].(map[string]any)[bkType])
	titles, firsts := groups(blocks[1])
	require.Equal(t, []string{"Start a conversation", "In a thread", "Agents", "Account"}, titles)
	require.Equal(t, "/swarmgeist [question]|code", firsts[0], "the slash command is typed, as configured")
	require.Equal(t, "Send a command word as the word alone, in a direct message or in a thread @swarmgeist is in; anywhere else mention @swarmgeist first.", contextText(blocks[2]))
	require.Equal(t, helpShortcutNote, contextText(blocks[3]))
	require.Equal(t, "Commands: /swarmgeist [question], stop, usage, mute, agents, login, logout", text,
		"the fallback lists what is typed: every command word is a plain word, the shortcut is clicked")

	shortcut := blocks[1].(map[string]any)[bkElements].([]any)[1].(map[string]any)[bkElements].([]any)[1].(map[string]any)[bkElements].([]any)[0].(map[string]any)
	require.Equal(t, helpAskAgentShortcut, shortcut[bkText])
	require.Equal(t, map[string]any{"bold": true}, shortcut[bkStyle], "a shortcut is a name, not a code label")

	_, blocks = helpBlocks("", "/agent", false, false, "")
	titles, firsts = groups(blocks[1])
	require.Equal(t, []string{"Start a conversation", "In a thread"}, titles, "no agent selection, no sign-in")
	require.Equal(t, "/agent [question]|code", firsts[0])
	require.Equal(t, "Send a command word as the word alone, in a direct message or in a thread the bot is in; anywhere else mention the bot first.", contextText(blocks[2]))

	// A message that found no conversation gets the same help, led by the
	// line that says so, in the blocks and in the notification text.
	text, blocks = helpBlocks("swarmgeist", "/swarmgeist", true, true, noConversationLead)
	require.Len(t, blocks, 5)
	require.Equal(t, bkSection, blocks[1].(map[string]any)[bkType])
	require.Equal(t, noConversationLead, blocks[1].(map[string]any)[bkText].(map[string]any)[bkText])
	titles, _ = groups(blocks[2])
	require.Equal(t, []string{"Start a conversation", "In a thread", "Agents", "Account"}, titles)
	require.True(t, strings.HasPrefix(text, noConversationLead+" Commands: /swarmgeist"), text)
}

// A transient users.info failure must not be cached: the guarantee is
// "resolve once", not "attempt once". The next call retries the name lookup
// (without repeating auth.test) and picks up the profile display name.
func TestResolveIdentity_RetriesNameLookupAfterTransientFailure(t *testing.T) {
	var authTestCalls, usersInfoCalls atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/auth.test", func(w http.ResponseWriter, _ *http.Request) {
		authTestCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true,"user_id":"UBOT","user":"klaus_bot"}`))
	})
	mux.HandleFunc("/users.info", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if usersInfoCalls.Add(1) == 1 {
			_, _ = w.Write([]byte(`{"ok":false,"error":"internal_error"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"user":{"profile":{"display_name":"Swarmgeist"}}}`))
	})
	ts := httptest.NewServer(mux)
	t.Cleanup(ts.Close)
	a := &Adapter{
		APIBase: ts.URL,
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		Logger:  slog.New(slog.DiscardHandler),
	}

	id, name := a.resolveIdentity(t.Context())
	require.Equal(t, "UBOT", id)
	require.Equal(t, "klaus_bot", name, "the failed lookup falls back to the auth.test username")

	id, name = a.resolveIdentity(t.Context())
	require.Equal(t, "UBOT", id)
	require.Equal(t, "Swarmgeist", name, "the failed lookup is retried, not cached")
	require.Equal(t, int32(1), authTestCalls.Load(), "the ID from auth.test is kept across the retry")

	_, name = a.resolveIdentity(t.Context())
	require.Equal(t, "Swarmgeist", name)
	require.Equal(t, int32(2), usersInfoCalls.Load(), "the resolved identity is cached")
}

// fakeSlackServer records postMessage and postEphemeral calls and returns
// minimal OK responses.
type fakeSlackServer struct {
	posts      atomic.Int32 // posts into a conversation; a DM addressed by user ID counts in dms
	dms        atomic.Int32
	ephemerals atomic.Int32
	updates    atomic.Int32

	mu             sync.Mutex
	postTexts      []string
	postBodies     []string
	dmBodies       []string
	ephemeralTexts []string
	updateTexts    []string
	updateBodies   []string
}

// requestText is the text field of a form or JSON Slack call, and the raw body
// for the record.
func requestText(r *http.Request) (text, raw string) {
	if strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
		b, _ := io.ReadAll(r.Body)
		var body map[string]any
		_ = json.Unmarshal(b, &body)
		text, _ = body["text"].(string)
		return text, string(b)
	}
	_ = r.ParseForm()
	return r.PostFormValue("text"), r.PostForm.Encode()
}

func (f *fakeSlackServer) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/chat.postMessage", func(w http.ResponseWriter, r *http.Request) {
		text, raw := requestText(r)
		// A post addressed by user ID is a DM: Slack answers with the D…
		// conversation it opened.
		var addressed struct {
			Channel string `json:"channel"`
		}
		_ = json.Unmarshal([]byte(raw), &addressed)
		if user, ok := strings.CutPrefix(addressed.Channel, "U"); ok {
			f.dms.Add(1)
			f.mu.Lock()
			f.dmBodies = append(f.dmBodies, raw)
			f.mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "dm.0001", "channel": "D" + user})
			return
		}
		f.posts.Add(1)
		f.mu.Lock()
		f.postBodies = append(f.postBodies, raw)
		f.mu.Unlock()
		if text != "" {
			f.mu.Lock()
			f.postTexts = append(f.postTexts, text)
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1234.5678"})
	})
	mux.HandleFunc("/chat.postEphemeral", func(w http.ResponseWriter, r *http.Request) {
		f.ephemerals.Add(1)
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if text, _ := body["text"].(string); text != "" {
			f.mu.Lock()
			f.ephemeralTexts = append(f.ephemeralTexts, text)
			f.mu.Unlock()
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
	})
	mux.HandleFunc("/chat.update", func(w http.ResponseWriter, r *http.Request) {
		f.updates.Add(1)
		text, raw := requestText(r)
		f.mu.Lock()
		f.updateTexts = append(f.updateTexts, text)
		f.updateBodies = append(f.updateBodies, raw)
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1234.5678"})
	})
	mux.HandleFunc("/chat.getPermalink", func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true,
			"permalink": "https://slack.test/archives/" + r.PostFormValue("channel") + "/p" + r.PostFormValue("message_ts")})
	})
	return mux
}

func newTestAdapter(t *testing.T) (*Adapter, *fakeSlackServer) {
	t.Helper()
	srv := &fakeSlackServer{}
	ts := httptest.NewServer(srv.handler())
	t.Cleanup(ts.Close)
	a := &Adapter{
		APIBase: ts.URL,
		Secrets: Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		Logger:  slog.New(slog.DiscardHandler),
	}
	a.gw = newMemoryRecorder()
	t.Cleanup(func() { require.NoError(t, a.Stop(context.WithoutCancel(t.Context()))) })
	return a, srv
}

func TestHandleCommand_Stop_CancelsTurnDeliveryRecord(t *testing.T) {
	a, srv := newTestAdapter(t)

	cancelled := make(chan struct{})
	cancel := func() { close(cancelled) }

	a.threadsMu.Lock()
	a.threads = map[store.Key]*threadState{slackThreadKey("C001", "T001"): {slot: &turnSlot{turn: &turn{cancel: cancel}}}}
	a.threadsMu.Unlock()

	// U001 is the first to interact, so becomes the initiator and is permitted.
	cmd := &command{Name: "stop"}
	consumed := a.handleCommand(t.Context(), cmd, "U001", "C001", "T001")
	require.True(t, consumed)
	select {
	case <-cancelled:
	default:
		t.Fatal("expected cancel to be called")
	}
	require.Equal(t, int32(1), srv.posts.Load()) // the "⏹ Stopped." reply
}

func TestHandleCommand_Stop_NoTurnIsNoop(t *testing.T) {
	a, srv := newTestAdapter(t)
	cmd := &command{Name: "stop"}
	consumed := a.handleCommand(t.Context(), cmd, "U001", "C001", "T001")
	require.True(t, consumed)
	require.Equal(t, int32(1), srv.posts.Load(), `the idle thread gets the "nothing is running" reply`)
}

// A /stop during a turn's start window (thread slot held, turn not yet
// registered) must stop that turn: the request is recorded on the slot,
// consumed by registerTurn (cancelling the fresh turn), and dies with the
// slot when the turn never registers, so it cannot leak into a later turn.
func TestStopThread_StartWindow(t *testing.T) {
	a := &Adapter{Logger: slog.New(slog.DiscardHandler)}
	require.False(t, a.stopThread(t.Context(), "", "T1"), "an idle thread has nothing to stop")

	require.True(t, a.acquireThread(t.Context(), "", "T1"))
	require.True(t, a.stopThread(t.Context(), "", "T1"), "a turn in its start window is stoppable")
	turnCtx, done := a.registerTurn(t.Context(), "", "T1")
	require.ErrorIs(t, turnCtx.Err(), context.Canceled, "the recorded stop cancels the turn at registration")
	done()
	a.releaseThread("", "T1")

	require.True(t, a.acquireThread(t.Context(), "", "T1"))
	require.True(t, a.stopThread(t.Context(), "", "T1"))
	a.releaseThread("", "T1") // the turn aborted before registering
	require.True(t, a.acquireThread(t.Context(), "", "T1"))
	turnCtx2, done2 := a.registerTurn(t.Context(), "", "T1")
	require.NoError(t, turnCtx2.Err(), "a stop that died with its slot must not cancel a later turn")
	done2()
	a.releaseThread("", "T1")

	require.False(t, a.stopThread(t.Context(), "", "T2"), "a stop cannot be recorded against an idle thread")
	require.True(t, a.acquireThread(t.Context(), "", "T2"))
	turnCtx3, done3 := a.registerTurn(t.Context(), "", "T2")
	require.NoError(t, turnCtx3.Err(), "an idle-thread stop attempt leaves nothing behind")
	done3()
	a.releaseThread("", "T2")
}

// TestHandleCommand_OnlookerRefused verifies #124: once a thread has an
// initiator, a user who has not been allowed to instruct cannot run the
// state-changing / info commands.
func TestHandleCommand_OnlookerRefused(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001") // U001 initiates

	for _, name := range []string{"stop", "usage"} {
		require.True(t, a.handleCommand(t.Context(), &command{Name: name}, "U002", "C001", "T001"))
	}
	require.Equal(t, int32(2), srv.posts.Load(), "each refusal posts one message")
}

// TestHandleCommand_GrantedUserAllowed verifies a collaborator the initiator
// approved may run the gated commands.
func TestHandleCommand_GrantedUserAllowed(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.accessPolicy().SetInitiator(t.Context(), "C001", "T001", "U001")
	a.accessPolicy().Grant(t.Context(), "C001", "T001", "U002")

	require.True(t, a.handleCommand(t.Context(), &command{Name: "usage"}, "U002", "C001", "T001"))
	require.Equal(t, int32(1), srv.posts.Load(), "a granted collaborator can run the gated commands")
}

// A linked user's /login confirms their identity ephemerally: the linked email
// must never land as a regular message in a shared thread.
func TestHandleCommand_LoginLinkedConfirmsEphemerally(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = identOBO{}

	require.True(t, a.handleCommand(t.Context(), &command{Name: "login"}, "U1", "C1", "T1"))
	require.Equal(t, int32(0), srv.posts.Load(), "the identity confirmation must not be a public message")
	require.Equal(t, int32(1), srv.ephemerals.Load())
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Contains(t, srv.ephemeralTexts[0], "user@example.test")
}

// deadLinkOBO reports a linked identity whose tokens no longer work, like a
// store entry surviving an identity-provider revocation: the linker drops the
// link on invalid_grant and reports ErrNotLinked.
type deadLinkOBO struct{ identOBO }

func (deadLinkOBO) TokenFor(context.Context, string) (string, error) {
	return "", musterlink.ErrNotLinked
}

// storeDownOBO is a linked identity behind a link store that is not answering:
// the token cannot be minted right now, but the person is signed in.
type storeDownOBO struct{ identOBO }

func (storeDownOBO) TokenFor(context.Context, string) (string, error) {
	return "", errors.New("musterlink: read link: connection refused")
}

func (storeDownOBO) Unlink(string) error {
	return errors.New("musterlink: delete link: connection refused")
}

// A stored link is not proof the link works: /login must probe the token and
// re-prompt sign-in when the provider has revoked it, instead of confirming a
// sign-in that fails on the next turn.
func TestHandleCommand_LoginLinkedButDeadTokenRepromptsSignIn(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = deadLinkOBO{}

	require.True(t, a.handleCommand(t.Context(), &command{Name: "login"}, "U1", "C1", "T1"))
	require.Equal(t, int32(1), srv.ephemerals.Load(), "the sign-in prompt reaches the caller only")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Contains(t, srv.ephemeralTexts[0], "*Sign in to Giant Swarm*",
		"a dead link re-prompts instead of confirming a sign-in")
	require.NotContains(t, srv.ephemeralTexts[0], signInForMessageLine, "/login holds no message")
	require.Equal(t, int32(1), srv.posts.Load(), "the thread notice anchors the ephemeral prompt")
}

// /logout confirms ephemerally: sign-in state is caller-only information.
func TestHandleCommand_LogoutConfirmsEphemerally(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = identOBO{}

	require.True(t, a.handleCommand(t.Context(), &command{Name: "logout"}, "U1", "C1", "T1"))
	require.Equal(t, int32(0), srv.posts.Load())
	require.Equal(t, int32(1), srv.ephemerals.Load())
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Equal(t, logoutNotice, srv.ephemeralTexts[0])
}

// A link store that is briefly away is not a dead link: /login must tell the
// person to retry instead of sending a signed-in person through a new sign-in
// (whose result the same store could not take either).
func TestHandleCommand_LoginStoreDownRepliesTransientNotice(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = storeDownOBO{}

	require.True(t, a.handleCommand(t.Context(), &command{Name: "login"}, "U1", "C1", "T1"))
	require.Equal(t, int32(0), srv.posts.Load(), "no sign-in prompt anchor: the person is not asked to sign in")
	require.Equal(t, int32(1), srv.ephemerals.Load())
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Contains(t, srv.ephemeralTexts[0], tokenErrorNotice)
	require.NotContains(t, srv.ephemeralTexts[0], "*Sign in to Giant Swarm*")
}

// usage reads the Session as the person asking: without a working link it
// tells them, and only them, what to do instead of blaming the controller.
func TestHandleCommand_UsageWithoutSignIn(t *testing.T) {
	for name, tc := range map[string]struct {
		obo  OBOTokenSource
		want string
	}{
		"not linked":      {deadLinkOBO{}, usageSignInNotice},
		"link store down": {storeDownOBO{}, tokenErrorNotice},
	} {
		t.Run(name, func(t *testing.T) {
			a, srv := newTestAdapter(t)
			a.OBO = tc.obo

			require.True(t, a.handleCommand(t.Context(), &command{Name: "usage"}, "U1", "C1", "T1"))
			require.Equal(t, int32(0), srv.posts.Load(), "sign-in state is caller-only information")
			srv.mu.Lock()
			defer srv.mu.Unlock()
			require.Equal(t, []string{tc.want}, srv.ephemeralTexts)
		})
	}
}

// refreshFailedOBO is a linked identity whose stored refresh token muster's
// token endpoint will not renew (a 503, say): retrying gives the same answer.
type refreshFailedOBO struct {
	identOBO
	mints atomic.Int32
}

func (o *refreshFailedOBO) TokenFor(context.Context, string) (string, error) {
	o.mints.Add(1)
	return "", fmt.Errorf("%w: %w", musterlink.ErrRefreshFailed, errors.New("oauth2: cannot fetch token: 503 Service Unavailable"))
}

// A token endpoint that will not renew the stored refresh token does not stop
// a new sign-in, which issues a new one: /login must offer it instead of the
// "try again" notice that sends the person back to /login.
func TestHandleCommand_LoginRefreshFailedRepromptsSignIn(t *testing.T) {
	a, srv := newTestAdapter(t)
	obo := &refreshFailedOBO{}
	a.OBO = obo

	require.True(t, a.handleCommand(t.Context(), &command{Name: "login"}, "U1", "C1", "T1"))
	require.Equal(t, int32(1), obo.mints.Load(),
		"one refresh attempt: a second one waits on the failing endpoint and may replay a rotated token")
	require.Equal(t, int32(2), srv.ephemerals.Load(), "the reason and the sign-in prompt reach the caller only")
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Equal(t, loginRefreshFailedNotice, srv.ephemeralTexts[0])
	require.Contains(t, srv.ephemeralTexts[1], "*Sign in to Giant Swarm*")
	for _, text := range srv.ephemeralTexts {
		require.NotContains(t, text, tokenErrorNotice)
	}
}

// A sign-out the store refused is reported as such: confirming it would leave
// the person believing their refresh token is gone while the store keeps it.
func TestHandleCommand_LogoutStoreDownReportsFailure(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = storeDownOBO{}

	require.True(t, a.handleCommand(t.Context(), &command{Name: "logout"}, "U1", "C1", "T1"))
	require.Equal(t, int32(0), srv.posts.Load())
	require.Equal(t, int32(1), srv.ephemerals.Load())
	srv.mu.Lock()
	defer srv.mu.Unlock()
	require.Contains(t, srv.ephemeralTexts[0], logoutFailedNotice)
	require.NotContains(t, srv.ephemeralTexts[0], "Signed out")
}

// A thread paused on input-required has no in-flight turn; /stop must fall
// through to dispatch so the paused task is resolved as a structured reject
// instead of staying armed after the "Stopped." reply.
func TestHandleCommand_Stop_PausedThreadFallsThroughToDispatch(t *testing.T) {
	a, srv := newTestAdapter(t)
	storeTask(t, a, "T001", &interruptedTask{TaskID: "task-1", AgentRef: "worker", ChannelID: "C001", Channel: "C001"})

	cmd := &command{Name: "stop"}
	consumed := a.handleCommand(t.Context(), cmd, "U001", "C001", "T001")
	require.False(t, consumed, "/stop on a paused thread must be dispatched as a deny")
	require.NotNil(t, takeTask(t, a, "C001", "T001"), "the pending task is resolved by dispatch, not the command handler")
	require.Equal(t, int32(0), srv.posts.Load())
}

// While a turn is in flight, /stop cancels it even when a pending task exists.
func TestHandleCommand_Stop_RunningTurnStillCancels(t *testing.T) {
	a, srv := newTestAdapter(t)
	storeTask(t, a, "T001", &interruptedTask{TaskID: "task-1", AgentRef: "worker", ChannelID: "C001", Channel: "C001"})

	cancelled := make(chan struct{})
	a.withThread("C001", "T001", func(st *threadState) {
		st.slot = &turnSlot{turn: &turn{cancel: func() { close(cancelled) }}}
	})

	cmd := &command{Name: "stop"}
	require.True(t, a.handleCommand(t.Context(), cmd, "U001", "C001", "T001"))
	select {
	case <-cancelled:
	default:
		t.Fatal("expected cancel to be called")
	}
	require.Equal(t, int32(1), srv.posts.Load())
}

// The busy notice names the way out of a running turn that a person can type:
// a plain `stop` (isBareStop), since Slack's composer takes a message that
// starts with / as one of its own commands.
func TestBusyNoticeNamesStop(t *testing.T) {
	require.Contains(t, busyNotice, "reply `stop`")
	require.True(t, isBareStop("stop"))
}

// A bare "stop" is the word alone, in any case, with optional trailing
// punctuation; a sentence containing it or the slash form is not.
func TestIsBareStop(t *testing.T) {
	for _, tc := range []struct {
		text string
		want bool
	}{
		{"stop", true},
		{"Stop.", true},
		{"STOP!", true},
		{" stop ", true},
		{"stop?", true},
		{"/stop", false},
		{"stop watching the thread", false},
		{"please stop", false},
		{"stopped", false},
		{"", false},
	} {
		require.Equal(t, tc.want, isBareStop(tc.text), "%q", tc.text)
	}
}

// The commands are read as the word alone, in any case, with trailing
// punctuation: Slack's composer keeps a message that starts with "/" for its
// own commands, so a plain word is what a person can type. A sentence around
// the word is a message for the agent, and "stop" is not in the set: it is a
// command only while a turn runs, which dispatch decides.
func TestParseBareCommand(t *testing.T) {
	for _, tc := range []struct {
		text string
		want string
	}{
		{"login", cmdLogin},
		{" LOGIN ", cmdLogin},
		{"Login.", cmdLogin},
		{"logout", cmdLogout},
		{"Logout!", cmdLogout},
		{"usage", cmdUsage},
		{"Usage?", cmdUsage},
		{"help", cmdHelp},
		{"HELP!", cmdHelp},
		{"agents", cmdAgents},
		{"Agents?", cmdAgents},
		{"agents\n\nSent using Claude", cmdAgents},
		{"agents\n\n_Sent using <https://claude.ai|Claude>_", cmdAgents},
		{"Help.\n*Sent using* Claude", cmdHelp},
		{"agents\nand then list the nodes", ""},
		{"Sent using Claude", ""},
		{"/login", ""},
		{"/help", ""},
		{"/agents", ""},
		{"please login", ""},
		{"how do I login to the cluster?", ""},
		{"logins", ""},
		{"help me with the nodes", ""},
		{"stop", ""},
		{"agent", ""},
		{"", ""},
	} {
		cmd := parseBareCommand(tc.text)
		if tc.want == "" {
			require.Nil(t, cmd, "%q", tc.text)
			continue
		}
		require.NotNil(t, cmd, "%q", tc.text)
		require.Equal(t, tc.want, cmd.Name, "%q", tc.text)
	}
}

// A command sent as a top-level message is its thread's root, and Slack does
// not show a thread-scoped ephemeral in a thread without replies
// (klaus-gateway#156): its private reply goes to the channel. A command sent
// as a reply keeps its reply in the thread.
func TestHandleCommand_RootCommandRepliesInTheChannel(t *testing.T) {
	for _, tc := range []struct {
		name   string
		root   bool
		thread any
	}{
		{"top-level message", true, nil},
		{"reply in a thread", false, "T1"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var body map[string]any
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/chat.postEphemeral" {
					_ = json.NewDecoder(r.Body).Decode(&body)
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
			}))
			t.Cleanup(srv.Close)
			a := &Adapter{APIBase: srv.URL, Secrets: Secrets{BotToken: "t"}, Logger: slog.New(slog.DiscardHandler), OBO: identOBO{}}

			require.True(t, a.handleCommand(t.Context(), &command{Name: "logout", Root: tc.root}, "U1", "C1", "T1"))
			require.Equal(t, logoutNotice, body["text"])
			require.Equal(t, tc.thread, body["thread_ts"])
		})
	}
}
