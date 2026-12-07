package muster_test

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mark3labs/mcp-go/mcp"
	"github.com/mark3labs/mcp-go/server"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/muster/mustertest"
)

// personToken is the person's dex id_token the tests call as.
const personToken = "id-token-alice"

func TestCallTool_RunsAsThePersonThroughCallTool(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_repo_approve_change": func(map[string]any) mustertest.Answer { return mustertest.Answer{Text: "review submitted"} },
	})
	defer fake.Close()

	res, err := muster.NewClient(fake.URL+"/").CallTool(t.Context(), personToken, "x_repo_approve_change", map[string]any{"pr": 7})
	require.NoError(t, err)
	require.Equal(t, muster.Result{Text: "review submitted", Dispatched: true}, res)
	calls := fake.Calls()
	require.Len(t, calls, 1)
	require.Equal(t, "Bearer "+personToken, calls[0].Bearer, "muster sees the person")
	require.Equal(t, "x_repo_approve_change", calls[0].Tool, "the tool is reached through call_tool")
	require.Equal(t, map[string]any{"pr": float64(7)}, calls[0].Args)
}

func TestCallTool_ToolRefusalIsAResultNotAnError(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_repo_approve_change": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: "alice is not a member of team-bumblebee", IsError: true}
		},
	})
	defer fake.Close()

	res, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_repo_approve_change", nil)
	require.NoError(t, err)
	require.Equal(t, muster.Result{Text: "alice is not a member of team-bumblebee", IsError: true, Dispatched: true}, res)
}

func TestCallTool_StructuredContentOfTheTool(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_ws_list_workspaces": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: "2 workspaces", Structured: map[string]any{"workspaces": []any{map[string]any{"name": "a"}}}}
		},
	})
	defer fake.Close()

	res, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_ws_list_workspaces", nil)
	require.NoError(t, err)
	require.Equal(t, "2 workspaces", res.Text)
	require.JSONEq(t, `{"workspaces":[{"name":"a"}]}`, string(res.Structured))
	require.True(t, res.Dispatched)
}

// muster's own refusal (an unknown tool, one outside the caller's toolset)
// is call_tool's plain-text error result, no inner envelope: still a result.
func TestCallTool_MetaToolRefusalIsAResultNotAnError(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()

	res, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_repo_approve_change", nil)
	require.NoError(t, err)
	require.Equal(t, muster.Result{Text: "Tool execution failed: tool not found: x_repo_approve_change", IsError: true}, res)
}

func TestCallTool_PreservesStructuredMusterRefusal(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_repo_approve_change": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: "The caller's token was refused.", IsError: true, Undispatched: true, Structured: map[string]any{"status": "unauthenticated"}}
		},
	})
	t.Cleanup(fake.Close)
	result, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_repo_approve_change", nil)
	require.NoError(t, err)
	require.True(t, result.IsError)
	require.False(t, result.Dispatched)
	require.JSONEq(t, `{"status":"unauthenticated"}`, string(result.Structured))
	require.Equal(t, "The caller's token was refused.", result.Text)
}

func TestCallTool_RefusedTokenIsAnHTTPError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":"invalid_token"}`, http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := muster.NewClient(srv.URL).CallTool(t.Context(), "stale", "x_repo_approve_change", nil)
	var httpErr *muster.HTTPError
	require.ErrorAs(t, err, &httpErr)
	require.Equal(t, http.StatusUnauthorized, httpErr.Status)
}

// An answer longer than the client reads fails the call instead of being
// buffered whole.
func TestCallTool_OversizedAnswerFails(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_repo_list": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{Text: strings.Repeat("a", 2<<20)}
		},
	})
	defer fake.Close()

	_, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_repo_list", nil)
	require.Error(t, err)
}

func TestCallTool_NoBearerNoCall(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()

	_, err := muster.NewClient(fake.URL).CallTool(t.Context(), "", "x", nil)
	require.Error(t, err)
	require.Empty(t, fake.Calls())
}

// The client declares URL elicitation, so a call that needs a sign-in is
// answered with the link to open, not run; Accept retries it with the
// person's accept, echoing muster's request state.
func TestCallTool_URLElicitationThenAccept(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()
	fake.CallTools = map[string]func(mustertest.Call) mustertest.Answer{
		"x_agent-manager_start_session": func(call mustertest.Call) mustertest.Answer {
			if !call.Accepted {
				return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in to github to continue.", URL: "https://muster.example/oauth/proxy/start?s=1"}}
			}
			return mustertest.Answer{Text: `{"session":{"id":"s1"}}`}
		},
	}
	client := muster.NewClient(fake.URL)

	res, err := client.CallTool(t.Context(), personToken, "x_agent-manager_start_session", map[string]any{"requestId": "r1"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)
	require.Equal(t, "Sign in to github to continue.", res.URLElicitation.Message)
	require.Equal(t, "https://muster.example/oauth/proxy/start?s=1", res.URLElicitation.URL)
	require.False(t, res.Dispatched)

	res, err = client.Accept(t.Context(), personToken, res.URLElicitation)
	require.NoError(t, err)
	require.Nil(t, res.URLElicitation)
	require.Equal(t, muster.Result{Text: `{"session":{"id":"s1"}}`, Dispatched: true}, res)

	calls := fake.Calls()
	require.Len(t, calls, 2)
	require.False(t, calls[0].Accepted)
	require.True(t, calls[1].Accepted, "the retry carries the person's accept")
	require.Equal(t, "Bearer "+personToken, calls[1].Bearer)
	require.Equal(t, "x_agent-manager_start_session", calls[1].Tool, "the same call again")
	require.Equal(t, map[string]any{"requestId": "r1"}, calls[1].Args)
}

func TestCallTool_UnusableURLElicitationLinkIsAnError(t *testing.T) {
	for name, link := range map[string]string{
		"plain http": "http://muster.example/start",
		"userinfo":   "https://alice@muster.example/start",
		"relative":   "/oauth/proxy/start",
		"javascript": "javascript:alert(1)",
	} {
		t.Run(name, func(t *testing.T) {
			fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
				"x_tool": func(map[string]any) mustertest.Answer {
					return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in.", URL: link}}
				},
			})
			defer fake.Close()

			_, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_tool", nil)
			require.ErrorIs(t, err, muster.ErrUnusableURLElicitation)
		})
	}
}

func TestValidateElicitationURL(t *testing.T) {
	for link, ok := range map[string]bool{
		"https://muster.example/start?s=1":    true,
		"http://127.0.0.1:8080/start":         true,
		"http://localhost/start":              true,
		"http://muster.example/start":         false,
		"https://a:b@muster.example/":         false,
		"https:///nohost":                     false,
		"ftp://muster.example/":               false,
		"https://muster.example/a b":          false,
		"https://muster.example/`x`":          false,
		"https://muster.example/\nx":          false,
		"https://muster.example/\u202eetadpu": false,
		"https://muster.example/a\u200bb":     false,
		"https://muster.example/a\u00a0b":     false,
		"https://muster.example/<x>":          false,
		"https://muster.example/\xff":         false,
		"https://müster.example/start":        true,
		"https://muster.example/" + strings.Repeat("a", muster.ElicitationURLMaxBytes-len("https://muster.example/")):   true,
		"https://muster.example/" + strings.Repeat("a", muster.ElicitationURLMaxBytes-len("https://muster.example/")+1): false,
	} {
		err := muster.ValidateElicitationURL(link)
		if ok {
			require.NoError(t, err, link)
		} else {
			require.ErrorIs(t, err, muster.ErrUnusableURLElicitation, link)
		}
	}
}

func TestAccept_NoURLElicitation(t *testing.T) {
	_, err := muster.NewClient("http://unused").Accept(t.Context(), personToken, nil)
	require.Error(t, err)
}

func TestDecline_AnswersTheURLElicitationAndRunsNothing(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()
	fake.CallTools = map[string]func(mustertest.Call) mustertest.Answer{
		"x_tool": func(mustertest.Call) mustertest.Answer {
			return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in.", URL: "https://muster.example/s"}}
		},
	}
	client := muster.NewClient(fake.URL)
	res, err := client.CallTool(t.Context(), personToken, "x_tool", map[string]any{"a": "b"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)

	require.NoError(t, client.Decline(t.Context(), personToken, res.URLElicitation))
	calls := fake.Calls()
	require.Len(t, calls, 2)
	require.True(t, calls[1].Declined, "the retry carries the person's decline")
	require.Equal(t, map[string]any{"a": "b"}, calls[1].Args)

	require.Error(t, client.Decline(t.Context(), personToken, nil))
}

// A muster slower to answer server/discover than mcp-go's legacy-detection
// probe is still spoken to on 2026-07-28, so its sign-in arrives as a URL
// elicitation rather than as an error of the older protocol.
func TestCallTool_SlowDiscoverStillGetsTheURLElicitation(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_agent-manager_start_session": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in.", URL: "https://muster.example/oauth/proxy/start?s=1"}}
		},
	})
	defer fake.Close()
	target, err := url.Parse(fake.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	slow := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		if bytes.Contains(body, []byte(`"server/discover"`)) {
			time.Sleep(6 * time.Second)
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	defer slow.Close()

	res, err := muster.NewClient(slow.URL).CallTool(t.Context(), personToken, "x_agent-manager_start_session", nil)
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)
}

// approvalElicitation is the URL elicitation muster answers a call that asks
// with (tool approval): its message says what is asked in plain words,
// its URL is muster's approval page and its elicitationId is muster's random id.
const (
	approvalMessage       = "Alert Review wants to acknowledge an incident in PagerDuty."
	approvalURL           = "https://muster.example/approvals/0f3a9c"
	approvalElicitationID = "el-7d1e"
)

// The URL elicitation of an approval reaches the caller as any other: its
// message, its URL and its elicitationId, which keys the generic return.
func TestCallTool_ApprovalElicitationCarriesItsID(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_pagerduty_acknowledge_incident": func(map[string]any) mustertest.Answer {
			return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: approvalMessage, URL: approvalURL, ElicitationID: approvalElicitationID}}
		},
	})
	defer fake.Close()

	res, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_pagerduty_acknowledge_incident", map[string]any{"incident": "P123"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)
	require.Equal(t, approvalMessage, res.URLElicitation.Message)
	require.Equal(t, approvalURL, res.URLElicitation.URL)
	require.Equal(t, approvalElicitationID, res.URLElicitation.ElicitationID)
}

// urlElicitationRequired is muster's answer to a 2025-11-25 client as the
// MCP specification words it: JSON-RPC error -32042 carrying the URL mode
// elicitations the client has to start.
func urlElicitationRequired(id json.RawMessage, elicitations string) []byte {
	return []byte(`{"jsonrpc":"2.0","id":` + string(id) + `,"error":{"code":-32042,"message":"URL elicitation required: 1 elicitation(s) needed","data":{"elicitations":` + elicitations + `}}}`)
}

// contractElicitation is the one elicitation of muster's -32042 answer as the
// approval contract (section 1) writes it.
const contractElicitation = `{"mode":"url","elicitationId":"` + approvalElicitationID + `","url":"` + approvalURL + `","message":"` + approvalMessage + `"}`

// legacyAsking stands in front of fake and answers the first tools/call with
// -32042, as muster answers a session on the 2025-11-25 protocol; every other
// request goes through.
func legacyAsking(t *testing.T, fake *mustertest.Server) *httptest.Server {
	t.Helper()
	return legacyAskingWith(t, fake, "["+contractElicitation+"]")
}

// legacyAskingWith is legacyAsking answering with elicitations, a JSON array.
func legacyAskingWith(t *testing.T, fake *mustertest.Server, elicitations string) *httptest.Server {
	t.Helper()
	target, err := url.Parse(fake.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(target)
	var asked bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		require.NoError(t, err)
		var req struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		_ = json.Unmarshal(body, &req)
		if req.Method == "tools/call" && !asked {
			asked = true
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write(urlElicitationRequired(req.ID, elicitations))
			return
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		proxy.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	return srv
}

// A -32042 answer is read as the URL elicitation it carries. Accept retries
// the same call as it is: on that protocol the retry carries no answer, and
// muster matches it server-side.
func TestCallTool_URLElicitationRequiredErrorThenAccept(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_pagerduty_acknowledge_incident": func(map[string]any) mustertest.Answer { return mustertest.Answer{Text: "acknowledged"} },
	})
	defer fake.Close()
	client := muster.NewClient(legacyAsking(t, fake).URL)

	res, err := client.CallTool(t.Context(), personToken, "x_pagerduty_acknowledge_incident", map[string]any{"incident": "P123"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)
	require.Equal(t, approvalMessage, res.URLElicitation.Message)
	require.Equal(t, approvalURL, res.URLElicitation.URL)
	require.Equal(t, approvalElicitationID, res.URLElicitation.ElicitationID)
	require.Empty(t, fake.Calls(), "the call did not run")

	res, err = client.Accept(t.Context(), personToken, res.URLElicitation)
	require.NoError(t, err)
	require.Equal(t, muster.Result{Text: "acknowledged", Dispatched: true}, res)
	calls := fake.Calls()
	require.Len(t, calls, 1)
	require.False(t, calls[0].Accepted, "a 2025-11-25 retry carries no elicitation answer")
	require.Equal(t, map[string]any{"incident": "P123"}, calls[0].Args)
}

// A -32042 answer the gateway cannot show as one prompt is refused as an
// unusable URL elicitation, and the call did not run: no elicitation, several, or one
// that is not URL mode.
func TestCallTool_URLElicitationRequiredErrorUnusable(t *testing.T) {
	formElicitation := `{"mode":"form","elicitationId":"f1","message":"Pick one","requestedSchema":{"type":"object","properties":{}}}`
	for name, elicitations := range map[string]string{
		"no elicitation":   `[]`,
		"two elicitations": "[" + contractElicitation + "," + contractElicitation + "]",
		"not URL mode":     "[" + formElicitation + "]",
		"URL not showable": `[{"mode":"url","elicitationId":"e","url":"http://muster.example/approvals/1","message":"m"}]`,
	} {
		t.Run(name, func(t *testing.T) {
			fake := mustertest.New(nil)
			defer fake.Close()
			res, err := muster.NewClient(legacyAskingWith(t, fake, elicitations).URL).CallTool(t.Context(), personToken, "x_tool", nil)
			require.ErrorIs(t, err, muster.ErrUnusableURLElicitation)
			require.Nil(t, res.URLElicitation)
			require.Empty(t, fake.Calls(), "the call did not run")
		})
	}
}

// Declining a -32042 elicitation sends nothing: there is no answer to carry,
// and the call was never run.
func TestDecline_URLElicitationRequiredErrorSendsNothing(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()
	client := muster.NewClient(legacyAsking(t, fake).URL)
	res, err := client.CallTool(t.Context(), personToken, "x_tool", nil)
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)

	require.NoError(t, client.Decline(t.Context(), personToken, res.URLElicitation))
	require.Empty(t, fake.Calls())
}

// The generic return: a link on muster's origin gets redirect, the gateway's
// return URL, so muster sends the browser back there. A redirect the link
// already names is never kept. Any other link is left as muster gave it.
func TestReturnLink(t *testing.T) {
	const returnURL = "https://gateway.example/auth/slack/return?prompt=k1"
	const withReturn = "?redirect=https%3A%2F%2Fgateway.example%2Fauth%2Fslack%2Freturn%3Fprompt%3Dk1"
	for name, tc := range map[string]struct {
		link, musterURL, want string
	}{
		"muster's origin":                  {approvalURL, "https://muster.example/", approvalURL + withReturn},
		"keeps the query":                  {"https://muster.example/oauth/proxy/start?state=abc", "https://muster.example", "https://muster.example/oauth/proxy/start" + withReturn + "&state=abc"},
		"another origin":                   {"https://github.com/login/oauth?x=1", "https://muster.example", "https://github.com/login/oauth?x=1"},
		"another port":                     {"https://muster.example:8443/approvals/1", "https://muster.example", "https://muster.example:8443/approvals/1"},
		"a longer host":                    {"https://muster.example.evil.example/approvals/1", "https://muster.example", "https://muster.example.evil.example/approvals/1"},
		"plain http":                       {"http://muster.example/approvals/1", "https://muster.example", "http://muster.example/approvals/1"},
		"redirect already set is replaced": {approvalURL + "?redirect=https://portal.example/any/page", "https://muster.example", approvalURL + withReturn},
		"default port on the link":         {"https://muster.example:443/approvals/1", "https://muster.example", "https://muster.example:443/approvals/1" + withReturn},
		"default port on muster URL":       {approvalURL, "https://muster.example:443", approvalURL + withReturn},
		"no muster configured":             {approvalURL, "", approvalURL},
		"unparseable muster URL":           {approvalURL, "://", approvalURL},
	} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.want, muster.ReturnLink(tc.link, tc.musterURL, returnURL))
		})
	}
	require.Equal(t, approvalURL, muster.ReturnLink(approvalURL, "https://muster.example", ""), "no return URL configured")
	require.Equal(t, approvalURL+"?x=1", muster.ReturnLink(approvalURL+"?redirect=https://portal.example/any&x=1", "https://muster.example", ""),
		"a redirect the link brought is dropped even without a return of the caller's own")
}

// The retry after Done carries the identity muster binds a pending approval
// to (the person and the calling client, here the same
// person's token from the same client, not the MCP session): every call is
// its own connection, and the retry over a new one carries the asking call's
// bearer (code review M1-KG-N-01). The fake is
// muster on protocol 2025-11-25, the one it negotiates in its first tool
// approval release, where every connection is a new MCP session.
func TestAccept_RetryCarriesTheAskingCallsClientIdentity(t *testing.T) {
	var mu sync.Mutex
	approved := false
	fake := mustertest.New(nil)
	fake.Legacy = true
	defer fake.Close()
	fake.CallTools = map[string]func(mustertest.Call) mustertest.Answer{"x_tool": func(c mustertest.Call) mustertest.Answer {
		mu.Lock()
		defer mu.Unlock()
		if approved && c.Bearer == "Bearer "+personToken {
			return mustertest.Answer{Text: "ran"}
		}
		return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: approvalMessage, URL: approvalURL, ElicitationID: approvalElicitationID}}
	}}
	client := muster.NewClient(fake.URL)

	res, err := client.CallTool(t.Context(), personToken, "x_tool", map[string]any{"a": 1})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)
	mu.Lock()
	approved = true
	mu.Unlock()
	res, err = client.Accept(t.Context(), personToken, res.URLElicitation)
	require.NoError(t, err)
	require.Equal(t, "ran", res.Text)

	calls := fake.Calls()
	require.Len(t, calls, 2)
	require.Equal(t, calls[0].Bearer, calls[1].Bearer, "the same person's token")
	require.Equal(t, calls[0].Args, calls[1].Args, "the same call")
	require.NotEqual(t, calls[0].SessionID, calls[1].SessionID, "over a new MCP session, which muster #81 no longer binds to")
}

func TestCallTool_FallsBackToTheInitializeHandshake(t *testing.T) {
	for _, versions := range [][]string{
		{mcp.ProtocolVersion20251125},
		{mcp.ProtocolVersion20251125, mcp.ProtocolVersion20250618},
	} {
		t.Run(strings.Join(versions, ","), func(t *testing.T) {
			fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
				"x_repo_approve_change": func(map[string]any) mustertest.Answer { return mustertest.Answer{Text: "review submitted"} },
			}, server.WithStreamableHTTPProtocolVersions(versions...))
			defer fake.Close()

			res, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_repo_approve_change", nil)
			require.NoError(t, err)
			require.Equal(t, muster.Result{Text: "review submitted", Dispatched: true}, res)
			require.Len(t, fake.Calls(), 1)
		})
	}
}

func TestURLElicitation_JSONRoundTripRetriesTheSameCall(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()
	fake.CallTools = map[string]func(mustertest.Call) mustertest.Answer{
		"x_tool": func(call mustertest.Call) mustertest.Answer {
			if !call.Accepted {
				return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Sign in.", URL: "https://muster.example/s"}}
			}
			return mustertest.Answer{Text: "done"}
		},
	}
	upstreamURL, err := url.Parse(fake.URL)
	require.NoError(t, err)
	proxy := httputil.NewSingleHostReverseProxy(upstreamURL)
	var requestsMu sync.Mutex
	var requestIDs []string
	recording := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.Method == http.MethodPost {
			body, err := io.ReadAll(request.Body)
			if err != nil {
				http.Error(writer, "read request", http.StatusBadRequest)
				return
			}
			var envelope struct {
				Method string          `json:"method"`
				ID     json.RawMessage `json:"id"`
			}
			if json.Unmarshal(body, &envelope) == nil && envelope.Method == "tools/call" {
				requestsMu.Lock()
				requestIDs = append(requestIDs, string(envelope.ID))
				requestsMu.Unlock()
			}
			request.Body = io.NopCloser(bytes.NewReader(body))
		}
		proxy.ServeHTTP(writer, request)
	}))
	t.Cleanup(recording.Close)
	client := muster.NewClient(recording.URL)
	res, err := client.CallTool(t.Context(), personToken, "x_tool", map[string]any{"a": "b"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)

	encoded, err := json.Marshal(res.URLElicitation)
	require.NoError(t, err)
	require.JSONEq(t, `{"message":"Sign in.","url":"https://muster.example/s","elicitation_id":"mustertest-x_tool","tool":"x_tool","arguments":{"a":"b"},"input_request_id":"sign_in","request_state":"mustertest-sign-in"}`, string(encoded))
	var decoded muster.URLElicitation
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, *res.URLElicitation, decoded)

	accepted, err := muster.NewClient(recording.URL).Accept(t.Context(), personToken, &decoded)
	require.NoError(t, err)
	require.Equal(t, muster.Result{Text: "done", Dispatched: true}, accepted)
	require.NoError(t, client.Decline(t.Context(), personToken, &decoded))

	calls := fake.Calls()
	require.Len(t, calls, 3)
	require.True(t, calls[1].Accepted)
	require.True(t, calls[2].Declined)
	for _, call := range calls[1:] {
		require.Equal(t, "x_tool", call.Tool)
		require.Equal(t, map[string]any{"a": "b"}, call.Args)
	}
	requestsMu.Lock()
	defer requestsMu.Unlock()
	require.Len(t, requestIDs, 3)
	require.NotEqual(t, requestIDs[0], requestIDs[1], "an independent MRTR retry must have a different JSON-RPC ID")
	require.NotEqual(t, requestIDs[1], requestIDs[2])
}

func TestURLElicitation_JSONRoundTripKeepsURLElicitationRequired(t *testing.T) {
	fake := mustertest.New(map[string]func(map[string]any) mustertest.Answer{
		"x_pagerduty_acknowledge_incident": func(map[string]any) mustertest.Answer { return mustertest.Answer{Text: "acknowledged"} },
	})
	defer fake.Close()
	client := muster.NewClient(legacyAsking(t, fake).URL)
	res, err := client.CallTool(t.Context(), personToken, "x_pagerduty_acknowledge_incident", map[string]any{"incident": "P123"})
	require.NoError(t, err)
	require.NotNil(t, res.URLElicitation)

	encoded, err := json.Marshal(res.URLElicitation)
	require.NoError(t, err)
	var decoded muster.URLElicitation
	require.NoError(t, json.Unmarshal(encoded, &decoded))
	require.Equal(t, *res.URLElicitation, decoded)
	require.NoError(t, client.Decline(t.Context(), personToken, &decoded))
	require.Empty(t, fake.Calls(), "a decline of a -32042 URL elicitation sends nothing")
}

func TestURLElicitation_JSONRoundTripPreservesArgumentNumbers(t *testing.T) {
	fake := mustertest.New(nil)
	defer fake.Close()
	fake.CallTools = map[string]func(mustertest.Call) mustertest.Answer{
		"x_tool": func(mustertest.Call) mustertest.Answer {
			return mustertest.Answer{URLElicitation: &mustertest.URLElicitation{Message: "Open the link.", URL: "https://muster.example/s"}}
		},
	}
	arguments := map[string]any{
		"id":     int64(9007199254740993),
		"nested": map[string]any{"values": []any{json.Number("9223372036854775807"), json.Number("1.234567890123456789")}},
	}
	result, err := muster.NewClient(fake.URL).CallTool(t.Context(), personToken, "x_tool", arguments)
	require.NoError(t, err)
	require.NotNil(t, result.URLElicitation)
	encoded, err := json.Marshal(result.URLElicitation)
	require.NoError(t, err)
	var restored muster.URLElicitation
	require.NoError(t, json.Unmarshal(encoded, &restored))
	reencoded, err := json.Marshal(restored)
	require.NoError(t, err)
	require.Equal(t, string(encoded), string(reencoded), "persisted arguments retain their numeric values")
}
