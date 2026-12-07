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

// SignInAnswerer answers a muster sign-in as the person: Accept retries the
// call it was asked for with their accept, Decline with their decline.
// *muster.Client satisfies it.
type SignInAnswerer interface {
	Accept(ctx context.Context, bearer string, signIn *muster.SignIn) (muster.Result, error)
	Decline(ctx context.Context, bearer string, signIn *muster.SignIn) error
}

// elicitationContinuation is application state for retrying a call or resuming
// an A2A task after a URL elicitation. Done requests a retry; only the server
// determines whether the interaction at its URL completed successfully.
type elicitationContinuation struct {
	requestID string
	slackUser string // raw Slack user ID (U…) the prompt is for
	channel   string // Slack channel the prompt was posted in
	threadTS  string // thread root ("" for a channel-level prompt)
	// signIn is the sign-in muster asked the gateway's own call for: the
	// continuation accepts it, which runs the call again once the person
	// signed in. Nil for a task paused on a runtime's sign-in.
	signIn *muster.SignIn
	// review is the team review the prompt was posted for, when the sign-in
	// was needed to submit a decision: the continuation submits that decision
	// (an approval, or a denial with its reason) as the person.
	review   string
	decision teamReviewDecision
	// answer, set with review naming a decision, is the answer the sign-in
	// was needed for.
	answer *decisionAnswer
	// held, set for the prompt that answered a Session start muster asked a
	// sign-in for, is the message the start was for: the continuation runs it
	// as the thread's first turn.
	held *heldMessage
	// taskID names the A2A task awaiting this URL elicitation.
	taskID string
	// conversation, set for the prompt of a conversation reply muster asked
	// a sign-in for, is the conversation's ID and reply the reply: the
	// continuation accepts the sign-in, which delivers it.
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

// dropAfterDecline answers muster's sign-in with decline, then settles what
// the prompt held: a held Session start is not sent, and a decision or a team
// review loses the status line naming the person signing in.
func (a *Adapter) dropAfterDecline(ctx context.Context, entry elicitationContinuation, responseURL string) {
	if a.SignIns != nil && a.OBO != nil && entry.signIn != nil {
		if token, err := a.OBO.TokenFor(ctx, entry.slackUser); err != nil {
			a.Logger.Warn("slack: token to decline an elicitation unavailable", "user", entry.slackUser, "error", err)
		} else if err := a.SignIns.Decline(ctx, token, entry.signIn); err != nil {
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
		notice = signInContinuingNotice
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

// acceptSignIn accepts entry's sign-in as its person: muster waits for the
// sign-in, then runs the call it was asked for. ok is false when there was
// nothing to accept or the person's token or the call failed; the failure is
// logged.
func (a *Adapter) acceptSignIn(ctx context.Context, entry elicitationContinuation) (muster.Result, bool) {
	if a.SignIns == nil || a.OBO == nil || entry.signIn == nil {
		return muster.Result{}, false
	}
	token, err := a.OBO.TokenFor(ctx, entry.slackUser)
	if err != nil {
		a.Logger.Warn("slack: token to accept an elicitation unavailable", "user", entry.slackUser, "error", err)
		return muster.Result{}, false
	}
	res, err := a.SignIns.Accept(ctx, token, entry.signIn)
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
// or refreshes them with a new prompt. When the accept ran the start, the
// person's other threads waiting on a Session start retry theirs
// (retryHeldStartsOf).
func (a *Adapter) resumeHeldStart(ctx context.Context, entry elicitationContinuation) {
	res, ok := a.acceptSignIn(ctx, entry)
	switch {
	case ok && res.SignIn == nil && res.IsError:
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
	case ok && res.SignIn != nil:
		// Still asked (an approval not decided yet): the person gets the
		// prompt again for the elicitation muster answered the retry with.
		// A replay would only call the start again to be asked the same.
		a.promptSessionConnect(ctx, entry.held.Msg, entry.held.SlackChannel, entry.slackUser, "", false, &pkga2a.ConnectRequiredError{SignIn: res.SignIn})
		return
	case ok:
		a.settleSessionConnect(ctx, entry.channel, entry.slackUser, entry.threadTS, sessionConnectDelivered)
		a.background(func(ctx context.Context) {
			a.retryHeldStartsOf(ctx, entry.slackUser, slackThreadKey(entry.channel, entry.threadTS))
		})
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
	if entry.requestID == "" || entry.requestID != task.Prompt.RequestID || entry.elicitationID != task.Prompt.SignIn.ElicitationID {
		a.Logger.Info("slack: Done for a superseded URL elicitation", "thread", entry.threadTS, "task", entry.taskID)
		return
	}
	msg := channels.InboundMessage{
		Channel:   ChannelName,
		ChannelID: entry.channel,
		ThreadID:  entry.threadTS,
		Text:      signInResumeText,
		SenderID:  entry.slackUser,
		TaskID:    task.TaskID,
		Decision:  &channels.HitlDecision{Type: channels.DecisionApprove, RequestID: entry.requestID},
	}
	if err := a.replayDispatch(ctx, msg, entry.channel); err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Log(ctx, failureLogLevel(err), "slack: resume after Done failed", "user", entry.slackUser, "thread", entry.threadTS, "failure_class", channels.ClassifyFailure(err), "error", err)
		a.postReplayFailureNote(ctx, entry.channel, entry.threadTS, err)
	}
}
