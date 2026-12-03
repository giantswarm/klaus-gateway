package slack

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
)

// A mention inside a channel thread is delivered as both app_mention and
// message.channels with distinct event_ids. Only one may start a turn; the
// twin must be dropped by the (channel, ts) message dedup, whichever event
// type arrives first (klaus-gateway#159).
func TestHandleInbound_CrossEventTypeTwinDeduped(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "ts": "1.2"})
	}))
	t.Cleanup(srv.Close)

	gw := &fakeGateway{Facade: newMemoryRecorder(), deltas: []channels.OutboundDelta{{Content: "ok"}, {Done: true}}}
	a := &Adapter{
		APIBase:      srv.URL,
		Secrets:      Secrets{BotToken: "test-bot-token"}, //nolint:gosec
		DefaultAgent: "worker",
		Logger:       slog.New(slog.DiscardHandler),
	}
	require.NoError(t, a.Start(t.Context(), gw))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })
	a.accessPolicy().SetInitiator(t.Context(), "C1", "100.000", "U1")
	require.NoError(t, a.bindThreadAgent(t.Context(), "C1", "100.000", "worker"))

	mentionTwin := slackInnerEvent{
		Type: evtAppMention, User: "U1", Text: "<@BOT> again",
		Channel: "C1", TS: "200.000", ThreadTS: "100.000",
	}
	messageTwin := slackInnerEvent{
		Type: evtMessage, ChannelType: "channel", User: "U1", Text: "<@BOT> again",
		Channel: "C1", TS: "200.000", ThreadTS: "100.000",
	}

	handleNow(t.Context(), a, mentionTwin, "Ev-twin-1")
	require.Equal(t, 1, gw.sendCount(), "the first delivery dispatches")

	handleNow(t.Context(), a, messageTwin, "Ev-twin-2")
	require.Equal(t, 1, gw.sendCount(), "the message twin must not start a second turn")

	// A genuinely new message in the same thread still dispatches.
	next := mentionTwin
	next.TS = "201.000"
	handleNow(t.Context(), a, next, "Ev-next")
	require.Equal(t, 2, gw.sendCount())
}

// Two adapters sharing one store are two gateway replicas. A command word
// is answered without writing the thread's row, so only the admission store
// tells a retry on the other replica from a new message: Slack retries the
// event there, and it is answered once (klaus-gateway#649).
func TestHandleInbound_RetryAcrossReplicasDeduped(t *testing.T) {
	for name, stores := range map[string]func(t *testing.T) (store.AdmissionStore, store.AdmissionStore){
		"memory": func(t *testing.T) (store.AdmissionStore, store.AdmissionStore) {
			s := memory.New()
			t.Cleanup(func() { _ = s.Close() })
			return s, s
		},
		"valkey": func(t *testing.T) (store.AdmissionStore, store.AdmissionStore) {
			server := miniredis.RunT(t)
			return newValkeyStore(t, server.Addr()), newValkeyStore(t, server.Addr())
		},
	} {
		t.Run(name, func(t *testing.T) {
			a, srv := newTestAdapter(t)
			b := &Adapter{APIBase: a.APIBase, Secrets: a.Secrets, Logger: a.Logger}
			b.gw = a.gw
			a.Admissions, b.Admissions = stores(t)
			for _, replica := range []*Adapter{a, b} {
				replica.OBO = identOBO{}
				replica.started.Store(true)
			}
			mention := slackInnerEvent{
				Type: evtAppMention, Channel: "C1", TS: "9.100", ThreadTS: "T9",
				User: "U1", Text: "<@UBOT> login",
			}
			handleNow(t.Context(), a, mention, "Ev1")
			require.Equal(t, int32(1), srv.ephemerals.Load(), "the first delivery is answered")
			handleNow(t.Context(), b, mention, "Ev1")
			require.Equal(t, int32(1), srv.ephemerals.Load(), "the retry on the other replica is not answered again")
		})
	}
}

func newValkeyStore(t *testing.T, addr string) *valkeystore.Store {
	t.Helper()
	s, err := valkeystore.New(valkeystore.Options{URL: addr, Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// handleNow runs one event through handleInbound and then, on this goroutine,
// the rest of its handling, which a transport runs once Slack is answered.
func handleNow(ctx context.Context, a *Adapter, ev slackInnerEvent, eventID string) {
	if rest, err := a.handleInbound(ctx, ev, eventID); err != nil {
		panic(err)
	} else if rest != nil {
		rest(ctx)
	}
}

// A mention in a thread arrives as both a message and an app_mention event in
// arbitrary order. When the message copy lands first and is dropped by the
// inactive-thread gate, it must not claim the dedup slot, or the app_mention
// copy is discarded as a duplicate and the mention is silently swallowed.
func TestHandleInbound_ThreadMentionSurvivesMessageCopyGateDrop(t *testing.T) {
	a, srv := newTestAdapter(t)
	a.OBO = identOBO{}
	a.started.Store(true)

	messageCopy := slackInnerEvent{
		Type: evtMessage, Channel: "C1", TS: "9.100", ThreadTS: "T9",
		User: "U1", Text: "<@UBOT> login",
	}
	handleNow(t.Context(), a, messageCopy, "Ev1")

	mentionCopy := messageCopy
	mentionCopy.Type = evtAppMention
	handleNow(t.Context(), a, mentionCopy, "Ev2")

	require.Equal(t, int32(1), srv.ephemerals.Load(),
		"the app_mention copy must be handled, not dropped as a duplicate")
}
