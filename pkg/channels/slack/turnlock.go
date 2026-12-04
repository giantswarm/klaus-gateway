package slack

import (
	"context"
	"errors"
	"time"

	"github.com/valkey-io/valkey-go/valkeylock"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// Locker takes locks by name across the gateway processes sharing the routing
// store: valkeylock's Locker, as valkeystore.Locker serves it. A lock is held
// through the returned context, which is cancelled the moment the lock is
// lost; the returned cancel releases it.
type Locker interface {
	// TryWithContext takes name when no process holds it, and fails with
	// valkeylock.ErrNotLocked when one does.
	TryWithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error)
	// WithContext takes name, waiting within ctx until no process holds it.
	WithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error)
}

// takeOverInterval is how often a process looks for turns whose thread no
// process holds: a turn left by a process that stopped or died is delivered
// by another one within it, once the dead holder's lock has lapsed.
const takeOverInterval = 15 * time.Second

// takeOverRetryAfter is how long a process waits before it tries again a turn
// it could not deliver (its user signed out, the controller unreachable).
const takeOverRetryAfter = 2 * time.Minute

// turnLockName is the name of a thread's turn lock: the thread's routing key.
func turnLockName(slackChannel, threadID string) string {
	return "turn:" + slackThreadKey(slackChannel, threadID).String()
}

// lockTurn takes threadID's turn lock for the slot this process just took.
// It reports false when another process holds the thread. A Locker that
// fails lets the turn run unlocked: the routing store it shares is then
// failing too, and a duplicate turn is better than a dropped one.
func (a *Adapter) lockTurn(ctx context.Context, slot *turnSlot, slackChannel, threadID string) bool {
	if a.Locker == nil {
		return true
	}
	held, release, err := a.Locker.TryWithContext(context.WithoutCancel(ctx), turnLockName(slackChannel, threadID))
	switch {
	case errors.Is(err, valkeylock.ErrNotLocked):
		return false
	case err != nil:
		a.Logger.Warn("slack: turn lock unavailable, the turn runs unlocked", "thread", threadID, "error", err)
		return true
	}
	slot.held, slot.release = held, release
	return true
}

// lockedElsewhere reports whether another process holds threadID's turn lock.
func (a *Adapter) lockedElsewhere(ctx context.Context, slackChannel, threadID string) bool {
	if a.Locker == nil {
		return false
	}
	_, release, err := a.Locker.TryWithContext(ctx, turnLockName(slackChannel, threadID))
	if err != nil {
		return errors.Is(err, valkeylock.ErrNotLocked)
	}
	release()
	return false
}

// waitThreadIdle returns once no turn holds threadID, on this process or
// another one, or with ctx's error once ctx is done. The caller takes the
// thread itself (acquireThread) and may lose that race again.
func (a *Adapter) waitThreadIdle(ctx context.Context, slackChannel, threadID string) error {
	idle := make(chan struct{})
	a.whenThreadIdle(slackChannel, threadID, func() { close(idle) })
	select {
	case <-idle:
	case <-ctx.Done():
		return ctx.Err()
	}
	if a.Locker == nil {
		return nil
	}
	_, release, err := a.Locker.WithContext(ctx, turnLockName(slackChannel, threadID))
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		a.Logger.Warn("slack: wait for the thread's turn lock failed", "thread", threadID, "error", err)
		return nil
	}
	release()
	return nil
}

// stopTurnElsewhere cancels the turn another process runs on threadID, with
// A2A CancelTask under the identity of the person the turn runs for: kagent
// answers a task call only for the Session's creator or a holder of its
// share. The process streaming the turn sees the task end. It reports
// whether a cancel was sent.
func (a *Adapter) stopTurnElsewhere(ctx context.Context, slackChannel, threadID string) bool {
	if !a.lockedElsewhere(ctx, slackChannel, threadID) {
		return false
	}
	lctx, cancel := context.WithTimeout(ctx, recoverLookupTimeout)
	turn, found, err := a.gw.InFlightTurn(lctx, channels.InboundMessage{Channel: ChannelName, ChannelID: slackChannel, ThreadID: threadID})
	cancel()
	if err != nil || !found {
		if err != nil {
			a.Logger.Warn("slack: lookup of the turn another process runs failed", "thread", threadID, "error", err)
		}
		return false
	}
	slackUser := turn.Msg.Resume[resumeKeyUser]
	token, outcome := a.recoveryToken(ctx, slackUser, "")
	if outcome != recoverDone {
		return false
	}
	msg := turn.Msg
	msg.Subject, msg.BearerToken = slackUser, token
	if slackUser != "" {
		a.applySessionOwner(ctx, &msg, threadID, slackUser)
	}
	if err := a.gw.CancelTurn(ctx, msg, turn.TaskID); err != nil {
		a.Logger.Warn("slack: cancel of the turn another process runs failed", "thread", threadID, "task", turn.TaskID, "error", err)
		return false
	}
	a.Logger.Info("slack: turn another process runs cancelled", "record", "turn_cancel_elsewhere",
		"channel_id", slackChannel, "thread_id", threadID, "task_id", turn.TaskID)
	return true
}

// takeOverTurns delivers, every takeOverInterval until ctx ends, the turns
// recorded in the store whose thread no process holds: their process
// stopped or died mid-turn. A turn this process cannot deliver now (its
// user is signed out, the controller unreachable) stays recorded for a
// later pass or the thread's next reply; the pass posts nothing about it.
func (a *Adapter) takeOverTurns(ctx context.Context) {
	ticker := time.NewTicker(takeOverInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		lctx, cancel := context.WithTimeout(ctx, recoverListTimeout)
		turns, err := a.gw.InFlightTurns(lctx, ChannelName)
		cancel()
		if err != nil {
			a.Logger.Warn("slack: list of turns to take over unavailable", "error", err)
			continue
		}
		for _, turn := range turns {
			a.background(func(ctx context.Context) { a.takeOverTurn(ctx, turn) })
		}
	}
}

func (a *Adapter) takeOverTurn(ctx context.Context, turn channels.InFlightTurn) {
	slackChannel, threadID := turn.Msg.ChannelID, turn.Msg.ThreadID
	if !a.acquireThread(ctx, slackChannel, threadID) {
		return
	}
	defer a.releaseThread(slackChannel, threadID)
	if !markOnce(&a.takeOverTriedMu, &a.takeOverTried, turn.TaskID, takeOverRetryAfter) {
		return
	}
	token, outcome := a.recoveryToken(ctx, turn.Msg.Resume[resumeKeyUser], "")
	if outcome != recoverDone {
		return
	}
	a.Logger.Info("slack: taking over a turn no process holds", "record", "turn_take_over",
		"channel_id", slackChannel, "thread_id", threadID, "task_id", turn.TaskID)
	a.deliverInFlight(ctx, turn, token)
}
