package slack

import (
	"context"
	"fmt"
	"time"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// sessionConnectSurfaces is where a Session start's Connect prompt put its
// button so the person finds it, per (user, thread): in a channel thread the
// waiting line everyone sees and the card in the person's DM, in a DM
// conversation the latest card, a message of the conversation. A re-issued
// prompt refreshes the line and the DM card in place, and the settled
// prompt outcome rewrites them. Kept in the thread's row for heldTTL, the lifetime
// of a parked message, so whichever replica settles the prompt finds them:
// the link's own expiry only ends its click's continuation.
type sessionConnectSurfaces struct {
	Channel  string `json:"channel"` // the thread's channel
	ThreadTS string `json:"thread_ts"`
	LineTS   string `json:"line_ts,omitempty"` // the waiting line in the thread; "" when none was posted
	DMed     bool   `json:"dmed,omitempty"`    // the line says the DM holds the card
	// CardChannel and CardTS address the card: the DM card of a channel
	// prompt, or the latest message of a DM conversation; "" when none was
	// posted.
	CardChannel string `json:"card_channel,omitempty"`
	CardTS      string `json:"card_ts,omitempty"`
	// PromptIDs are the prompts' IDs, each prompt holding the message of its
	// turn: marked answered once the prompt is settled, so a stale button
	// runs no message twice.
	PromptIDs []string  `json:"prompt_ids,omitempty"`
	StoredAt  time.Time `json:"stored_at"`
}

func (a *Adapter) lockSessionConnect(ctx context.Context, channelID, threadID string) (context.Context, context.CancelFunc, error) {
	return a.lockPromptPresentation(ctx, "session-connect:"+slackThreadKey(channelID, threadID).String())
}

// latestPromptID is the id of the latest prompt, "" when none was
// minted: every surface's link button carries it, so the person's click on any
// of them continues the start.
func (s sessionConnectSurfaces) latestPromptID() string {
	if len(s.PromptIDs) == 0 {
		return ""
	}
	return s.PromptIDs[len(s.PromptIDs)-1]
}

// live reports whether s is younger than heldTTL.
func (s sessionConnectSurfaces) live(now time.Time) bool {
	return now.Sub(s.StoredAt) <= heldTTL
}

// sessionConnectFor returns the live surfaces of (slackUser, threadID). A row
// that cannot be read has none: the prompt then posts afresh.
func (a *Adapter) sessionConnectFor(ctx context.Context, slackChannel, slackUser, threadID string) (sessionConnectSurfaces, bool) {
	h, err := a.readHeld(ctx, slackChannel, threadID)
	if err != nil {
		a.Logger.Warn("slack: session connect surfaces unavailable", "thread", threadID, "error", err)
		return sessionConnectSurfaces{}, false
	}
	s, ok := h.SessionConnects[slackUser]
	if !ok || !s.live(time.Now()) {
		return sessionConnectSurfaces{}, false
	}
	return s, true
}

// recordSessionConnect keeps the surfaces of (slackUser, threadID) in the
// thread's row.
func (a *Adapter) recordSessionConnect(ctx context.Context, slackChannel, slackUser, threadID string, s sessionConnectSurfaces) {
	s.StoredAt = time.Now()
	err := a.updateHeld(ctx, slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		if h.SessionConnects == nil {
			h.SessionConnects = make(map[string]sessionConnectSurfaces)
		}
		h.SessionConnects[slackUser] = s
		return true
	})
	if err != nil {
		// The prompt is posted and its continuation stored: Done and the
		// return still work. Only a later settlement cannot rewrite these
		// surfaces, so the person is not asked to try again.
		a.Logger.Warn("slack: session connect surfaces not kept", "thread", threadID, "error", err)
	}
}

// takeSessionConnect returns and forgets the surfaces of (slackUser,
// threadID) in one write, so the settled prompt rewrites them once, on
// whichever replica settles it, and a later prompt in the thread starts
// afresh.
func (a *Adapter) takeSessionConnect(ctx context.Context, slackChannel, slackUser, threadID string) (sessionConnectSurfaces, bool) {
	var taken sessionConnectSurfaces
	var ok bool
	err := a.updateHeld(ctx, slackChannel, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		taken, ok = sessionConnectSurfaces{}, false
		s, found := h.SessionConnects[slackUser]
		if !found {
			return false
		}
		delete(h.SessionConnects, slackUser)
		taken, ok = s, s.live(time.Now())
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: session connect surfaces not taken", "thread", threadID, "error", err)
		return sessionConnectSurfaces{}, false
	}
	return taken, ok
}

// retryHeldStartsOf retries the Session start of every other thread where
// slackUser waits behind an elicitation prompt, once the start of the thread
// at settled went through behind its own prompt: after Done or muster's return
// accepted it, or on the person's next turn there. muster's URL elicitations
// are per call, but what they ask for (a sign-in to a server) is often the
// person's, not the thread's, and only muster knows which: each thread's held
// message runs as a new call, which muster runs, settling the thread's
// surfaces as the person's next turn does, or answers with an elicitation,
// which prompts there again. The other thread's elicitation is not accepted:
// the person did not answer it. A thread's latest prompt is marked answered
// first, so its own Done, on any replica, runs the message no second time; its
// earlier prompts are marked answered with it. Threads are found by reading
// every live row, as an account link does: the person, not the thread, is
// what they share.
func (a *Adapter) retryHeldStartsOf(ctx context.Context, slackUser string, settled store.Key) {
	if a.gw == nil {
		return
	}
	listCtx, cancel := context.WithTimeout(ctx, recoverListTimeout)
	rows, err := a.gw.ThreadRecords(listCtx, ChannelName)
	cancel()
	if err != nil {
		a.Logger.Warn("slack: other held Session starts not read", "user", slackUser, "error", err)
		return
	}
	now := time.Now()
	for _, row := range rows {
		if row.Key == settled || len(row.Entry.Held) == 0 {
			continue
		}
		s, ok := a.heldOf(row.Key.ThreadID, row.Entry.Held).SessionConnects[slackUser]
		if !ok || !s.live(now) {
			continue
		}
		entry, ok := a.answerPrompt(ctx, s.latestPromptID(), func(p store.ElicitationPromptRecord, e elicitationContinuation) bool {
			return p.UserID == slackUser && e.held != nil
		})
		if !ok {
			continue
		}
		a.invalidatePrompts(ctx, s.PromptIDs[:len(s.PromptIDs)-1])
		a.Logger.Info("slack: held Session start retried after another thread's start went through", "record", "session_connect_retried", "user", slackUser, "thread", row.Key.ThreadID, "settled_thread", settled.ThreadID)
		a.background(func(ctx context.Context) { a.runHeldStart(ctx, entry) })
	}
}

// promptSessionConnect holds msg behind a URL elicitation for a Session start.
// Open only navigates to the server's page; Done or the browser return requests
// a retry. The saved SenderID is the raw Slack user, so replay can admit it again.
//
// The URL belongs to one person. Channel threads get a private ephemeral and
// DM card plus a shared waiting line without the URL. DM conversations use
// ordinary messages, which also render in Slack's assistant pane. Presentation
// updates share a lock with settlement across replicas.
//
// asOwner keeps an owner's URL from a collaborator whose turn needs that
// owner's Session; the collaborator receives a note naming the owner instead.
func (a *Adapter) promptSessionConnect(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser, owner string, asOwner bool, challenge *pkga2a.ConnectRequiredError) {
	a.Logger.Info("slack: session start waits for the person at muster's link",
		"record", "session_connect_required",
		"agent", msg.AgentRef,
		"slack_user", slackUser,
		"owner", owner,
		"channel_id", msg.ChannelID,
		"thread_id", msg.ThreadID,
	)
	client := a.apiClient()
	if asOwner {
		text := fmt.Sprintf(sessionConnectOwnerNote, owner)
		if err := client.postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, text); err != nil {
			a.Logger.Warn("slack: post session connect note failed", "thread", msg.ThreadID, "error", err)
		}
		return
	}
	elicitation := challenge.URLElicitation
	lockedCtx, release, err := a.lockSessionConnect(ctx, msg.ChannelID, msg.ThreadID)
	if err != nil {
		a.Logger.Warn("slack: session connect presentation unavailable", "thread", msg.ThreadID, "error", err)
		a.tellPromptUnavailable(ctx, slackChannel, slackUser, msg.ThreadID)
		return
	}
	defer release()
	ctx = lockedCtx
	surfaces, _ := a.sessionConnectFor(ctx, msg.ChannelID, slackUser, msg.ThreadID)
	surfaces.Channel, surfaces.ThreadTS = slackChannel, msg.ThreadID
	held := heldMessageOf(msg, slackChannel, time.Now())
	promptID, link, err := a.mintPrompt(ctx, elicitationContinuation{slackUser: slackUser, channel: slackChannel, threadTS: msg.ThreadID, elicitation: elicitation, held: &held}, elicitation.URL)
	if err != nil {
		a.Logger.Warn("slack: post session connect prompt failed", "thread", msg.ThreadID, "error", err)
		a.tellPromptUnavailable(ctx, slackChannel, slackUser, msg.ThreadID)
		return
	}
	surfaces.PromptIDs = append(surfaces.PromptIDs, promptID)
	text := elicitationPromptText(elicitation.Message, fmt.Sprintf(sessionConnectNote, elicitationAskedLead), link, sessionConnectTail)

	if isDMChannelID(slackChannel) {
		ts, err := client.postConnectPromptMessage(ctx, slackChannel, msg.ThreadID, text, link, promptID)
		if err != nil {
			a.Logger.Warn("slack: post session connect prompt failed", "thread", msg.ThreadID, "error", err)
			a.recordSessionConnect(ctx, msg.ChannelID, slackUser, msg.ThreadID, surfaces)
			return
		}
		// The earlier card loses its button only once the new one is there.
		if surfaces.CardTS != "" {
			if err := client.chatUpdate(ctx, surfaces.CardChannel, surfaces.CardTS, sessionConnectSupersededNote, []any{sectionBlock(sessionConnectSupersededNote)}); err != nil {
				a.Logger.Warn("slack: retire earlier session connect card failed", "thread", msg.ThreadID, "error", err)
			}
		}
		surfaces.CardChannel, surfaces.CardTS = slackChannel, ts
		a.recordSessionConnect(ctx, msg.ChannelID, slackUser, msg.ThreadID, surfaces)
		return
	}

	origin := a.signInOrigin(ctx, client, slackChannel, msg.ThreadID)
	dmed := a.sendSessionConnectDM(ctx, client, &surfaces, slackUser, origin, text, link)
	a.ensureSessionConnectLine(ctx, client, &surfaces, slackUser, dmed)
	a.recordSessionConnect(ctx, msg.ChannelID, slackUser, msg.ThreadID, surfaces)
	if err := client.postConnectPrompt(ctx, slackChannel, msg.ThreadID, slackUser, text, link, promptID); err != nil {
		a.Logger.Warn("slack: post session connect prompt failed", "thread", msg.ThreadID, "error", err)
	}
}

// sendSessionConnectDM puts the Connect card into slackUser's DM, led by
// origin, and reports whether it is there. A card already there for this
// (user, thread) is refreshed to the new button in place, so the DM holds one
// live card however often the prompt is re-issued; one that cannot be
// refreshed is replaced. A failure costs only the DM: the ephemeral still
// goes out, and the line does not point at a DM that is not there.
func (a *Adapter) sendSessionConnectDM(ctx context.Context, client *slackAPIClient, s *sessionConnectSurfaces, slackUser, origin, text, link string) bool {
	if s.CardTS != "" {
		err := client.updateConnectPrompt(ctx, s.CardChannel, s.CardTS, origin, text, link, s.latestPromptID())
		if err == nil {
			return true
		}
		a.Logger.Warn("slack: refresh session connect DM failed, posting a new one", "user", slackUser, "thread", s.ThreadTS, "error", err)
	}
	channel, ts, err := client.postConnectPromptDM(ctx, slackUser, origin, text, link, s.latestPromptID())
	if err != nil {
		a.Logger.Warn("slack: post session connect DM failed", "user", slackUser, "thread", s.ThreadTS, "error", err)
		s.CardChannel, s.CardTS = "", ""
		return false
	}
	s.CardChannel, s.CardTS = channel, ts
	return true
}

// ensureSessionConnectLine posts the thread's waiting line, or rewrites the
// one there when whether the DM holds the card changed. The line carries no
// link: that is the person's alone.
func (a *Adapter) ensureSessionConnectLine(ctx context.Context, client *slackAPIClient, s *sessionConnectSurfaces, slackUser string, dmed bool) {
	if s.LineTS != "" && s.DMed == dmed {
		return
	}
	text := fmt.Sprintf(sessionConnectWaitingFormat, slackUser)
	if dmed {
		text += sessionConnectWaitingDMHint
	}
	if s.LineTS == "" {
		ts, err := client.postContextMessage(ctx, s.Channel, s.ThreadTS, text)
		if err != nil {
			a.Logger.Warn("slack: post session connect line failed", "thread", s.ThreadTS, "error", err)
			return
		}
		s.LineTS, s.DMed = ts, dmed
		return
	}
	if err := client.chatUpdate(ctx, s.Channel, s.LineTS, text, []any{contextBlock(text)}); err != nil {
		a.Logger.Warn("slack: rewrite session connect line failed", "thread", s.ThreadTS, "error", err)
		return
	}
	s.DMed = dmed
}

// sessionConnectOutcome is how a Session start's sign-in prompt settled.
type sessionConnectOutcome int

const (
	// sessionConnectDelivered: the prompt's own click continued, and the
	// held message runs.
	sessionConnectDelivered sessionConnectOutcome = iota
	// sessionConnectSignedIn: the person's next turn found them signed in;
	// the held message stays unsent.
	sessionConnectSignedIn
	// sessionConnectDeclined: the person chose Not now; the held message is
	// dropped.
	sessionConnectDeclined
)

// settleSessionConnect rewrites the surfaces of the prompt (slackUser,
// threadID) got once it settled: the waiting line to who signed in or did
// not, the card to the outcome. Called by the continuation of the prompt's
// own click, which then runs the held message, by its Not now, and by the
// person's next turn in the thread that starts its Session, however they
// signed in (another thread's prompt, another muster client), when the held
// message stays unsent and the card must not say otherwise. The prompts are
// marked answered with the surfaces, so a stale button runs no held message
// after the fact. The ephemeral is replaced through its click's response_url
// by the continuation. A prompt whose Session start went through (delivered or
// signed in) retries the person's other held starts (retryHeldStartsOf).
func (a *Adapter) settleSessionConnect(ctx context.Context, slackChannel, slackUser, threadID string, outcome sessionConnectOutcome) {
	line, card := sessionConnectConnectedFormat, sessionConnectCardConnected
	switch outcome {
	case sessionConnectDelivered:
		card = sessionConnectCardDone
	case sessionConnectDeclined:
		line, card = sessionConnectDeclinedFormat, connectorDeclinedNotice
	}
	if !a.settleSessionConnectAs(ctx, slackChannel, slackUser, threadID, fmt.Sprintf(line, slackUser), card) || outcome == sessionConnectDeclined {
		return
	}
	settled := slackThreadKey(slackChannel, threadID)
	a.background(func(ctx context.Context) { a.retryHeldStartsOf(ctx, slackUser, settled) })
}

// settleSessionConnectAs is settleSessionConnect with the line and the card
// rewritten to line and card. It reports whether (slackUser, threadID) had
// live surfaces to settle.
func (a *Adapter) settleSessionConnectAs(ctx context.Context, slackChannel, slackUser, threadID, line, card string) bool {
	ctx, release, err := a.lockSessionConnect(ctx, slackChannel, threadID)
	if err != nil {
		a.Logger.Warn("slack: session connect settlement unavailable", "thread", threadID, "error", err)
		return false
	}
	defer release()
	s, ok := a.takeSessionConnect(ctx, slackChannel, slackUser, threadID)
	if !ok {
		return false
	}
	a.invalidatePrompts(ctx, s.PromptIDs)
	client := a.apiClient()
	if s.LineTS != "" {
		text := line
		if err := client.chatUpdate(ctx, s.Channel, s.LineTS, text, []any{contextBlock(text)}); err != nil {
			a.Logger.Warn("slack: rewrite session connect line failed", "thread", s.ThreadTS, "error", err)
		}
	}
	if s.CardTS != "" {
		text := card
		if err := client.chatUpdate(ctx, s.CardChannel, s.CardTS, text, []any{sectionBlock(text)}); err != nil {
			a.Logger.Warn("slack: rewrite session connect card failed", "thread", s.ThreadTS, "error", err)
		}
	}
	return true
}

// postConnectPromptMessage posts a Connect prompt as a message of the
// conversation, in threadID when set, and returns its ts.
func (c *slackAPIClient) postConnectPromptMessage(ctx context.Context, channel, threadID, text, link, connectValue string) (string, error) {
	return c.postBlocks(ctx, channel, threadID, text, connectPromptBlocks(text, elicitationOpenButtonLabel(link), link, connectValue, true, c.authorizeAll))
}

// postConnectPromptDM posts a Connect prompt's card to user's DM, led by
// origin, where it waits for a Slack client that was closed when the
// ephemeral went out. The DM is addressed by user ID, so the D… conversation
// Slack put it in comes back with its ts for the rewrites.
func (c *slackAPIClient) postConnectPromptDM(ctx context.Context, user, origin, text, link, connectValue string) (channel, ts string, err error) {
	blocks := append([]any{contextBlock(origin)}, connectPromptBlocks(text, elicitationOpenButtonLabel(link), link, connectValue, true, c.authorizeAll)...)
	resp, err := c.postJSONResponse(ctx, methodChatPostMessage, map[string]any{paramChannel: user, paramText: text, paramBlocks: blocks})
	if err != nil {
		return "", "", err
	}
	if resp.Channel == "" {
		resp.Channel = user
	}
	return resp.Channel, resp.Ts, nil
}

// updateConnectPrompt rewrites the Connect card at (channel, ts) to a fresh
// button, led by origin when there is one.
func (c *slackAPIClient) updateConnectPrompt(ctx context.Context, channel, ts, origin, text, link, connectValue string) error {
	blocks := connectPromptBlocks(text, elicitationOpenButtonLabel(link), link, connectValue, true, c.authorizeAll)
	if origin != "" {
		blocks = append([]any{contextBlock(origin)}, blocks...)
	}
	return c.chatUpdate(ctx, channel, ts, text, blocks)
}
