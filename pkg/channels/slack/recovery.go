package slack

import (
	"context"
	"errors"
	"fmt"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/auth/musterlink"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// Channel-private recovery keys (InboundMessage.Recovery);
// the thread's Slack channel is the routing key's ChannelID already.
const (
	recoveryKeyUser    = "slack_user" // the Slack user whose identity the turn runs under
	recoveryKeyMessage = "message_ts" // the triggering message the progress reaction sits on
)

// recoveryData is what a later process needs to deliver the turn's result into
// its thread: whose token to mint and which message to react on. triggerTS is
// empty for a button resume, which then gets no reaction.
func recoveryData(slackUser, triggerTS string) map[string]string {
	data := map[string]string{recoveryKeyUser: slackUser}
	if triggerTS != "" {
		data[recoveryKeyMessage] = triggerTS
	}
	return data
}

// restartedNotice tells a thread that the gateway restarted while the agent
// was working on it. The wording promises a delivery only when the gateway can
// keep that promise: without a routing store that outlives the process, the
// turn is unreachable once this one exits.
const (
	restartedRecoveryNotice = "The gateway restarted while *%s* was working. The agent keeps going: its result is in the Dev Portal, and it is posted here when it is done."
	restartedNotice         = "The gateway restarted while *%s* was working. The agent keeps going and its result is in the Dev Portal, but it cannot be posted in this thread. Ask again if you need it here."
	// recoveryLostNote replaces the restart notice's promise when the controller
	// no longer has the task the previous process left running.
	recoveryLostNote = "The result of the turn that the restart interrupted could not be recovered. Ask again."
	// recoveryOnReplyNote replaces the promise when the start-up recovery gave
	// up on the turn (its user signed out, the platform unreachable for as
	// long as the turn may run): the record stays, and a reply delivers it.
	recoveryOnReplyNote = "The result of the turn that the restart interrupted could not be posted here automatically. Reply in this thread to get it."
)

func (a *Adapter) restartedNotice(ctx context.Context, agentRef string) string {
	// The note is mrkdwn, and the display name comes from an annotation.
	name := escapeMrkdwn(a.agentNameFor(ctx, agentRef))
	if a.gw.RecoversDeliveryAfterRestart() {
		return fmt.Sprintf(restartedRecoveryNotice, name)
	}
	return fmt.Sprintf(restartedNotice, name)
}

var (
	recoverRetryDelay = 10 * time.Second
	recoverRetryMax   = 2 * time.Minute
	recoverWindow     = maxTurnDuration
)

const (
	recoverListTimeout           = 15 * time.Second
	deliveryRecoveryScanInterval = 15 * time.Second
	deliveryRecoveryCooldown     = 2 * time.Minute
	// recoverLookupTimeout bounds the per-thread record lookup a reply makes
	// on the turn's critical path.
	recoverLookupTimeout = 3 * time.Second
)

func recoverBackoff() func(ctx context.Context) bool {
	deadline := time.Now().Add(recoverWindow)
	delay := recoverRetryDelay
	return func(ctx context.Context) bool {
		wait := min(delay, time.Until(deadline))
		if wait <= 0 {
			return false
		}
		delay = min(2*delay, recoverRetryMax)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(wait):
			return true
		}
	}
}

// recoverOutcome distinguishes settled delivery, deferred work and retryable failure.
type recoverOutcome int

const (
	recoverDone  recoverOutcome = iota // delivered, or nothing left to deliver
	recoverSkip                        // not this process's to deliver now (thread busy, user signed out)
	recoverRetry                       // failed for a reason that may clear
)

// Open starts restoration, delivery recovery and event consumption. Call once
// after Start and configuration, before serving event handlers.
func (a *Adapter) Open() {
	restored := make(chan struct{})
	a.heldRestored.Store(&restored)
	a.background(a.restoreHeld)
	a.background(a.recoverDeliveriesOnStartup)
	if a.Locker != nil {
		a.background(a.scanDeliveryRecovery)
	}
	if a.socketMode != nil {
		a.background(a.socketMode.run)
	}
}

func (a *Adapter) recoverDeliveriesOnStartup(ctx context.Context) {
	var turns []channels.TurnDeliveryRecord
	for again := recoverBackoff(); ; {
		lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
		list, err := a.gw.TurnDeliveryRecords(lctx, ChannelName)
		cancel()
		if err == nil {
			turns = list
			break
		}
		a.Logger.Warn("slack: pending delivery records unavailable", "error", err)
		if !again(ctx) {
			a.Logger.Warn("slack: startup delivery scan failed; recovery waits for the thread's next reply")
			return
		}
	}
	if len(turns) == 0 {
		return
	}
	a.Logger.Info("slack: recovering pending deliveries", "record", "turns_recover", "count", len(turns))
	for _, turn := range turns {
		a.background(func(ctx context.Context) { a.retryDeliveryRecovery(ctx, turn) })
	}
}

// retryDeliveryRecovery delivers one left-running turn, retrying a failure that may
// clear. A turn given up on stays recorded, and the thread is told that its
// next reply brings the result (dispatch's recoverDeliveryBeforeInput): the restart
// notice promised an automatic post this process could not make.
func (a *Adapter) retryDeliveryRecovery(ctx context.Context, turn channels.TurnDeliveryRecord) {
	for again := recoverBackoff(); ; {
		if !a.acquireThread(ctx, turn.Msg.ChannelID, turn.Msg.ThreadID) {
			return
		}
		outcome := a.deliverRecordedTurn(ctx, turn)
		a.releaseThread(turn.Msg.ChannelID, turn.Msg.ThreadID)
		switch {
		case outcome == recoverDone || ctx.Err() != nil:
			return
		case outcome == recoverSkip:
			a.postRecoveryOnReplyNote(ctx, turn)
			return
		case !again(ctx):
			if ctx.Err() != nil {
				return // shutting down: the next process takes the turn up
			}
			a.Logger.Warn("slack: delivery recovery exhausted; retry on the thread's next reply",
				"thread", turn.Msg.ThreadID, "task", turn.TaskID)
			a.postRecoveryOnReplyNote(ctx, turn)
			return
		}
	}
}

// postRecoveryOnReplyNote tells a thread whose left-running turn this process
// gave up on that a reply brings the result, correcting the restart notice's
// promise of an automatic post.
func (a *Adapter) postRecoveryOnReplyNote(ctx context.Context, turn channels.TurnDeliveryRecord) {
	client := a.agentClient(ctx, turn.Msg.AgentRef)
	a.postTerminalNote(ctx, client, turn.Msg.ChannelID, turn.Msg.ThreadID, recoveryOnReplyNote)
}

// recoverDeliveryBeforeInput delivers the result of a turn a previous process left
// running on msg's thread, when the record of one exists, before the reply
// that found it is handled. The caller holds the thread's slot; the delivery
// runs under the recorded user's identity. A failure leaves the record and
// queued input pending for a later attempt.
func (a *Adapter) recoverDeliveryBeforeInput(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) recoverOutcome {
	lctx, cancel := context.WithTimeout(ctx, recoverLookupTimeout)
	turn, found, err := a.gw.TurnDeliveryRecord(lctx, msg)
	cancel()
	if err != nil {
		a.Logger.Warn("slack: delivery record lookup failed", "thread", msg.ThreadID, "error", err)
		return recoverRetry
	}
	if !found {
		return recoverDone
	}
	return a.deliverRecordedTurn(ctx, turn)
}

// recoveryToken is the token a left-running turn's delivery runs under: the
// recorded user's, minted afresh. An unavailable identity leaves the task pending.
func (a *Adapter) recoveryToken(ctx context.Context, slackUser string) (string, recoverOutcome) {
	if a.OBO == nil {
		return "", recoverDone
	}
	if slackUser == "" {
		return "", recoverSkip
	}
	token, err := a.OBO.TokenFor(ctx, slackUser)
	switch {
	case err == nil:
		return token, recoverDone
	case errors.Is(err, musterlink.ErrNotLinked):
		a.Logger.Info("slack: delivery recovery requires the sender to sign in", "user", slackUser)
		return "", recoverSkip
	default:
		a.Logger.Warn("slack: delivery recovery credentials unavailable", "user", slackUser, "error", err)
		return "", recoverRetry
	}
}

// deliverRecordedTurn requires the thread's slot. It refreshes the record
// before obtaining credentials and continues after the rendered prefix.
func (a *Adapter) deliverRecordedTurn(ctx context.Context, turn channels.TurnDeliveryRecord) recoverOutcome {
	ctx, done := a.registerTurn(ctx, turn.Msg.ChannelID, turn.Msg.ThreadID)
	defer done()
	if a.waitHeldRestored(ctx) != nil {
		if channels.PreserveDeliveryRecord(ctx) {
			return recoverRetry
		}
		return recoverSkip
	}
	lookupContext, cancelLookup := context.WithTimeout(ctx, recoverLookupTimeout)
	current, found, lookupErr := a.gw.TurnDeliveryRecord(lookupContext, turn.Msg)
	cancelLookup()
	if lookupErr != nil {
		a.Logger.Warn("slack: refresh of the recorded turn failed", "thread", turn.Msg.ThreadID, "error", lookupErr)
		return recoverRetry
	}
	if !found || current.TaskID != turn.TaskID {
		return recoverDone
	}
	turn = current
	slackUser := turn.Msg.Recovery[recoveryKeyUser]
	token, outcome := a.recoveryToken(ctx, slackUser)
	if outcome != recoverDone {
		return outcome
	}
	triggerTS := turn.Msg.Recovery[recoveryKeyMessage]
	slackChannel := turn.Msg.ChannelID
	threadID := turn.Msg.ThreadID
	msg := turn.Msg
	msg.SenderID = slackUser
	msg.BearerToken = token
	msg.TaskID = turn.TaskID
	msg.MessageID = triggerTS
	a.unqueueTurn(ctx, slackChannel, threadID, triggerTS)
	var initiator string
	if slackUser != "" {
		initiator = a.accessPolicy().SetInitiator(ctx, slackChannel, threadID, slackUser)
		// A collaborator's turn resubscribes the way it ran: as them, through
		// the thread's share.
		a.applySessionOwner(ctx, &msg, threadID, slackUser)
	}

	client := a.agentClient(pkga2a.WithForwardedToken(ctx, token), msg.AgentRef)
	deltas, err := a.gw.RecoverTurnDelivery(ctx, msg, turn.TaskID)
	if err != nil {
		switch {
		case channels.PreserveDeliveryRecord(ctx):
			return recoverRetry
		case ctx.Err() != nil:
			return recoverSkip
		case errors.Is(err, a2apkg.ErrTaskNotFound), pkga2a.IsNotFound(err):
			a.Logger.Warn("slack: recorded task unavailable at the controller", "thread", threadID, "task", turn.TaskID, "error", err)
			a.postTerminalNote(ctx, client, slackChannel, threadID, recoveryLostNote)
			return recoverDone
		default:
			a.Logger.Warn("slack: delivery recovery stream failed", "thread", threadID, "task", turn.TaskID, "error", err)
			return recoverRetry
		}
	}
	a.Logger.Info("slack: recovering recorded delivery",
		"record", "turn_resume", "agent", msg.AgentRef, "slack_user", slackUser,
		"channel_id", msg.ChannelID, "thread_id", threadID, "task_id", turn.TaskID,
		"delivered_text_len", turn.DeliveryProgress.TextLen)
	err = a.streamResponse(ctx, client, deltas, msg, slackUser, slackChannel, threadID, triggerTS, initiator, channels.TurnUsage{}, turn.DeliveryProgress, nil)
	if channels.PreserveDeliveryRecord(ctx) {
		return recoverRetry
	}
	if err != nil && !errors.Is(err, context.Canceled) {
		a.Logger.Warn("slack: recorded delivery failed", "thread", threadID, "task", turn.TaskID, "error", err)
	}
	// streamResponse leaves a corrupt-history failure to the caller's recovery,
	// as runTurn's deferred one does for a turn this process started.
	if isCorruptSessionErr(err) {
		a.takePendingTask(slackChannel, threadID)
		a.recoverCorruptSession(ctx, msg, slackChannel)
	}
	remaining, found, lookupErr := a.gw.TurnDeliveryRecord(ctx, msg)
	if lookupErr != nil || (found && remaining.TaskID == turn.TaskID) {
		return recoverRetry
	}
	return recoverDone
}

var errTurnRecoveryPending = errors.New("slack: turn delivery recovery pending")

// Background recovery is silent while dependencies are unavailable; records
// remain pending for another scan or the thread's next reply.
func (a *Adapter) scanDeliveryRecovery(ctx context.Context) {
	ticker := time.NewTicker(deliveryRecoveryScanInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
		turns, err := a.gw.TurnDeliveryRecords(lctx, ChannelName)
		cancel()
		if err != nil {
			a.Logger.Warn("slack: recovery scan unavailable", "error", err)
			continue
		}
		for _, turn := range turns {
			a.background(func(ctx context.Context) { a.recoverAvailableDelivery(ctx, turn) })
		}
	}
}

func (a *Adapter) recoverAvailableDelivery(ctx context.Context, turn channels.TurnDeliveryRecord) {
	slackChannel, threadID := turn.Msg.ChannelID, turn.Msg.ThreadID
	if !a.acquireThread(ctx, slackChannel, threadID) {
		return
	}
	defer a.releaseThread(slackChannel, threadID)
	if !markOnce(&a.deliveryRecoveryCooldownsMu, &a.deliveryRecoveryCooldowns, turn.TaskID, deliveryRecoveryCooldown) {
		return
	}
	a.Logger.Info("slack: recovering delivery on an unheld thread", "record", "turn_take_over",
		"channel_id", slackChannel, "thread_id", threadID, "task_id", turn.TaskID)
	a.deliverRecordedTurn(ctx, turn)
}
