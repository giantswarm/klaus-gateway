package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"time"

	"golang.org/x/net/websocket"
)

const (
	appsConnectionsOpen = "apps.connections.open"
	smReconnectDelay    = 5 * time.Second
	smTypeHello         = "hello"
	smTypeSlashCommands = "slash_commands"
)

// socketModeClient connects to Slack Socket Mode and forwards events to the
// adapter. Intended for development environments; use Events API in production.
type socketModeClient struct {
	// apiBase is the Slack Web API base URL apps.connections.open is
	// called under.
	apiBase  string
	appToken string
	botToken string
	adapter  *Adapter
	logger   *slog.Logger
}

// run connects and reconnects until ctx is cancelled.
func (c *socketModeClient) run(ctx context.Context) {
	for {
		if err := c.connect(ctx); err != nil && ctx.Err() == nil {
			c.logger.Error("slack socket mode: connection error, will retry",
				"delay", smReconnectDelay, "error", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(smReconnectDelay):
		}
	}
}

// openWSURL calls apps.connections.open and returns the wss:// URL.
func (c *socketModeClient) openWSURL(ctx context.Context) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase+"/"+appsConnectionsOpen, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+c.appToken)
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := slackHTTPClient.Do(req) //nolint:gosec
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()

	var result struct {
		OK    bool   `json:"ok"`
		URL   string `json:"url"`
		Error string `json:"error,omitempty"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&result); err != nil {
		return "", err
	}
	if !result.OK {
		return "", fmt.Errorf("apps.connections.open: %s", result.Error)
	}
	return result.URL, nil
}

type smEnvelope struct {
	EnvelopeID string          `json:"envelope_id"`
	Type       string          `json:"type"`
	Payload    json.RawMessage `json:"payload"`
}

type smEventPayload struct {
	EventID string          `json:"event_id"`
	Event   slackInnerEvent `json:"event"`
}

// connect dials the Socket Mode WebSocket and handles events until the
// connection drops or ctx is cancelled.
func (c *socketModeClient) connect(ctx context.Context) error {
	wsURL, err := c.openWSURL(ctx)
	if err != nil {
		return fmt.Errorf("open WS URL: %w", err)
	}

	// golang.org/x/net/websocket is deprecated but already available as an
	// indirect dependency; it is adequate for this development-mode feature.
	ws, err := websocket.Dial(wsURL, "", "https://slack.com") //nolint:staticcheck
	if err != nil {
		return fmt.Errorf("dial: %w", err)
	}
	defer func() { _ = ws.Close() }()

	c.logger.Info("slack socket mode: connected")

	done := make(chan struct{})
	go func() {
		defer close(done)
		c.readLoop(ctx, ws)
	}()

	select {
	case <-ctx.Done():
		_ = ws.Close()
	case <-done:
	}
	return nil
}

func (c *socketModeClient) readLoop(ctx context.Context, ws *websocket.Conn) {
	for {
		var raw []byte
		if err := websocket.Message.Receive(ws, &raw); err != nil { //nolint:staticcheck
			if err != io.EOF && ctx.Err() == nil {
				c.logger.Warn("slack socket mode: receive error", "error", err)
			}
			return
		}

		var env smEnvelope
		if err := json.Unmarshal(raw, &env); err != nil {
			continue
		}

		// An event is acknowledged once a message for a conversation is in
		// its thread's inbox (handleInbound); every other envelope before any
		// further processing.
		ack := func() {
			if env.EnvelopeID != "" {
				_ = websocket.Message.Send(ws, `{"envelope_id":"`+env.EnvelopeID+`"}`) //nolint:staticcheck
			}
		}
		if env.Type != "events_api" {
			ack()
		}

		// Slack delivers each event to one of the app's open Socket Mode
		// connections. Replicas sharing a Valkey store expect several; a
		// consumer that does not share the store (another developer's session)
		// takes a share of the messages, so the count is logged on connect.
		if env.Type == smTypeHello {
			var h struct {
				NumConnections int `json:"num_connections"`
			}
			_ = json.Unmarshal(raw, &h)
			c.logger.Info("slack socket mode: connected", "num_connections", h.NumConnections)
			continue
		}

		// Block Kit button clicks (HITL choice/approve/deny) arrive as
		// interactive envelopes, not events_api. The HTTP /interactions
		// endpoint is only mounted in Events API mode, so Socket Mode must
		// route these itself or the rendered buttons would be inert.
		if env.Type == "interactive" {
			var payload interactionPayload
			if err := json.Unmarshal(env.Payload, &payload); err != nil {
				continue
			}
			c.adapter.background(func(ctx context.Context) { c.adapter.routeInteraction(ctx, payload) })
			continue
		}

		// Slash commands arrive as their own envelope type; the payload carries
		// the same fields as the HTTP form (command, text, user_id, channel_id,
		// trigger_id, response_url).
		if env.Type == smTypeSlashCommands {
			var payload slashCommandPayload
			if err := json.Unmarshal(env.Payload, &payload); err != nil || payload.TriggerID == "" || payload.UserID == "" {
				continue
			}
			c.adapter.background(func(ctx context.Context) { c.adapter.handleSlashCommand(ctx, payload) })
			continue
		}

		if env.Type != "events_api" {
			continue
		}

		var payload smEventPayload
		if err := json.Unmarshal(env.Payload, &payload); err != nil {
			ack()
			continue
		}

		ev := payload.Event
		ev.receivedAt = time.Now()
		next, err := c.adapter.handleInbound(ctx, ev, payload.EventID)
		if err != nil {
			c.logger.Warn("slack socket mode: event preparation failed", "event_id", payload.EventID, "error", err)
			continue
		}
		ack()
		if next != nil {
			c.adapter.background(next)
		}
	}
}
