package slack

import (
	"context"
	"errors"
	"fmt"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// turnHooks are the per-entrypoint notification hooks of runTurn, the shared
// tail of a Slack turn. Every field is optional (nil = nothing).
type turnHooks struct {
	// onIdentityResolved runs once the sender's email is resolved and the
	// turn's forwarded identity is final, so it may look up the Session under
	// the identity the turn will run as (the binding reconcile behind the
	// starting-fresh notice).
	onIdentityResolved func(msg channels.InboundMessage)
	// onFailure posts the user-visible note when the send fails with err: the
	// turn dies before any streamed reply, so silence reads as success. Not
	// called for a corrupt-session failure, where the recovery notice speaks
	// instead (a "retry" invitation would retry into the deleted session).
	onFailure func(err error)
}

// runTurn requires the thread's slot and the sender's credentials. A taken
// pending task is restored if dispatch fails before streaming begins.
func (a *Adapter) runTurn(ctx context.Context, msg channels.InboundMessage, slackChannel, triggerTS, initiator string, task *interruptedTask, agentSource string, hooks turnHooks) (err error) {
	ctx, done := a.registerTurn(ctx, msg.ChannelID, msg.ThreadID)
	defer done()
	if ctx.Err() != nil {
		if task != nil {
			_ = a.storeInterruptedTask(ctx, msg.ThreadID, task)
		}
		return ctx.Err()
	}
	slackUser := msg.SenderID
	admitted := msg

	// Session cleanup requires the resolved creator credentials and invalidates
	// any pending task in the deleted session.
	defer func() {
		if !isCorruptSessionErr(err) {
			return
		}
		a.dropInterruptedTask(ctx, msg.ChannelID, msg.ThreadID)
		a.recoverCorruptSession(ctx, msg, slackChannel)
	}()

	// A turn on a Session that is not the sender's is refused outright when
	// it works in a workspace the sender cannot read; the taken task stays for
	// its owner to resume. A Session the controller refuses to share is
	// refused when the turn asks for its share.
	if handled, workspaceErr := a.refuseCollaboratorWorkspace(ctx, msg, slackChannel, slackUser); handled {
		if task != nil {
			_ = a.storeInterruptedTask(ctx, msg.ThreadID, task)
		}
		return workspaceErr
	}

	a.resolveSenderEmail(ctx, &msg)

	a.applySessionOwner(ctx, &msg, msg.ThreadID, slackUser)
	// Should the gateway restart mid-turn, the next process delivers the result
	// under the sender's identity, reacting on the triggering message.
	msg.Recovery = recoveryData(slackUser, triggerTS)

	if hooks.onIdentityResolved != nil {
		hooks.onIdentityResolved(msg)
	}

	// A failure between the take and a running stream would otherwise strand the
	// paused A2A task (the take deleted the only handle to it); put it back so a
	// retry or button click can still resume it.
	restoreTask := func() {
		if task != nil {
			_ = a.storeInterruptedTask(ctx, msg.ThreadID, task)
		}
	}

	a.logTurnDispatch(ctx, msg, slackUser, task != nil, agentSource)

	deltas, err := a.gw.SendCompletion(ctx, msg)
	if errors.Is(err, channels.ErrNoPendingPrompt) {
		// Not a failure: the prompt was answered elsewhere (another surface on
		// the same task), so this answer has nothing to resume and the taken
		// task stays dropped.
		a.completeTurn(ctx, msg, slackUser, channels.OutcomePromptAnswered, err)
		if _, perr := a.apiClient().postNote(ctx, slackChannel, promptAnsweredElsewhereNote, msg.ThreadID); perr != nil {
			a.Logger.Warn("slack: post answered-elsewhere note failed", "thread", msg.ThreadID, "error", perr)
		}
		return nil
	}
	if err != nil {
		restoreTask()
		// Not a failure: the person is signed in, and a muster server the
		// Session start goes through waits for their consent. The message is
		// held behind the Connect prompt, which runs it once they have.
		var connect *pkga2a.ConnectRequiredError
		if errors.As(err, &connect) {
			a.completeTurn(ctx, msg, slackUser, channels.OutcomeConnectRequired, err)
			a.promptSessionConnect(ctx, admitted, slackChannel, slackUser, msg.OwnerID, msg.OwnerToken != "", connect)
			return nil
		}
		if hooks.onFailure != nil && !isCorruptSessionErr(err) {
			hooks.onFailure(err)
		}
		a.completeTurn(ctx, msg, slackUser, channels.ClassifyRefusal(err).Outcome(), err)
		return fmt.Errorf("slack: send completion: %w", err)
	}

	// A Session start that went through settles the thread's Connect prompt
	// surfaces, however the person connected. The card does not say the held
	// message is on its way: this turn is a new message, or the held one that
	// another thread's settled prompt retried (retryHeldStartsOf).
	a.settleSessionConnect(ctx, msg.ChannelID, slackUser, msg.ThreadID, sessionConnectSignedIn)

	// The turn context feeds the whole stream so a stop cancels the turn, and an
	// aborted consumer releases the producer goroutine. The branding client is
	// resolved under the turn's forwarded identity: the roster it reads is
	// served by the kagent controller as the person, never as the gateway.
	var carried channels.TurnUsage
	if task != nil {
		carried = task.Usage
	}
	return a.streamResponse(ctx, a.agentClient(pkga2a.WithForwardedToken(ctx, msg.BearerToken), msg.AgentRef), deltas, msg, slackUser, slackChannel, msg.ThreadID, triggerTS, initiator, carried, store.DeliveryProgress{}, approvedCalls(task, msg.Decision))
}

// approvedCalls returns the tool calls a decision approves, which run in the
// resumed turn: none for a fresh turn, a denial or an ask_user answer.
func approvedCalls(task *interruptedTask, decision *channels.HitlDecision) []channels.HitlTool {
	if task == nil || task.Prompt == nil || task.Prompt.IsAskUser() || decision == nil || decision.Type != channels.DecisionApprove {
		return nil
	}
	return task.Prompt.Tools
}
