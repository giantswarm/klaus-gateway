package reviews

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/auth/satoken"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

const (
	managerSA = "system:serviceaccount:repo-manager:giantswarm-repo-manager"
	otherSA   = "system:serviceaccount:default:someone-else"
)

// stubAuth maps tokens to ServiceAccounts; anything else is unauthenticated.
type stubAuth struct {
	tokens map[string]string
	down   bool
}

func (s *stubAuth) Authenticate(_ context.Context, token string) (satoken.Identity, error) {
	if s.down {
		return satoken.Identity{}, errors.New("api server unreachable")
	}
	if name, ok := s.tokens[token]; ok {
		return satoken.Identity{Username: name}, nil
	}
	return satoken.Identity{}, satoken.ErrUnauthenticated
}

// postedResult is one recorded PostTeamReviewResult.
type postedResult struct {
	id     string
	result channels.TeamReviewResult
}

// recordingPoster records what it is asked to post; the one review it knows
// is "rv1", a result for any other id is not found.
type recordingPoster struct {
	reviews []channels.TeamReview
	notices []channels.TeamNotice
	results []postedResult
	err     error
}

func (p *recordingPoster) PostTeamReview(_ context.Context, review channels.TeamReview) (channels.PostReceipt, error) {
	p.reviews = append(p.reviews, review)
	receipt := channels.PostReceipt{ID: "rv1", Channel: review.Channel, TS: "1.000"}
	if review.NoticeChannel != "" {
		receipt.NoticeTS = "0.500"
	}
	return receipt, p.err
}

func (p *recordingPoster) PostTeamNotice(_ context.Context, notice channels.TeamNotice) (channels.PostReceipt, error) {
	p.notices = append(p.notices, notice)
	return channels.PostReceipt{Channel: notice.Channel, TS: "2.000"}, p.err
}

func (p *recordingPoster) PostTeamReviewResult(_ context.Context, id string, result channels.TeamReviewResult) (channels.PostReceipt, error) {
	if p.err != nil {
		return channels.PostReceipt{}, p.err
	}
	if id != "rv1" {
		return channels.PostReceipt{}, channels.ErrReviewNotFound
	}
	p.results = append(p.results, postedResult{id: id, result: result})
	return channels.PostReceipt{ID: id, Channel: "C0123ABCDE", TS: "3.000"}, nil
}

func newServer(t *testing.T, auth Authenticator, poster channels.TeamReviewPoster) *httptest.Server {
	t.Helper()
	return newHandlerServer(t, &Handler{Auth: auth, AllowedCallers: []string{managerSA}, Poster: poster})
}

// newHandlerServer serves h's routes.
func newHandlerServer(t *testing.T, h *Handler) *httptest.Server {
	t.Helper()
	r := chi.NewRouter()
	h.Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)
	return srv
}

func post(t *testing.T, srv *httptest.Server, path, bearer string, body any) *http.Response {
	t.Helper()
	return postWithKey(t, srv, path, bearer, "", body)
}

// postWithKey is post with key as its Idempotency-Key String, unless key is
// empty.
func postWithKey(t *testing.T, srv *httptest.Server, path, bearer, key string, body any) *http.Response {
	t.Helper()
	resp, err := http.DefaultClient.Do(newRequest(t, srv, path, bearer, key, body))
	require.NoError(t, err)
	t.Cleanup(func() { _ = resp.Body.Close() })
	return resp
}

func newRequest(t *testing.T, srv *httptest.Server, path, bearer, key string, body any) *http.Request {
	t.Helper()
	payload, err := json.Marshal(body)
	require.NoError(t, err)
	req, err := http.NewRequest(http.MethodPost, srv.URL+path, bytes.NewReader(payload))
	require.NoError(t, err)
	if bearer != "" {
		req.Header.Set("Authorization", "Bearer "+bearer)
	}
	if key != "" {
		req.Header.Set("Idempotency-Key", strconv.Quote(key))
	}
	return req
}

func validReview() map[string]any {
	return map[string]any{
		"team":    "team-bumblebee",
		"channel": "C0123ABCDE",
		"text":    "*Archive* `giantswarm/old-thing` (owned by team-bumblebee).",
		"link":    "https://github.com/giantswarm/github/pull/4711",
		"approve": map[string]any{"tool": "x_giantswarm-repo-manager_approve_change", "arguments": map[string]any{"pr": 4711}},
	}
}

func TestPostReview_UnauthenticatedIsRefused(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	for name, bearer := range map[string]string{"no token": "", "unknown token": "forged"} {
		t.Run(name, func(t *testing.T) {
			resp := post(t, srv, "/reviews", bearer, validReview())
			require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
			require.Contains(t, resp.Header.Get("WWW-Authenticate"), "Bearer")
		})
	}
	require.Empty(t, poster.reviews, "nothing is posted for an unauthenticated caller")
}

func TestPostReview_UnknownServiceAccountIsRefused(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"other": otherSA}}, poster)

	resp := post(t, srv, "/reviews", "other", validReview())
	require.Equal(t, http.StatusForbidden, resp.StatusCode)
	require.Empty(t, poster.reviews)
}

func TestPostReview_APIServerDownIsNotARefusal(t *testing.T) {
	srv := newServer(t, &stubAuth{down: true}, &recordingPoster{})
	resp := post(t, srv, "/reviews", "good", validReview())
	require.Equal(t, http.StatusServiceUnavailable, resp.StatusCode)
}

func TestPostReview_AllowedCallerPostsTheAsk(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	resp := post(t, srv, "/reviews", "good", validReview())
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var receipt channels.PostReceipt
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&receipt))
	require.Equal(t, channels.PostReceipt{ID: "rv1", Channel: "C0123ABCDE", TS: "1.000"}, receipt)

	require.Len(t, poster.reviews, 1)
	got := poster.reviews[0]
	require.Equal(t, "team-bumblebee", got.Team)
	require.Equal(t, "x_giantswarm-repo-manager_approve_change", got.Approve.Tool)
	require.Equal(t, map[string]any{"pr": float64(4711)}, got.Approve.Arguments, "arguments reach the poster verbatim")
}

// The body is one JSON object: anything but whitespace after it is refused,
// whatever the first object holds.
func TestPostReview_DataAfterTheBodyIsRefused(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)
	review, err := json.Marshal(validReview())
	require.NoError(t, err)
	for name, testCase := range map[string]struct {
		trailer string
		status  int
	}{
		"whitespace":       {" \n\t\r\n", http.StatusCreated},
		"garbage":          {" garbage", http.StatusBadRequest},
		"a second object":  {"{}", http.StatusBadRequest},
		"a second review":  {"\n" + string(review), http.StatusBadRequest},
		"a stray brace":    {"}", http.StatusBadRequest},
		"a trailing comma": {",", http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+"/reviews", strings.NewReader(string(review)+testCase.trailer))
			require.NoError(t, err)
			request.Header.Set("Authorization", "Bearer good")
			response, err := srv.Client().Do(request)
			require.NoError(t, err)
			t.Cleanup(func() { _ = response.Body.Close() })
			require.Equal(t, testCase.status, response.StatusCode)
		})
	}
	require.Len(t, poster.reviews, 1, "only the body followed by whitespace posts")
}

func TestPostReview_InvalidBodies(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	cases := map[string]func(m map[string]any){
		"channel name instead of ID": func(m map[string]any) { m["channel"] = "#team-bumblebee" },
		"no tool":                    func(m map[string]any) { m["approve"] = map[string]any{} },
		"no text":                    func(m map[string]any) { m["text"] = "" },
		"link not http":              func(m map[string]any) { m["link"] = "javascript:alert(1)" },
		"unknown field":              func(m map[string]any) { m["initiator"] = "U1" },
		"deny arguments without a tool": func(m map[string]any) {
			m["deny"] = map[string]any{"arguments": map[string]any{"action": "a1"}}
		},
		"pull request not http":  func(m map[string]any) { m["pullRequests"] = []string{"ftp://example.com/x"} },
		"empty pull request":     func(m map[string]any) { m["pullRequests"] = []string{""} },
		"too many pull requests": func(m map[string]any) { m["pullRequests"] = make([]string, channels.TeamPullRequestsMax+1) },
		"notice channel name":    func(m map[string]any) { m["noticeChannel"] = "#account-engineers" },
		"notice channel is the channel": func(m map[string]any) {
			m["noticeChannel"] = m["channel"]
		},
		"blank actor":                 func(m map[string]any) { m["actor"] = "  " },
		"summary too long":            func(m map[string]any) { m["summary"] = strings.Repeat("x", channels.TeamSummaryMax+1) },
		"summary two lines":           func(m map[string]any) { m["summary"] = "one\ntwo" },
		"summary carriage return":     func(m map[string]any) { m["summary"] = "one\rtwo" },
		"summary line separator":      func(m map[string]any) { m["summary"] = "one\u2028two" },
		"summary paragraph separator": func(m map[string]any) { m["summary"] = "one\u2029two" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			body := validReview()
			mutate(body)
			resp := post(t, srv, "/reviews", "good", body)
			require.Equal(t, http.StatusBadRequest, resp.StatusCode)
		})
	}
	require.Empty(t, poster.reviews)
}

// An action's review: the actor, the pull requests, a deny tool and a second
// channel reach the poster as given, and the receipt names the notice.
func TestPostReview_ActionFieldsReachThePoster(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	body := validReview()
	body["actor"] = "alex@example.com"
	body["pullRequests"] = []string{"https://github.com/giantswarm/a-configs/pull/12", "https://github.com/giantswarm/b-configs/pull/7"}
	body["deny"] = map[string]any{"tool": "x_giantswarm-platform-manager_deny_action", "arguments": map[string]any{"action": "a1"}}
	body["noticeChannel"] = "C0456FGHIJ"
	body["summary"] = "*alex* asks to enable *agent-platform* on *a*, *b*"
	resp := post(t, srv, "/reviews", "good", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var receipt channels.PostReceipt
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&receipt))
	require.Equal(t, "0.500", receipt.NoticeTS, "the receipt locates the notice too")

	require.Len(t, poster.reviews, 1)
	got := poster.reviews[0]
	require.Equal(t, "alex@example.com", got.Actor)
	require.Equal(t, []string{"https://github.com/giantswarm/a-configs/pull/12", "https://github.com/giantswarm/b-configs/pull/7"}, got.PullRequests)
	require.Equal(t, "x_giantswarm-platform-manager_deny_action", got.Deny.Tool)
	require.Equal(t, map[string]any{"action": "a1"}, got.Deny.Arguments)
	require.Equal(t, "C0456FGHIJ", got.NoticeChannel)
	require.Equal(t, "*alex* asks to enable *agent-platform* on *a*, *b*", got.Summary)
}

func TestPostResult_AllowedCallerPostsIntoTheThread(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	resp := post(t, srv, "/reviews/rv1/results", "good", map[string]any{
		"text": "✅ Merged and rolled out; every probe green.", "link": "https://github.com/giantswarm/a-configs/actions/runs/99",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	var receipt channels.PostReceipt
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&receipt))
	require.Equal(t, channels.PostReceipt{ID: "rv1", Channel: "C0123ABCDE", TS: "3.000"}, receipt)
	require.Len(t, poster.results, 1)
	require.Equal(t, "rv1", poster.results[0].id)
	require.Equal(t, "https://github.com/giantswarm/a-configs/actions/runs/99", poster.results[0].result.Link)

	resp = post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": "Merged outside the manager.", "outcome": "Merged outside the manager by dave"})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Equal(t, "Merged outside the manager by dave", poster.results[1].result.Outcome)
}

func TestPostResult_Refusals(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA, "other": otherSA}}, poster)
	body := map[string]any{"text": "merged"}

	require.Equal(t, http.StatusNotFound, post(t, srv, "/reviews/gone/results", "good", body).StatusCode, "a review the gateway does not hold")
	require.Equal(t, http.StatusBadRequest, post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": ""}).StatusCode)
	require.Equal(t, http.StatusBadRequest, post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": "x", "review": "rv1"}).StatusCode, "unknown field")
	require.Equal(t, http.StatusBadRequest, post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": "x", "outcome": strings.Repeat("x", channels.TeamOutcomeMax+1)}).StatusCode, "an outcome too long")
	for _, br := range []string{"\r", "\n", "\u2028", "\u2029"} {
		require.Equal(t, http.StatusBadRequest, post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": "x", "outcome": "Merged" + br + "outside"}).StatusCode, "an outcome of two lines (%q)", br)
	}
	require.Equal(t, http.StatusBadRequest, post(t, srv, "/reviews/rv1/results", "good", map[string]any{"text": "x", "outcome": "  "}).StatusCode, "a blank outcome")
	require.Equal(t, http.StatusUnauthorized, post(t, srv, "/reviews/rv1/results", "", body).StatusCode)
	require.Equal(t, http.StatusForbidden, post(t, srv, "/reviews/rv1/results", "other", body).StatusCode)
	require.Empty(t, poster.results)
}

func TestPostNotice_AllowedCallerPostsIt(t *testing.T) {
	poster := &recordingPoster{}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	resp := post(t, srv, "/notices", "good", map[string]any{
		"team": "team-honeybadger", "channel": "C0123ABCDE", "text": "`giantswarm/old-thing` is now archived.",
	})
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Len(t, poster.notices, 1)
	require.Equal(t, "team-honeybadger", poster.notices[0].Team)

	resp = post(t, srv, "/notices", "", map[string]any{"team": "t", "channel": "C0123ABCDE", "text": "x"})
	require.Equal(t, http.StatusUnauthorized, resp.StatusCode)
	require.Len(t, poster.notices, 1)
}

func TestPost_PosterFailureIsABadGateway(t *testing.T) {
	poster := &recordingPoster{err: errors.New("slack: channel_not_found")}
	srv := newServer(t, &stubAuth{tokens: map[string]string{"good": managerSA}}, poster)

	resp := post(t, srv, "/reviews", "good", validReview())
	require.Equal(t, http.StatusBadGateway, resp.StatusCode)
}
