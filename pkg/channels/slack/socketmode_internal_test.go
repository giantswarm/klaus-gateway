package slack

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A Socket Mode events_api payload carries the same event_id as the Events API
// callback. Parsing it is what lets handleInbound dedup Socket Mode deliveries;
// before this, the id was dropped and only the Events API path deduped (#131).
func TestSocketModePayloadCarriesEventID(t *testing.T) {
	raw := []byte(`{
		"event_id":"Ev-socket",
		"event":{"type":"app_mention","user":"U1","text":"<@BOT> hi","channel":"C1","ts":"1.2"}
	}`)

	var payload smEventPayload
	require.NoError(t, json.Unmarshal(raw, &payload))
	require.Equal(t, "Ev-socket", payload.EventID)
	require.Equal(t, "app_mention", payload.Event.Type)
}

// A Socket Mode adapter asks Slack for its connection only once Open is
// called: Start returns before main.go sets the collaborators an event
// reads, so no event may arrive between the two.
func TestSocketModeConnectsOnOpen(t *testing.T) {
	var opens atomic.Int32
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/"+appsConnectionsOpen {
			opens.Add(1)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":false,"error":"invalid_auth"}`))
	}))
	t.Cleanup(fake.Close)
	a := &Adapter{
		Mode:         ModeSocketMode,
		DefaultAgent: "test-agent",
		APIBase:      fake.URL,
		Secrets:      Secrets{AppToken: "app-token", BotToken: "bot-token"},
		Logger:       slog.New(slog.DiscardHandler),
	}
	require.NoError(t, a.Start(t.Context(), newMemoryRecorder()))
	t.Cleanup(func() { _ = a.Stop(context.Background()) })

	time.Sleep(100 * time.Millisecond)
	require.Zero(t, opens.Load(), "no connection before Open")

	a.Open()
	require.Eventually(t, func() bool { return opens.Load() == 1 }, 5*time.Second, 10*time.Millisecond)
}
