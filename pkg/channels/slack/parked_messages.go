package slack

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// parkUntilAllowed atomically parks input or queues it if permission exists.
// Its result describes only the committed compare-and-set attempt.
func (a *Adapter) parkUntilAllowed(ctx context.Context, msg channels.InboundMessage, slackChannel, userID string) (threadAccessParkingResult, error) {
	now := time.Now()
	var result threadAccessParkingResult
	err := a.updateHeld(ctx, slackChannel, msg.ThreadID, func(entry store.Entry, _ bool, h *heldState) bool {
		result = threadAccessParkingResult{}
		if isStaleInboxInput(ctx, h, msg.MessageID) {
			return false
		}
		if entry.Initiator == userID || slices.Contains(entry.Granted, userID) {
			messages := append(h.AwaitingAccess.take(userID, now), heldMessageOf(msg, slackChannel, now))
			h.prependHeld(messages, releasedAfterThreadAccess)
			result.Queued = true
			return true
		}
		result.PromptNeeded = !h.AwaitingAccess.fresh(userID, now)
		result.Dropped = h.AwaitingAccess.park(userID, heldMessageOf(msg, slackChannel, now))
		h.unqueue(msg.MessageID)
		return true
	})
	if err != nil {
		return threadAccessParkingResult{}, err
	}
	return result, nil
}

type threadAccessParkingResult struct {
	PromptNeeded bool
	Dropped      bool
	Queued       bool
}

var errAccessDecisionExpired = errors.New("slack: thread access decision expired")

// takeMessagesAwaitingThreadAccess removes input only while initiator still owns the thread.
func (a *Adapter) takeMessagesAwaitingThreadAccess(ctx context.Context, slackChannel, threadID, userID, initiator string) ([]heldMessage, error) {
	now := time.Now()
	var held []heldMessage
	err := a.updateThreadState(ctx, slackChannel, threadID, func(entry *store.Entry, found bool, h *heldState) (threadStateChange, error) {
		held = nil
		if !found || entry.Initiator != initiator {
			return threadStateUnchanged, errAccessDecisionExpired
		}
		if len(h.AwaitingAccess[userID]) == 0 {
			return threadStateUnchanged, nil
		}
		held = h.AwaitingAccess.take(userID, now)
		return threadHeldChanged, nil
	})
	if err != nil {
		return nil, err
	}
	return held, nil
}

// approveThreadAccess commits permission and released input together, provided
// initiator still owns the thread.
func (a *Adapter) approveThreadAccess(ctx context.Context, slackChannel, threadID, userID, initiator string) (queued bool, err error) {
	now := time.Now()
	err = a.updateThreadState(ctx, slackChannel, threadID, func(e *store.Entry, found bool, h *heldState) (threadStateChange, error) {
		queued = false
		if !found || e.Initiator != initiator {
			return threadStateUnchanged, errAccessDecisionExpired
		}
		grantThreadAccess(e, userID)
		held := slices.DeleteFunc(h.AwaitingAccess.take(userID, now), func(message heldMessage) bool {
			return message.SlackChannel != slackChannel
		})
		if len(held) > 0 {
			h.prependHeld(held, releasedAfterThreadAccess)
			queued = true
		}
		return threadRecordChanged, nil
	})
	if err != nil {
		return false, err
	}
	return queued, nil
}

// parkForAccountLink moves input out of the inbox until its sender links an
// account. dropped reports eviction past the per-sender, per-thread cap.
func (a *Adapter) parkForAccountLink(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) (dropped bool, err error) {
	now := time.Now()
	err = a.updateHeld(ctx, slackChannel, msg.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		dropped = false
		if isStaleInboxInput(ctx, h, msg.MessageID) {
			return false
		}
		dropped = h.AwaitingLink.park(slackUser, heldMessageOf(msg, slackChannel, now))
		h.unqueue(msg.MessageID)
		return true
	})
	return dropped, err
}

// notifyParkedDrop tells a user (ephemerally, once per (user, thread) per
// window) that parked messages past the cap were dropped, so they know to
// resend rather than assuming everything was held. Best-effort.
func (a *Adapter) notifyParkedDrop(ctx context.Context, slackChannel, threadID, slackUser string) {
	key := slackUser + "\x00" + slackThreadKey(slackChannel, threadID).String()
	if !a.markNoticeOnce(ctx, noticeParkedDropped, key, parkedDropNoticeTTL) {
		return
	}
	text := fmt.Sprintf(parkedDropNotice, maxParkedMessages)
	if err := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, threadID, text); err != nil {
		a.Logger.Warn("slack: post parked-drop notice failed", "user", slackUser, "thread", threadID, "error", err)
	}
}

// parkUntilLinked rechecks the link after parking because a callback can
// precede the write. errInputMoved prevents settlement from deleting input
// a concurrent callback has already released back into the inbox.
func (a *Adapter) parkUntilLinked(ctx context.Context, msg channels.InboundMessage, slackChannel, slackUser string) error {
	dropped, err := a.parkForAccountLink(ctx, msg, slackChannel, slackUser)
	if err != nil {
		a.Logger.Warn("slack: message not parked for sign-in", "user", slackUser, "thread", msg.ThreadID, "error", err)
		if perr := a.apiClient().postEphemeralText(ctx, slackChannel, slackUser, msg.ThreadID, storeUnavailableNotice); perr != nil {
			a.Logger.Warn("slack: post store-unavailable notice failed", "user", slackUser, "error", perr)
		}
		return nil
	}
	if dropped {
		a.notifyParkedDrop(ctx, slackChannel, msg.ThreadID, slackUser)
	}
	if _, err := a.OBO.TokenFor(ctx, slackUser); err == nil {
		a.OnUserLinked(ctx, slackUser, "")
		return errInputMoved
	}
	// Account linking satisfies a bare "login" without an agent turn.
	trigger := signInForMessage
	if isBareAuthUtterance(msg.Text) {
		trigger = signInForLogin
	}
	a.promptAccountLinkUnlessCurrent(ctx, slackChannel, msg.ThreadID, slackUser, trigger)
	return errInputMoved
}

// queueLinkedMessages discovers input across all live rows because an account
// link identifies a person rather than a thread.
func (a *Adapter) queueLinkedMessages(ctx context.Context, slackUser string) {
	var rows []store.KeyEntry
	for again := recoverBackoff(); ; {
		listContext, cancel := context.WithTimeout(ctx, recoverListTimeout)
		list, err := a.gw.ThreadRecords(listContext, ChannelName)
		cancel()
		if err == nil {
			rows = list
			break
		}
		a.Logger.Warn("slack: messages parked for sign-in not read", "user", slackUser, "error", err)
		if !again(ctx) {
			return
		}
	}
	for _, row := range rows {
		if len(row.Entry.Held) == 0 || len(a.heldOf(row.Key.ThreadID, row.Entry.Held).AwaitingLink[slackUser]) == 0 {
			continue
		}
		a.queueLinkedMessagesIn(ctx, row.Key, slackUser)
	}
}

// queueLinkedMessagesIn moves the messages slackUser parked in the thread at
// key until they signed in into its inbox, in one write, and runs the inbox.
func (a *Adapter) queueLinkedMessagesIn(ctx context.Context, key store.Key, slackUser string) {
	for again := recoverBackoff(); ; {
		queued, err := a.releaseLinkedMessages(ctx, key, slackUser)
		if err == nil {
			if queued {
				a.Logger.Info("slack: messages parked for sign-in queued", "user", slackUser, "thread", key.ThreadID)
				a.kickInbox(key.ChannelID, key.ThreadID)
			}
			return
		}
		a.Logger.Warn("slack: messages parked for sign-in not queued", "user", slackUser, "thread", key.ThreadID, "error", err)
		if !again(ctx) {
			return
		}
	}
}

func (a *Adapter) releaseLinkedMessages(ctx context.Context, key store.Key, slackUser string) (bool, error) {
	now := time.Now()
	queued := false
	err := a.updateHeld(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
		queued = false
		if len(h.AwaitingLink[slackUser]) == 0 {
			return false
		}
		held := slices.DeleteFunc(h.AwaitingLink.take(slackUser, now), func(m heldMessage) bool {
			return m.SlackChannel != key.ChannelID || isBareAuthUtterance(m.Msg.Text)
		})
		if len(held) > 0 {
			h.prependHeld(held, releasedAfterAccountLink)
			queued = true
		}
		return true
	})
	if err != nil {
		return false, err
	}
	return queued, nil
}
