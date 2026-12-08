package reviews

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-chi/chi/v5"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/auth/satoken"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
)

// keyedHandler is the endpoint as main wires it for the team reviews, its
// idempotency records in records.
func keyedHandler(records store.IdempotencyStore, poster channels.TeamReviewPoster) *Handler {
	return &Handler{
		Auth:           &stubAuth{tokens: map[string]string{"good": managerSA}},
		AllowedCallers: []string{managerSA},
		Poster:         poster,
		Idempotency:    records,
	}
}

func memoryIdempotency(t *testing.T) *memory.Store {
	t.Helper()
	s := memory.New()
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func valkeyIdempotency(t *testing.T, addr string) *valkeystore.Store {
	t.Helper()
	s, err := valkeystore.New(valkeystore.Options{URL: addr, Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

func readBody(t *testing.T, resp *http.Response) string {
	t.Helper()
	b, err := io.ReadAll(resp.Body)
	require.NoError(t, err)
	return string(b)
}

// Every POST of the three surfaces: the same request sent again with its key
// posts nothing and is answered with the first answer.
func TestIdempotencyKey_SameRequestIsReplayed(t *testing.T) {
	poster := &recordingPoster{}
	decisions := &recordingDecisions{}
	conversations := &recordingConversations{}
	h := keyedHandler(memoryIdempotency(t), poster)
	h.Decisions, h.Conversations = decisions, conversations
	srv := newHandlerServer(t, h)

	for name, tc := range map[string]struct {
		path   string
		body   map[string]any
		status int
		posts  func() int
	}{
		"review":       {"/reviews", validReview(), http.StatusCreated, func() int { return len(poster.reviews) }},
		"result":       {"/reviews/rv1/results", map[string]any{"text": "merged"}, http.StatusCreated, func() int { return len(poster.results) }},
		"notice":       {"/notices", map[string]any{"team": "team-honeybadger", "channel": "C0123ABCDE", "text": "archived"}, http.StatusCreated, func() int { return len(poster.notices) }},
		"decision":     {"/decisions", validDecision(), http.StatusCreated, func() int { return len(decisions.decisions) }},
		"close":        {"/decisions/C0123ABCDE-4.000/close", map[string]any{"outcome": "defaulted"}, http.StatusOK, func() int { return len(decisions.closes) }},
		"conversation": {"/conversations", validConversation(), http.StatusCreated, func() int { return len(conversations.opened) }},
		"message":      {"/conversations/D0123ABCDE-5.000/messages", map[string]any{"text": "noted"}, http.StatusCreated, func() int { return len(conversations.messages) }},
	} {
		t.Run(name, func(t *testing.T) {
			first := postWithKey(t, srv, tc.path, "good", "key-"+name, tc.body)
			second := postWithKey(t, srv, tc.path, "good", "key-"+name, tc.body)

			require.Equal(t, tc.status, first.StatusCode)
			require.Equal(t, tc.status, second.StatusCode)
			require.Equal(t, readBody(t, first), readBody(t, second), "the first answer, byte for byte")
			require.Equal(t, 1, tc.posts(), "Slack saw the request once")
		})
	}
}

// gatedPoster holds the first review it is asked to post until release is
// closed, and counts the posts. Like the Slack call, a post whose context
// ended meanwhile fails.
type gatedPoster struct {
	recordingPoster
	posts   atomic.Int32
	entered chan struct{}
	release chan struct{}
}

func (p *gatedPoster) PostTeamReview(ctx context.Context, review channels.TeamReview) (channels.PostReceipt, error) {
	if p.posts.Add(1) == 1 {
		close(p.entered)
		<-p.release
	}
	if err := ctx.Err(); err != nil {
		return channels.PostReceipt{}, err
	}
	return channels.PostReceipt{ID: "rv1", Channel: review.Channel, TS: "1.000"}, nil
}

// Two replicas of the gateway share the store, as installations run on
// Valkey. While the first request with a key is posting, the same request on
// the other replica is told it is still running and posts nothing; once the
// first has answered, the request is answered from its idempotency record.
func TestIdempotencyKey_ConcurrentRequestsPostOnce(t *testing.T) {
	for name, stores := range map[string]func(t *testing.T) (store.IdempotencyStore, store.IdempotencyStore){
		"memory": func(t *testing.T) (store.IdempotencyStore, store.IdempotencyStore) {
			s := memoryIdempotency(t)
			return s, s
		},
		"valkey": func(t *testing.T) (store.IdempotencyStore, store.IdempotencyStore) {
			m := miniredis.RunT(t)
			return valkeyIdempotency(t, m.Addr()), valkeyIdempotency(t, m.Addr())
		},
	} {
		t.Run(name, func(t *testing.T) {
			one, two := stores(t)
			poster := &gatedPoster{entered: make(chan struct{}), release: make(chan struct{})}
			replicaOne := newHandlerServer(t, keyedHandler(one, poster))
			replicaTwo := newHandlerServer(t, keyedHandler(two, poster))
			release := sync.OnceFunc(func() { close(poster.release) })
			defer release() // a failed assertion must not leave the first request holding the server open
			body := validReview()

			type result struct {
				resp *http.Response
				err  error
			}
			first := make(chan result, 1)
			req := newRequest(t, replicaOne, "/reviews", "good", "k1", body)
			go func() {
				resp, err := http.DefaultClient.Do(req)
				first <- result{resp, err}
			}()
			select {
			case <-poster.entered:
			case res := <-first:
				require.NoError(t, res.err)
				t.Fatalf("the first request was answered %d before it posted", res.resp.StatusCode)
			}

			running := postWithKey(t, replicaTwo, "/reviews", "good", "k1", body)
			requireProblem(t, running, http.StatusConflict)
			require.Equal(t, "1", running.Header.Get("Retry-After"))

			release()
			answered := <-first
			require.NoError(t, answered.err)
			t.Cleanup(func() { _ = answered.resp.Body.Close() })
			require.Equal(t, http.StatusCreated, answered.resp.StatusCode)

			replayed := postWithKey(t, replicaTwo, "/reviews", "good", "k1", body)
			require.Equal(t, http.StatusCreated, replayed.StatusCode)
			require.Equal(t, readBody(t, answered.resp), readBody(t, replayed))
			require.EqualValues(t, 1, poster.posts.Load(), "Slack saw the request once")
		})
	}
}

// A request with a key keeps running when its caller hangs up, so the
// caller's retry finds its answer instead of posting a second time.
func TestIdempotencyKey_ACallerThatHangsUpFindsItsAnswer(t *testing.T) {
	poster := &gatedPoster{entered: make(chan struct{}), release: make(chan struct{})}
	release := sync.OnceFunc(func() { close(poster.release) })
	defer release()
	// started hands over each request's own context, finished says it was
	// answered: the caller that hung up sees neither.
	started := make(chan context.Context, 2)
	finished := make(chan struct{}, 2)
	r := chi.NewRouter()
	r.Use(func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			started <- req.Context()
			defer func() { finished <- struct{}{} }()
			next.ServeHTTP(w, req)
		})
	})
	keyedHandler(memoryIdempotency(t), poster).Mount(r)
	srv := httptest.NewServer(r)
	t.Cleanup(srv.Close)

	callerCtx, hangUp := context.WithCancel(t.Context())
	req := newRequest(t, srv, "/reviews", "good", "k1", validReview()).WithContext(callerCtx)
	go func() {
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	gatewayCtx := <-started
	select {
	case <-poster.entered:
	case <-finished:
		t.Fatal("the request was answered before it posted")
	}
	hangUp()
	<-gatewayCtx.Done() // the gateway saw the caller go
	release()
	<-finished

	again := postWithKey(t, srv, "/reviews", "good", "k1", validReview())
	require.Equal(t, http.StatusCreated, again.StatusCode)
	require.EqualValues(t, 1, poster.posts.Load(), "Slack saw the request once")
}

// A key is its caller's own: another ServiceAccount sending the same request
// with the same key runs it, and is not answered from the first one's
// idempotency record.
func TestIdempotencyKey_IsTheCallersOwn(t *testing.T) {
	poster := &recordingPoster{}
	h := keyedHandler(memoryIdempotency(t), poster)
	h.Auth = &stubAuth{tokens: map[string]string{"good": managerSA, "other": otherSA}}
	h.AllowedCallers = []string{managerSA, otherSA}
	srv := newHandlerServer(t, h)

	require.Equal(t, http.StatusCreated, postWithKey(t, srv, "/reviews", "good", "k1", validReview()).StatusCode)
	other := postWithKey(t, srv, "/reviews", "other", "k1", validReview())
	require.Equal(t, http.StatusCreated, other.StatusCode)
	require.Len(t, poster.reviews, 2)
}

// failingIdempotency is an idempotency store that does not answer: Valkey down.
type failingIdempotency struct{}

func (failingIdempotency) UpdateIdempotencyRecord(context.Context, string, func(*store.IdempotencyRecord, bool) bool) error {
	return errors.New("valkey: get idempotency record: dial tcp: connection refused")
}

// A key the store cannot check does not run the request unprotected: the
// caller is told to send it again, and nothing is posted.
func TestIdempotencyKey_AnUncheckedKeyPostsNothing(t *testing.T) {
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(failingIdempotency{}, poster))

	requireProblem(t, postWithKey(t, srv, "/reviews", "good", "k1", validReview()), http.StatusServiceUnavailable)
	require.Empty(t, poster.reviews)
}

// A key belongs to the first request sent with it: the key on another
// request is refused as already used, and a key past its bound is invalid;
// neither posts.
func TestIdempotencyKey_Refusals(t *testing.T) {
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(memoryIdempotency(t), poster))
	require.Equal(t, http.StatusCreated, postWithKey(t, srv, "/reviews", "good", "k1", validReview()).StatusCode)

	otherText := validReview()
	otherText["text"] = "*Archive* `giantswarm/other-thing`."
	for name, tc := range map[string]struct {
		path, key string
		body      map[string]any
		status    int
	}{
		"another body":  {"/reviews", "k1", otherText, http.StatusUnprocessableEntity},
		"another route": {"/notices", "k1", map[string]any{"team": "team-bumblebee", "channel": "C0123ABCDE", "text": "x"}, http.StatusUnprocessableEntity},
		"key too long":  {"/reviews", strings.Repeat("k", idempotencyKeyMax+1), validReview(), http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			requireProblem(t, postWithKey(t, srv, tc.path, "good", tc.key, tc.body), tc.status)
		})
	}
	require.Len(t, poster.reviews, 1, "only the first request posted")
	require.Empty(t, poster.notices)
}

// An answer that is not a success is not kept: the request did not go
// through, and sent again with its key it runs again.
func TestIdempotencyKey_AFailureIsNotKept(t *testing.T) {
	poster := &recordingPoster{err: errors.New("slack: ratelimited")}
	srv := newHandlerServer(t, keyedHandler(memoryIdempotency(t), poster))

	require.Equal(t, http.StatusBadGateway, postWithKey(t, srv, "/reviews", "good", "k1", validReview()).StatusCode)
	poster.err = nil
	again := postWithKey(t, srv, "/reviews", "good", "k1", validReview())
	require.Equal(t, http.StatusCreated, again.StatusCode)
	require.Len(t, poster.reviews, 2)
}

// A reservation lives reservationTimeout, so a gateway that stopped between
// reserving a key and answering does not hold it longer; the answer is kept
// for idempotencyRetention.
func TestIdempotencyKey_ReservationExpiresAndTheAnswerIsRetained(t *testing.T) {
	records := memoryIdempotency(t)
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(records, poster))
	body := validReview()
	fingerprint := reviewFingerprint(t, http.MethodPost, "/reviews", mustMarshal(t, body))
	id := idempotencyRecordID(satoken.Identity{Username: managerSA}, "k1")
	require.NoError(t, records.UpdateIdempotencyRecord(t.Context(), id, func(r *store.IdempotencyRecord, _ bool) bool {
		reservedAt := time.Now().Add(-reservationTimeout - time.Second)
		*r = store.IdempotencyRecord{Fingerprint: fingerprint, ReservedAt: reservedAt, ExpiresAt: reservedAt.Add(reservationTimeout)}
		return true
	}))

	resp := postWithKey(t, srv, "/reviews", "good", "k1", body)
	require.Equal(t, http.StatusCreated, resp.StatusCode)
	require.Len(t, poster.reviews, 1, "the expired reservation no longer holds the key")

	require.NoError(t, records.UpdateIdempotencyRecord(t.Context(), id, func(r *store.IdempotencyRecord, found bool) bool {
		require.True(t, found)
		require.Equal(t, http.StatusCreated, r.Status)
		require.WithinDuration(t, time.Now().Add(idempotencyRetention), r.ExpiresAt, time.Minute)
		return false
	}))
}

// requireProblem asserts an RFC 9457 problem detail with status that points at
// the published idempotency specification.
func requireProblem(t *testing.T, resp *http.Response, status int) {
	t.Helper()
	require.Equal(t, status, resp.StatusCode)
	require.Equal(t, "application/problem+json", resp.Header.Get("Content-Type"))
	var got problem
	require.NoError(t, json.NewDecoder(resp.Body).Decode(&got))
	require.Equal(t, idempotencyDocs, got.Type)
	require.Equal(t, status, got.Status)
	require.NotEmpty(t, got.Title)
}

// The header is an RFC 9651 Item whose value is a String: anything else is
// refused before the request runs, and posts nothing.
func TestIdempotencyKey_MalformedFieldIsRefused(t *testing.T) {
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(memoryIdempotency(t), poster))
	for name, fieldLines := range map[string][]string{
		"token, not a String": {"review-4711-1"},
		"empty String":        {`""`},
		"no closing quote":    {`"k1`},
		"parameters":          {`"k1";a=1`},
		"two field lines":     {`"k1"`, `"k2"`},
		"non-ASCII":           {"\"k\u00e9\""},
		"invalid escape":      {`"k\n"`},
	} {
		t.Run(name, func(t *testing.T) {
			req := newRequest(t, srv, "/reviews", "good", "", validReview())
			req.Header[idempotencyKeyHeader] = fieldLines
			resp, err := http.DefaultClient.Do(req)
			require.NoError(t, err)
			t.Cleanup(func() { _ = resp.Body.Close() })
			requireProblem(t, resp, http.StatusBadRequest)
		})
	}
	require.Empty(t, poster.reviews)
}

func TestParseIdempotencyKey(t *testing.T) {
	for value, want := range map[string]string{
		`"review-4711-1"`:       "review-4711-1",
		`  "k1"  `:              "k1",
		`"a \"quoted\" \\ key"`: `a "quoted" \ key`,
		`"` + strings.Repeat("k", idempotencyKeyMax) + `"`: strings.Repeat("k", idempotencyKeyMax),
	} {
		got, err := parseIdempotencyKey(value)
		require.NoError(t, err, value)
		require.Equal(t, want, got)
	}
}

// A ServiceAccount deleted and created again under its name gets a new UID,
// and with it idempotency records of its own.
func TestIdempotencyRecordID_ScopedToTheServiceAccountUID(t *testing.T) {
	before := satoken.Identity{Username: managerSA, UID: "6a1c"}
	after := satoken.Identity{Username: managerSA, UID: "93fe"}
	require.NotEqual(t, idempotencyRecordID(before, "k1"), idempotencyRecordID(after, "k1"))
	require.Equal(t, idempotencyRecordID(before, "k1"), idempotencyRecordID(before, "k1"))
}

func mustMarshal(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	require.NoError(t, err)
	return string(encoded)
}

// reviewFingerprint is the fingerprint of body as POST /reviews decodes it.
func reviewFingerprint(t *testing.T, method, path, body string) string {
	t.Helper()
	var review channels.TeamReview
	decoder := json.NewDecoder(strings.NewReader(body))
	decoder.DisallowUnknownFields()
	require.NoError(t, decoder.Decode(&review))
	fingerprint, err := idempotencyFingerprint(method, path, review)
	require.NoError(t, err)
	return fingerprint
}

// The fingerprint matches field values, so it follows how the route reads the
// body: bodies decoded to the same request share it, bodies decoded to
// different requests never do.
func TestIdempotencyFingerprint_MatchesDecodedFieldValues(t *testing.T) {
	const base = `{"team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`
	for name, testCase := range map[string]struct {
		other string
		equal bool
	}{
		"field order":            {`{"approve":{"arguments":{"repo":"r","pr":1},"tool":"t"},"text":"b","channel":"C1","team":"a"}`, true},
		"whitespace":             {"\n{ \"team\" : \"a\", \"channel\":\"C1\",\t\"text\":\"b\", \"approve\":{\"tool\":\"t\",\"arguments\":{\"pr\":1,\"repo\":\"r\"}}} ", true},
		"escaped string":         {`{"team":"\u0061","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`, true},
		"argument number":        {`{"team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":1.0,"repo":"r"}}}`, true},
		"field name case":        {`{"Team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`, true},
		"changed value":          {`{"team":"a","channel":"C1","text":"c","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`, false},
		"changed argument":       {`{"team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":2,"repo":"r"}}}`, false},
		"argument type":          {`{"team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"pr":"1","repo":"r"}}}`, false},
		"argument name case":     {`{"team":"a","channel":"C1","text":"b","approve":{"tool":"t","arguments":{"PR":1,"repo":"r"}}}`, false},
		"string whitespace":      {`{"team":"a","channel":"C1","text":"b ","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`, false},
		"last of two names wins": {`{"team":"a","channel":"C1","text":"b","Text":"c","approve":{"tool":"t","arguments":{"pr":1,"repo":"r"}}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			first := reviewFingerprint(t, http.MethodPost, "/reviews", base)
			second := reviewFingerprint(t, http.MethodPost, "/reviews", testCase.other)
			if testCase.equal {
				require.Equal(t, first, second)
			} else {
				require.NotEqual(t, first, second)
			}
		})
	}
}

func TestIdempotencyFingerprint_MethodAndPath(t *testing.T) {
	body := mustMarshal(t, validReview())
	first := reviewFingerprint(t, http.MethodPost, "/reviews", body)
	require.NotEqual(t, first, reviewFingerprint(t, http.MethodPut, "/reviews", body))
	require.NotEqual(t, first, reviewFingerprint(t, http.MethodPost, "/notices", body))
}

func postRawWithKey(t *testing.T, srv *httptest.Server, path, key, body string) *http.Response {
	t.Helper()
	request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, srv.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	request.Header.Set("Authorization", "Bearer good")
	request.Header.Set(idempotencyKeyHeader, `"`+key+`"`)
	response, err := srv.Client().Do(request)
	require.NoError(t, err)
	t.Cleanup(func() { _ = response.Body.Close() })
	return response
}

// A retry encoded again, its fields in another order and other whitespace, is
// the same request: it posts nothing and gets the first answer.
func TestIdempotencyKey_ReencodedBodyIsReplayed(t *testing.T) {
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(memoryIdempotency(t), poster))
	first := postRawWithKey(t, srv, "/reviews", "k1",
		`{"team":"team-bumblebee","channel":"C0123ABCDE","text":"Review this","approve":{"tool":"approve_change","arguments":{"change":1,"repository":"example"}}}`)
	require.Equal(t, http.StatusCreated, first.StatusCode)
	again := postRawWithKey(t, srv, "/reviews", "k1", ` {
		"approve": {"arguments": {"repository": "example", "change": 1}, "tool": "approve_change"},
		"text": "Review this", "channel": "C0123ABCDE", "team": "team-bumblebee"
	} `)
	require.Equal(t, http.StatusCreated, again.StatusCode)
	require.Equal(t, readBody(t, first), readBody(t, again))
	require.Len(t, poster.reviews, 1)
}

// Two names of one field in another order decode to another value, so the
// retry is another request.
func TestIdempotencyKey_ReorderedFieldNameVariantsAreAnotherRequest(t *testing.T) {
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(memoryIdempotency(t), poster))
	require.Equal(t, http.StatusCreated, postRawWithKey(t, srv, "/reviews", "k1",
		`{"team":"team-bumblebee","channel":"C0123ABCDE","text":"first","Text":"second","approve":{"tool":"t"}}`).StatusCode)
	requireProblem(t, postRawWithKey(t, srv, "/reviews", "k1",
		`{"team":"team-bumblebee","channel":"C0123ABCDE","Text":"second","text":"first","approve":{"tool":"t"}}`), http.StatusUnprocessableEntity)
	require.Len(t, poster.reviews, 1)
	require.Equal(t, "second", poster.reviews[0].Text)
}

// A body the route cannot decode is refused before the key is reserved, so the
// key stays free for the corrected request.
func TestIdempotencyKey_UndecodableBodyLeavesTheKeyFree(t *testing.T) {
	records := memoryIdempotency(t)
	poster := &recordingPoster{}
	srv := newHandlerServer(t, keyedHandler(records, poster))
	require.Equal(t, http.StatusBadRequest, postRawWithKey(t, srv, "/reviews", "k1", `{"team":`).StatusCode)
	require.NoError(t, records.UpdateIdempotencyRecord(t.Context(), idempotencyRecordID(satoken.Identity{Username: managerSA}, "k1"), func(_ *store.IdempotencyRecord, found bool) bool {
		require.False(t, found)
		return false
	}))
	require.Equal(t, http.StatusCreated, postWithKey(t, srv, "/reviews", "good", "k1", validReview()).StatusCode)
	require.Len(t, poster.reviews, 1)
}
