package slack

import (
	"context"
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/muster"
)

// URLElicitationAnswerer answers muster's URL mode elicitations as the person.
// *muster.Client satisfies it.
type URLElicitationAnswerer interface {
	Accept(ctx context.Context, bearer string, elicitation *muster.URLElicitation) (muster.Result, error)
	Decline(ctx context.Context, bearer string, elicitation *muster.URLElicitation) error
}

// elicitationContinuation is application state for retrying a call or resuming
// an A2A task after a URL elicitation. Done requests a retry; only the server
// determines whether the interaction at its URL completed successfully.
type elicitationContinuation struct {
	requestID string
	slackUser string // raw Slack user ID (U…) the prompt is for
	channel   string // Slack channel the prompt was posted in
	threadTS  string // thread root ("" for a channel-level prompt)
	// elicitation retains the gateway's own call for retry. Nil when the
	// runtime owns the call and its paused A2A task must be resumed instead.
	elicitation *muster.URLElicitation
	// review names the team review whose decision awaits this elicitation.
	review   string
	decision teamReviewDecision
	// answer is the decision answer awaiting this elicitation.
	answer *decisionAnswer
	// held is the first message awaiting a Session start.
	held *heldMessage
	// taskID names the A2A task awaiting this URL elicitation.
	taskID string
	// conversation and reply identify the reply awaiting this elicitation.
	conversation string
	reply        conversationReply
	// elicitationID is the elicitation's id, which muster appends to the
	// return after an approval; empty when it gave none.
	elicitationID string
}

// randomToken is 128 random bits, URL-safe.
func randomToken() string {
	raw := make([]byte, 16)
	// crypto/rand.Read never returns an error (Go 1.24+).
	_, _ = rand.Read(raw)
	return base64.RawURLEncoding.EncodeToString(raw)
}

// tellDeadPrompt answers a Done or Not now click that continued nothing with
// why: an ephemeral prompt is rewritten to the notice through the click's
// response_url, any other prompt (a card, a real message) gets it as an
// ephemeral note under it, the card left alone.
func (a *Adapter) tellDeadPrompt(ctx context.Context, click promptClick) {
	notice := a.deadPromptNotice(ctx, click.slackUser, click.promptID)
	if notice == "" || click.responseURL == "" {
		return
	}
	var err error
	if click.ephemeral {
		err = respondURL(ctx, click.responseURL, click.threadTS, notice)
	} else {
		err = respondEphemeralNote(ctx, click.responseURL, click.threadTS, notice)
	}
	if err != nil {
		a.Logger.Warn("slack: tell a dead prompt click failed", "user", click.slackUser, "error", err)
	}
}

// promptClick is a click on a URL elicitation prompt's Done or Not now.
type promptClick struct {
	slackUser, promptID string
	// responseURL is the click's response_url; ephemeral says whether the
	// prompt is an ephemeral message, rewritten through it, or a card, a real
	// message its own flow rewrites; threadTS is the prompt's thread.
	responseURL string
	ephemeral   bool
	threadTS    string
}

// continuationURL is the response_url the continuation rewrites the prompt
// through: an ephemeral's only.
func (c promptClick) continuationURL() string {
	if !c.ephemeral {
		return ""
	}
	return c.responseURL
}

// handleConnectorDecline is a click on a Connect prompt's Not now: the person
// will not open the link. The first click of the person the prompt is for
// declines the elicitation to muster and drops what the prompt holds; any
// other continues nothing and says why (tellDeadPrompt).
func (a *Adapter) handleConnectorDecline(ctx context.Context, click promptClick) {
	a.background(func(ctx context.Context) {
		entry, ok := a.takePromptAnswer(ctx, click.slackUser, click.promptID)
		if !ok {
			a.tellDeadPrompt(ctx, click)
			return
		}
		a.dropAfterDecline(ctx, entry, click.continuationURL())
	})
}

// dropAfterDecline declines muster's elicitation and settles its continuation.
func (a *Adapter) dropAfterDecline(ctx context.Context, entry elicitationContinuation, responseURL string) {
	if a.URLElicitations != nil && a.OBO != nil && entry.elicitation != nil {
		if token, err := a.OBO.TokenFor(ctx, entry.slackUser); err != nil {
			a.Logger.Warn("slack: token to decline an elicitation unavailable", "user", entry.slackUser, "error", err)
		} else if err := a.URLElicitations.Decline(ctx, token, entry.elicitation); err != nil {
			a.Logger.Warn("slack: decline elicitation failed", "user", entry.slackUser, "thread", entry.threadTS, "error", err)
		}
	}
	switch {
	case entry.held != nil:
		a.settleSessionConnect(ctx, entry.channel, entry.slackUser, entry.threadTS, sessionConnectDeclined)
	case entry.answer != nil:
		if rv, ok := a.decisionFor(ctx, entry.review, entry.slackUser); ok {
			a.showDecisionStatus(ctx, rv, "")
		}
	case entry.review != "":
		if rv, found, err := a.reviews().GetReview(ctx, entry.review); err == nil && found {
			a.showTeamReviewStatus(ctx, rv, "")
		}
	}
	a.Logger.Info("slack: elicitation declined", "record", "connector_declined", "user", entry.slackUser, "thread", entry.threadTS, "review", entry.review)
	if responseURL != "" {
		if err := respondURL(ctx, responseURL, entry.threadTS, connectorDeclinedNotice); err != nil {
			a.Logger.Warn("slack: rewrite connect prompt after decline failed", "thread", entry.threadTS, "error", err)
		}
	}
}

// continueAfterElicitation runs what a URL elicitation prompt holds once its
// person is done at the link (Done, or muster's return). The prompt is
// replaced at once, since Done says nothing of the outcome: each continuation
// reports it on its own surface, from muster's answer to the retried call. A
// runtime's elicitation resumes its paused task with accept: the runtime
// retries its own call. The gateway's own call is accepted: muster runs it
// when what it asked for is done (a sign-in it waits for, an approval it
// matches) or asks again. Blocking, so it runs on the adapter lifecycle
// context via background.
func (a *Adapter) continueAfterElicitation(ctx context.Context, entry elicitationContinuation, responseURL string) {
	notice := connectorContinuingNotice
	if entry.taskID != "" {
		notice = elicitationContinuingNotice
	}
	if responseURL != "" {
		if err := respondURL(ctx, responseURL, entry.threadTS, notice); err != nil {
			a.Logger.Warn("slack: rewrite connect prompt after Done failed", "thread", entry.threadTS, "error", err)
		}
	}
	switch {
	case entry.taskID != "":
		a.resumeElicitationTask(ctx, entry)
	case entry.conversation != "":
		a.resumeConversationReply(ctx, entry)
	case entry.answer != nil:
		a.resumeDecisionAnswer(ctx, entry)
	case entry.review != "":
		a.resumeTeamReviewDecision(ctx, entry)
	case entry.held != nil:
		a.resumeHeldStart(ctx, entry)
	}
}

// acceptURLElicitation retries the saved call as the person with their accept.
// ok is false when no call can be retried or the attempt failed.
func (a *Adapter) acceptURLElicitation(ctx context.Context, entry elicitationContinuation) (muster.Result, bool) {
	if a.URLElicitations == nil || a.OBO == nil || entry.elicitation == nil {
		return muster.Result{}, false
	}
	token, err := a.OBO.TokenFor(ctx, entry.slackUser)
	if err != nil {
		a.Logger.Warn("slack: token to accept an elicitation unavailable", "user", entry.slackUser, "error", err)
		return muster.Result{}, false
	}
	res, err := a.URLElicitations.Accept(ctx, token, entry.elicitation)
	if err != nil {
		a.Logger.Warn("slack: accept elicitation failed", "user", entry.slackUser, "thread", entry.threadTS, "error", err)
		return muster.Result{}, false
	}
	return res, true
}

// resumeHeldStart accepts the URL elicitation a Session start was asked for
// (muster waits for a sign-in, matches an approval), then runs the held
// message as the thread's first turn. When the accept ran the start, the
// surfaces settle as delivered and the replayed start gets the accepted
// start's answer from the muster client instead of asking again
// (muster.Client.CallIdempotent; agent-manager's start is idempotent per
// request id). One muster still asks for (an approval not decided yet) gets
// the prompt again, not a replay. One muster refused (a declined or expired
// approval) settles them as not sent, with muster's words, and the held
// message is dropped. When the accept failed, the replayed start settles them
// or refreshes them with a new prompt.
func (a *Adapter) resumeHeldStart(ctx context.Context, entry elicitationContinuation) {
	res, ok := a.acceptURLElicitation(ctx, entry)
	switch {
	case ok && res.URLElicitation == nil && res.IsError:
		a.Logger.Info("slack: session start refused after Done", "record", "session_connect_refused", "user", entry.slackUser, "thread", entry.threadTS, "reason", res.Text)
		reason := "muster refused it"
		if res.Text != "" {
			reason = truncateRunes(escapeMrkdwn(res.Text), teamReviewReasonMax)
		}
		card := fmt.Sprintf(sessionConnectCardRefused, reason)
		a.settleSessionConnectAs(ctx, entry.channel, entry.slackUser, entry.threadTS, fmt.Sprintf(sessionConnectRefusedFormat, entry.slackUser), card)
		if err := a.apiClient().postEphemeralText(ctx, entry.channel, entry.slackUser, entry.threadTS, card); err != nil {
			a.Logger.Warn("slack: session start refusal note failed", "thread", entry.threadTS, "error", err)
		}
		return
	case ok && res.URLElicitation != nil:
		// Still asked (an approval not decided yet): the person gets the
		// prompt again for the elicitation muster answered the retry with.
		// A replay would only call the start again to be asked the same.
		a.promptSessionConnect(ctx, entry.held.Msg, entry.held.SlackChannel, entry.slackUser, "", false, &pkga2a.ConnectRequiredError{URLElicitation: res.URLElicitation})
		return
	case ok:
		a.settleSessionConnect(ctx, entry.channel, entry.slackUser, entry.threadTS, sessionConnectDelivered)
	}
	a.runHeldStart(ctx, entry)
}

// runHeldStart runs the message entry held as the person in its thread; a
// failure is logged and told in the thread.
func (a *Adapter) runHeldStart(ctx context.Context, entry elicitationContinuation) {
	if err := a.replayDispatch(ctx, entry.held.Msg, entry.held.SlackChannel); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Log(ctx, failureLogLevel(err), "slack: held message after Done failed", "user", entry.slackUser, "thread", entry.threadTS, "failure_class", channels.ClassifyFailure(err), "error", err)
		a.postReplayFailureNote(ctx, entry.held.SlackChannel, entry.threadTS, err)
	}
}

// resumeElicitationTask accepts only the URL elicitation the A2A task still awaits.
func (a *Adapter) resumeElicitationTask(ctx context.Context, entry elicitationContinuation) {
	task, err := a.interruptedOnURLElicitation(ctx, entry.channel, entry.threadTS, entry.taskID)
	if err != nil {
		a.Logger.Warn("slack: URL elicitation state unavailable, accept not sent", "thread", entry.threadTS, "error", err)
		a.postResumeFailureNote(ctx, a.apiClient(), entry.channel, entry.threadTS, err)
		return
	}
	if task == nil {
		a.Logger.Info("slack: Done for a task no longer paused on it", "user", entry.slackUser, "thread", entry.threadTS, "task", entry.taskID)
		return
	}
	if entry.requestID == "" || entry.requestID != task.Prompt.RequestID || entry.elicitationID != task.Prompt.URLElicitation.ElicitationID {
		a.Logger.Info("slack: Done for a superseded URL elicitation", "thread", entry.threadTS, "task", entry.taskID)
		return
	}
	msg := channels.InboundMessage{
		Channel:   ChannelName,
		ChannelID: entry.channel,
		ThreadID:  entry.threadTS,
		Text:      elicitationResumeText,
		SenderID:  entry.slackUser,
		TaskID:    task.TaskID,
		Decision:  &channels.HitlDecision{Type: channels.DecisionApprove, RequestID: entry.requestID},
	}
	if err := a.replayDispatch(ctx, msg, entry.channel); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Log(ctx, failureLogLevel(err), "slack: resume after Done failed", "user", entry.slackUser, "thread", entry.threadTS, "failure_class", channels.ClassifyFailure(err), "error", err)
		a.postReplayFailureNote(ctx, entry.channel, entry.threadTS, err)
	}
}
