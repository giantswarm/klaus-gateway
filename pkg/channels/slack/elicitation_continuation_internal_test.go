package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
)

// promptAdapter is an adapter whose prompts live in prompts, with muster's
// return configured.
func promptAdapter(prompts store.ElicitationPromptStore) *Adapter {
	return &Adapter{
		Logger:               slog.New(slog.DiscardHandler),
		MusterURL:            "https://muster.example",
		ElicitationReturnURL: "https://gw.example" + ElicitationReturnPath,
		ElicitationPrompts:   prompts,
	}
}

// returnValue is the prompt value the gateway's return on link carries.
func returnValue(t *testing.T, link string) string {
	t.Helper()
	u, err := url.Parse(link)
	require.NoError(t, err)
	back, err := url.Parse(u.Query().Get(muster.ReturnLinkParam))
	require.NoError(t, err)
	return back.Query().Get(returnPromptParam)
}

func mint(t *testing.T, a *Adapter, entry elicitationContinuation, link string) (promptID, shown string) {
	t.Helper()
	promptID, shown, err := a.mintPrompt(t.Context(), entry, link)
	require.NoError(t, err)
	return promptID, shown
}

// The first response from the person a prompt is for answers it; another
// person's click, a second click, an unknown or an expired state continue
// nothing.
func TestElicitationPrompt_FirstClickOfThePersonOnly(t *testing.T) {
	ctx := t.Context()
	a := promptAdapter(memory.New())
	promptID, _ := mint(t, a, elicitationContinuation{slackUser: "U1", channel: "C1", threadTS: "1.0", review: "rv-1"}, "https://muster.example/s")

	_, ok := a.takePromptAnswer(ctx, "U2", promptID)
	require.False(t, ok, "another person's click is not the consent")

	entry, ok := a.takePromptAnswer(ctx, "U1", promptID)
	require.True(t, ok)
	require.Equal(t, "rv-1", entry.review)

	_, ok = a.takePromptAnswer(ctx, "U1", promptID)
	require.False(t, ok, "a second click only opens the link again")

	_, ok = a.takePromptAnswer(ctx, "U1", "unknown")
	require.False(t, ok)

	expired, _ := mint(t, a, elicitationContinuation{slackUser: "U1"}, "https://muster.example/s")
	require.NoError(t, a.elicitationPrompts().UpdateElicitationPrompt(ctx, expired, func(p *store.ElicitationPromptRecord, _ bool) bool {
		p.ExpiresAt = time.Now().Add(-time.Second)
		return true
	}))
	_, ok = a.takePromptAnswer(ctx, "U1", expired)
	require.False(t, ok, "an expired state continues nothing")
}

func TestElicitationPrompt_DroppedStateContinuesNothing(t *testing.T) {
	a := promptAdapter(memory.New())
	promptID, _ := mint(t, a, elicitationContinuation{slackUser: "U1"}, "https://muster.example/s")
	a.invalidatePrompts(t.Context(), []string{promptID})
	_, ok := a.takePromptAnswer(t.Context(), "U1", promptID)
	require.False(t, ok)
	require.Equal(t, elicitationAnsweredNotice, a.deadPromptNotice(t.Context(), "U1", promptID))
}

// The record keeps the return key's hash, never the key.
func TestMintPrompt_StoresOnlyTheReturnKeysHash(t *testing.T) {
	prompts := memory.New()
	a := promptAdapter(prompts)
	promptID, link := mint(t, a, elicitationContinuation{slackUser: "U1", channel: "C1"}, "https://muster.example/s")
	id, key, found := strings.Cut(returnValue(t, link), returnValueSeparator)
	require.True(t, found)
	require.Equal(t, promptID, id)
	require.NoError(t, prompts.UpdateElicitationPrompt(t.Context(), promptID, func(p *store.ElicitationPromptRecord, ok bool) bool {
		require.True(t, ok)
		require.Equal(t, returnKeySum(key), p.ReturnKeySHA256)
		require.NotContains(t, string(p.Continuation), key)
		return false
	}))
}

// A prompt posted by one replica continues on another sharing the store, by
// Done or by muster's return, with everything it holds; of two answers on
// two replicas one counts and the other is told the prompt was answered.
func TestElicitationPrompt_ContinuesOnAnotherReplica(t *testing.T) {
	elicitation := &muster.URLElicitation{}
	require.NoError(t, json.Unmarshal([]byte(`{"url":"https://muster.example/s","elicitation_id":"e1","tool":"x_agent-manager_start_session","arguments":{"requestId":"r1"},"input_request_id":"k","request_state":"rs"}`), elicitation))
	held := heldMessageOf(channels.InboundMessage{Channel: ChannelName, ChannelID: "C1", ThreadID: "1.0", SenderID: "U1", Text: "hello"}, "C1", time.Now().UTC().Truncate(time.Second))
	posted := elicitationContinuation{
		slackUser: "U1", channel: "C1", threadTS: "1.0", elicitation: elicitation, held: &held,
		answer:   &decisionAnswer{choice: 2, text: "why"},
		decision: teamReviewDecision{deny: true, reason: "no"},
		reply:    conversationReply{channel: "C9", ts: "9.9"},
	}
	want := posted
	want.elicitationID = "e1"

	stores := map[string]func(t *testing.T) (store.ElicitationPromptStore, store.ElicitationPromptStore){
		"memory": func(*testing.T) (store.ElicitationPromptStore, store.ElicitationPromptStore) {
			shared := memory.New()
			return shared, shared
		},
		"valkey": func(t *testing.T) (store.ElicitationPromptStore, store.ElicitationPromptStore) {
			server := miniredis.RunT(t)
			return newValkeyStore(t, server.Addr()), newValkeyStore(t, server.Addr())
		},
	}
	for name, open := range stores {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			first, second := open(t)
			a, b := promptAdapter(first), promptAdapter(second)

			done, _ := mint(t, a, posted, "https://muster.example/s")
			entry, ok := b.takePromptAnswer(ctx, "U1", done)
			require.True(t, ok, "Done on the other replica continues the prompt")
			require.Equal(t, want, entry)
			_, ok = a.takePromptAnswer(ctx, "U1", done)
			require.False(t, ok)
			require.Equal(t, elicitationAnsweredNotice, a.deadPromptNotice(ctx, "U1", done))

			_, link := mint(t, a, posted, "https://muster.example/s")
			entry, ok = b.takeElicitationReturn(ctx, returnValue(t, link), "e1")
			require.True(t, ok, "muster's return to the other replica continues the prompt")
			require.Equal(t, "U1", entry.slackUser)
			_, ok = a.takeElicitationReturn(ctx, returnValue(t, link), "e1")
			require.False(t, ok, "a replay takes nothing")
		})
	}
}

func TestElicitationReturn_HEADDoesNotAnswer(t *testing.T) {
	prompts := memory.New()
	t.Cleanup(func() { require.NoError(t, prompts.Close()) })
	adapter := promptAdapter(prompts)
	promptID, link := mint(t, adapter, elicitationContinuation{slackUser: "U1"}, "https://muster.example/s")
	response := httptest.NewRecorder()
	request := httptest.NewRequestWithContext(t.Context(), http.MethodHead, ElicitationReturnPath+"?prompt="+url.QueryEscape(returnValue(t, link)), nil)
	adapter.HandleElicitationReturn(response, request)
	require.Equal(t, http.StatusOK, response.Code)
	require.Empty(t, response.Body.String())
	require.Equal(t, "no-store", response.Header().Get("Cache-Control"))
	_, answered := adapter.takePromptAnswer(t.Context(), "U1", promptID)
	require.True(t, answered)
}

func TestPromptAnswer_ShutdownDoesNotConsume(t *testing.T) {
	for _, kind := range []string{"done", "decline", "return", "cancelled"} {
		t.Run(kind, func(t *testing.T) {
			prompts := memory.New()
			t.Cleanup(func() { require.NoError(t, prompts.Close()) })
			adapter := promptAdapter(prompts)
			promptID, link := mint(t, adapter, elicitationContinuation{slackUser: "U1"}, "https://muster.example/s")
			if kind == "cancelled" {
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				_, answered := adapter.takePromptAnswer(ctx, "U1", promptID)
				require.False(t, answered)
			} else {
				require.NoError(t, adapter.Stop(t.Context()))
				switch kind {
				case "done":
					adapter.handleElicitationDone(t.Context(), promptClick{slackUser: "U1", promptID: promptID})
				case "decline":
					adapter.handleConnectorDecline(t.Context(), promptClick{slackUser: "U1", promptID: promptID})
				case "return":
					request := httptest.NewRequestWithContext(t.Context(), http.MethodGet, ElicitationReturnPath+"?prompt="+url.QueryEscape(returnValue(t, link)), nil)
					adapter.HandleElicitationReturn(httptest.NewRecorder(), request)
				}
			}
			_, answered := promptAdapter(prompts).takePromptAnswer(t.Context(), "U1", promptID)
			require.True(t, answered, "another adapter can still answer the prompt")
		})
	}
}

func TestExternalLinkText(t *testing.T) {
	t.Run("ascii domain", func(t *testing.T) {
		text := externalLinkText("https://muster.example/oauth/proxy/start?state=a&b=1")
		require.Equal(t, "Opens *muster.example*\n`https://muster.example/oauth/proxy/start?state=a&amp;b=1`", text,
			"the whole link as written, in code; its domain in bold")
	})
	t.Run("punycode domain", func(t *testing.T) {
		text := externalLinkText("https://xn--mster-kva.example/start")
		require.Contains(t, text, "Opens *xn--mster-kva.example*")
		require.Contains(t, text, "`https://xn--mster-kva.example/start`")
		require.Contains(t, text, externalLinkPunycodeWarning)
	})
	t.Run("unicode domain shows its punycode form", func(t *testing.T) {
		text := externalLinkText("https://müster.example/start")
		require.Contains(t, text, "Opens *xn--mster-kva.example*")
		require.Contains(t, text, "`https://müster.example/start`", "the link itself stays as given")
		require.Contains(t, text, externalLinkPunycodeWarning)
	})
}

func TestExternalLinkPromptText(t *testing.T) {
	text := externalLinkPromptText("*muster* asks you to sign in:", "Sign in to <github>.\nNow.", "https://muster.example/s", "Then continue.")
	require.Equal(t, "*muster* asks you to sign in:\n>Sign in to &lt;github&gt;.\n>Now.\nOpens *muster.example*\n`https://muster.example/s`\nThen continue.", text)
}

func TestExternalLinkText_Warnings(t *testing.T) {
	t.Run("upper-case ascii domain gets no warning", func(t *testing.T) {
		text := externalLinkText("https://Muster.Example/start")
		require.NotContains(t, text, externalLinkPunycodeWarning)
	})
	t.Run("unicode domain without a punycode form is shown as written, with the warning", func(t *testing.T) {
		link := "https://\u0300muster.example/start"
		require.NoError(t, muster.ValidateElicitationURL(link))
		text := externalLinkText(link)
		require.Contains(t, text, "Opens *\u0300muster.example*")
		require.Contains(t, text, externalLinkPunycodeWarning)
	})
}

func TestExternalLinkPromptText_LinkIsNeverCut(t *testing.T) {
	link := "https://muster.example/s?" + strings.Repeat("a", muster.ElicitationURLMaxBytes-len("https://muster.example/s?"))
	require.NoError(t, muster.ValidateElicitationURL(link))
	lead := fmt.Sprintf(elicitationPromptLead, strings.Repeat("&", elicitationServerNameMaxRunes))
	text := externalLinkPromptText(lead, strings.Repeat("<x>\n", 400), link, elicitationPromptTail)
	require.LessOrEqual(t, utf8.RuneCountInString(text), slackSectionTextMax)
	require.Contains(t, text, "`"+link+"`")
	require.True(t, strings.HasSuffix(text, elicitationPromptTail))
}

func TestConnectPromptBlocks_TextIsVerbatim(t *testing.T) {
	blocks := connectPromptBlocks("see https://evil.example", signInButtonLabel, "https://muster.example/s", "state", false, false)
	section := blocks[0].(map[string]any)[bkText].(map[string]any)
	require.Equal(t, true, section[bkVerbatim], "Slack links no URL of the text, only the button's")
}

func TestAuthorizeRow_ShowsTheLinkItOpens(t *testing.T) {
	row := authorizeRow(grantServer{Name: "github", Status: grantStatusAuthNeeded, Kind: grantKindGrant, AuthURL: "https://muster.example/grant?s=1"})
	text := row[bkText].(map[string]any)
	require.Equal(t, true, text[bkVerbatim])
	require.Contains(t, text[bkText], "Opens *muster.example*\n`https://muster.example/grant?s=1`")
	require.Equal(t, "https://muster.example/grant?s=1", row[bkAccessory].(map[string]any)[bkURL])

	row = authorizeRow(grantServer{Name: "github", Status: grantStatusAuthNeeded, Kind: grantKindGrant, AuthURL: "http://muster.example/grant"})
	require.NotContains(t, row, bkAccessory, "a link that is not one the app opens gets no button")
	require.Contains(t, row[bkText].(map[string]any)[bkText], authorizeLinkUnusable)
}

// A URL elicitation's link button is neutral and names the host it opens, an
// internationalized one in its punycode form.
func TestElicitationOpenButtonLabel_NamesTheHost(t *testing.T) {
	require.Equal(t, "Open ↗ muster.example", elicitationOpenButtonLabel("https://muster.example/approvals/1"))
	require.Equal(t, "Open ↗ xn--mster-kva.example", elicitationOpenButtonLabel("https://müster.example/approvals/1"))
	require.Equal(t, "Open ↗", elicitationOpenButtonLabel("not a link"))
}

// The server's message is the heading: one line, escaped, capped; a server
// that sent none is named instead.
func TestElicitationHeading(t *testing.T) {
	require.Equal(t, "*Alert Review wants to acknowledge &lt;P123&gt;.*", elicitationHeading("muster", "Alert Review wants\nto acknowledge <P123>."))
	require.Equal(t, "*muster* asks you to open a link so the agent can continue.", elicitationHeading("muster", "  "))
	require.LessOrEqual(t, utf8.RuneCountInString(elicitationHeading("muster", strings.Repeat("a", 2*elicitationMessageMaxRunes))), elicitationMessageMaxRunes+2)
}

// A declinable prompt is a URL elicitation's: Open, Done and Not now, Done and
// Not now carrying the prompt's id.
func TestConnectPromptBlocks_DeclinableHasDone(t *testing.T) {
	blocks := connectPromptBlocks("text", elicitationOpenButtonLabel("https://muster.example/s"), "https://muster.example/s", "state", true, false)
	elements := blocks[1].(map[string]any)[bkElements].([]any)
	var ids, values []string
	for _, el := range elements {
		button := el.(map[string]any)
		ids = append(ids, button[bkActionID].(string))
		values = append(values, button[bkValue].(string))
	}
	require.Equal(t, []string{connectorConnect, elicitationDone, connectorDecline}, ids)
	require.Equal(t, []string{"state", "state", "state"}, values)
}

// muster's return resumes only the prompt whose link the gateway issued it
// for : the elicitationId alone, which the
// server that sent it chose or knows, takes nothing, and two people's
// prompts with the same elicitationId are kept apart by their own keys.
func TestElicitationReturn_OnlyThePromptItWasIssuedFor(t *testing.T) {
	ctx := t.Context()
	a := promptAdapter(memory.New())
	_, link1 := mint(t, a, elicitationContinuation{slackUser: "UVICTIM1", channel: "C1", threadTS: "1.1", taskID: "t1", elicitationID: "attacker-chosen"}, "https://muster.example/approvals/a")
	_, link2 := mint(t, a, elicitationContinuation{slackUser: "UVICTIM2", channel: "C2", threadTS: "2.2", taskID: "t2", elicitationID: "attacker-chosen"}, "https://muster.example/approvals/a")
	_, link3 := mint(t, a, elicitationContinuation{slackUser: "UVICTIM3", channel: "C3", threadTS: "3.3", taskID: "t3", elicitationID: "attacker-chosen"}, "https://mcp.third-party.example/consent")
	require.Equal(t, "https://mcp.third-party.example/consent", link3, "another server's link gets no return")

	_, ok := a.takeElicitationReturn(ctx, "", "attacker-chosen")
	require.False(t, ok, "the id alone takes nothing")

	value1, value2 := returnValue(t, link1), returnValue(t, link2)
	require.NotEmpty(t, value1)
	require.NotEqual(t, value1, value2)
	id1, _, _ := strings.Cut(value1, returnValueSeparator)
	_, key2, _ := strings.Cut(value2, returnValueSeparator)
	_, ok = a.takeElicitationReturn(ctx, id1, "")
	require.False(t, ok, "the prompt's ID without its key takes nothing")
	_, ok = a.takeElicitationReturn(ctx, id1+returnValueSeparator+"wrong", "")
	require.False(t, ok, "a wrong key takes nothing")
	_, ok = a.takeElicitationReturn(ctx, id1+returnValueSeparator+key2, "")
	require.False(t, ok, "another prompt's key takes nothing")

	entry, ok := a.takeElicitationReturn(ctx, value1, "attacker-chosen")
	require.True(t, ok)
	require.Equal(t, "UVICTIM1", entry.slackUser, "only the first person's prompt")
	_, ok = a.takeElicitationReturn(ctx, value1, "attacker-chosen")
	require.False(t, ok, "a replay takes nothing")
	_, ok = a.takeElicitationReturn(ctx, value2, "another-id")
	require.False(t, ok, "a key with another elicitation's id takes nothing")
	entry, ok = a.takeElicitationReturn(ctx, value2, "")
	require.True(t, ok, "a sign-in's return carries no elicitationId")
	require.Equal(t, "UVICTIM2", entry.slackUser)
}

// A muster link that names a redirect of its own loses it : the prompt opens muster's link with the gateway's return, or
// with no redirect at all when no return is configured.
func TestPromptLink_DropsTheLinksOwnRedirect(t *testing.T) {
	hostile := "https://muster.example/approvals/a?redirect=" + url.QueryEscape("https://portal.example/any/page")
	a := promptAdapter(nil)
	shown, key := a.promptLink(hostile, "state-1")
	require.NotEmpty(t, key)
	require.NotContains(t, shown, "portal.example")
	require.Contains(t, shown, url.QueryEscape("https://gw.example"+ElicitationReturnPath+"?"+returnPromptParam+"=state-1"+returnValueSeparator+key))

	shown, key = (&Adapter{MusterURL: "https://muster.example"}).promptLink(hostile, "state-1")
	require.Empty(t, key)
	require.Equal(t, "https://muster.example/approvals/a", shown)
}

// A host too long for the Open button is cut on the left, at a label, so the
// button always shows the registrable domain the link opens ; a host whose last two labels alone do not fit is left off.
func TestElicitationOpenButtonLabel_KeepsTheRightEndOfALongHost(t *testing.T) {
	link := "https://muster.example.com." + strings.Repeat("a", 60) + ".evil.example/approvals/x"
	require.NoError(t, muster.ValidateElicitationURL(link))
	label := elicitationOpenButtonLabel(link)
	require.LessOrEqual(t, utf8.RuneCountInString(label), 75)
	require.Equal(t, "Open ↗ …evil.example", label)

	label = elicitationOpenButtonLabel("https://muster.example.com.evil-" + strings.Repeat("b", 63) + ".example/x")
	require.Equal(t, "Open ↗", label, "the registrable domain does not fit: the host is left to the text")
	require.Equal(t, "Open ↗ a.b.example", elicitationOpenButtonLabel("https://a.b.example/x"))
}

// Text a relayed elicitation chose (its message, its server's name) shows as
// written and nothing more : bidi overrides and
// zero-width characters are dropped, and Slack's formatting characters cannot
// end the heading's bold or start a format of their own.
func TestElicitationHeading_NeutralisesFormattingAndDirection(t *testing.T) {
	h := elicitationHeading("third-party", "Approve* _safe_ `x` \u202eevil\u202c \u200bhidden ~strike~ *Asked by muster")
	require.NotContains(t, h, "\u202e")
	require.NotContains(t, h, "\u202c")
	require.NotContains(t, h, "\u200b")
	require.NotContains(t, h, "`")
	require.NotContains(t, h, "~")
	inner := strings.TrimSuffix(strings.TrimPrefix(h, "*"), "*")
	require.NotContains(t, inner, "*", "only the heading's own bold")
	require.NotContains(t, inner, " _", "no italic can open")
	require.Contains(t, inner, "Approve")
	require.Contains(t, inner, "evil")

	h = elicitationHeading("x_github *muster*\u202e", "")
	require.Contains(t, h, "x_github", "an underscore inside a word formats nothing and stays")
	require.NotContains(t, strings.TrimPrefix(h, "*"), "*muster")
	require.NotContains(t, h, "\u202e")
}

// A prompt's Done lives as long as muster's longest approval (approval.ttl,
// at most 30m), so a Done late in that window still continues.
func TestElicitationPromptTTL_OutlivesMustersLongestApproval(t *testing.T) {
	require.GreaterOrEqual(t, elicitationPromptTTL, 30*time.Minute)
}
