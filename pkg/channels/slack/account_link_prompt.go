package slack

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

type slackMessageRef struct {
	ChannelID string `json:"channel_id"`
	Timestamp string `json:"timestamp"`
}

// accountLinkPrompt records application presentation, independent of OAuth
// grants and MCP elicitations. Ephemeral names the primary Slack surface;
// Message addresses an ordinary Slack message, including the companion DM.
type accountLinkPrompt struct {
	PromptID  string          `json:"prompt_id"`
	ExpiresAt time.Time       `json:"expires_at"`
	NudgedAt  time.Time       `json:"nudged_at"`
	Message   slackMessageRef `json:"message"`
	Ephemeral bool            `json:"ephemeral,omitempty"`
	Trigger   signInTrigger   `json:"trigger"`
	Revision  uint64          `json:"revision"`
	// Initial companion DM delivery is optional; updating a recorded DM is
	// retried after linking. Ephemeral link confirmation is best effort.
	DeliveredRevision uint64 `json:"delivered_revision"`
	Linked            bool   `json:"linked,omitempty"`
}

type accountLinkNotice struct {
	Message           slackMessageRef `json:"message"`
	WaitingUsers      []string        `json:"waiting_users,omitempty"`
	UsersWithoutDM    []string        `json:"users_without_dm,omitempty"`
	LinkedUsers       []string        `json:"linked_users,omitempty"`
	ExpiresAt         time.Time       `json:"expires_at"`
	Revision          uint64          `json:"revision"`
	DeliveredRevision uint64          `json:"delivered_revision"`
}

func (n accountLinkNotice) text() string {
	if len(n.WaitingUsers) > 0 {
		text := fmt.Sprintf(signInWaitingFormat, joinMentions(n.WaitingUsers))
		if len(n.UsersWithoutDM) == 0 {
			text += signInWaitingDMHint
		}
		return text
	}
	if len(n.LinkedUsers) == 0 {
		return signInPromptsExpiredNotice
	}
	return fmt.Sprintf(signInSignedInFormat, joinMentions(n.LinkedUsers))
}

type accountLinkResponse struct {
	PromptID  string
	URL       string
	ExpiresAt time.Time
}

type promptPresentationLock struct {
	mutex sync.Mutex
	users int
}

func (a *Adapter) lockAccountLink(ctx context.Context, channelID, threadID string) (context.Context, context.CancelFunc, error) {
	// Presentation can run while the caller owns the turn lock.
	name := "account-link:" + slackThreadKey(channelID, threadID).String()
	return a.lockPromptPresentation(ctx, name)
}

func (a *Adapter) lockPromptPresentation(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	if a.Locker != nil {
		return a.Locker.WithContext(ctx, name)
	}
	a.promptPresentationMu.Lock()
	if a.promptPresentationLocks == nil {
		a.promptPresentationLocks = make(map[string]*promptPresentationLock)
	}
	mutex := a.promptPresentationLocks[name]
	if mutex == nil {
		mutex = &promptPresentationLock{}
		a.promptPresentationLocks[name] = mutex
	}
	mutex.users++
	a.promptPresentationMu.Unlock()
	mutex.mutex.Lock()
	release := func() {
		mutex.mutex.Unlock()
		a.promptPresentationMu.Lock()
		mutex.users--
		if mutex.users == 0 {
			delete(a.promptPresentationLocks, name)
		}
		a.promptPresentationMu.Unlock()
	}
	if err := ctx.Err(); err != nil {
		release()
		return nil, nil, err
	}
	return ctx, release, nil
}

func shouldPostAccountLinkPrompt(prompt accountLinkPrompt, now time.Time) bool {
	return prompt.PromptID == "" || !now.Before(prompt.ExpiresAt) || prompt.Linked || prompt.DeliveredRevision != prompt.Revision || now.Sub(prompt.NudgedAt) >= signInNudgeTTL || prompt.Ephemeral && now.Sub(prompt.NudgedAt) >= signInReissueAfter
}

func (a *Adapter) postSignIn(ctx context.Context, channelID, threadID, userID string, supersedes bool, trigger signInTrigger) {
	if a.postAccountLinkPrompt(ctx, channelID, threadID, userID, supersedes, trigger, false) && a.OBO != nil {
		if _, err := a.OBO.TokenFor(ctx, userID); err == nil {
			a.reconcileLinkedAccountPrompts(ctx, userID)
		}
	}
}

func (a *Adapter) postSignInCard(ctx context.Context, channelID, threadID, userID string, supersedes bool, trigger signInTrigger) bool {
	return a.postAccountLinkPrompt(ctx, channelID, threadID, userID, supersedes, trigger, false)
}

func (a *Adapter) maybePostSignIn(ctx context.Context, channelID, threadID, userID string, trigger signInTrigger) {
	if a.postAccountLinkPrompt(ctx, channelID, threadID, userID, false, trigger, true) && a.OBO != nil {
		if _, err := a.OBO.TokenFor(ctx, userID); err == nil {
			a.reconcileLinkedAccountPrompts(ctx, userID)
		}
	}
}

func (a *Adapter) postAccountLinkPrompt(ctx context.Context, channelID, threadID, userID string, supersedes bool, trigger signInTrigger, throttle bool) bool {
	ctx, release, err := a.lockAccountLink(ctx, channelID, threadID)
	if err != nil {
		return false
	}
	defer release()
	held, err := a.readHeld(ctx, channelID, threadID)
	if err != nil {
		return false
	}
	previous := held.AccountLinkPrompts[userID]
	now := time.Now()
	if throttle && !shouldPostAccountLinkPrompt(previous, now) {
		return false
	}
	prompt := previous
	retryPending := throttle && previous.PromptID != "" && now.Before(previous.ExpiresAt) && !previous.Linked && previous.DeliveredRevision != previous.Revision
	if !retryPending {
		prompt = accountLinkPrompt{PromptID: rand.Text(), ExpiresAt: now.Add(heldTTL), NudgedAt: now, Ephemeral: !isDMChannelID(channelID), Trigger: trigger, Revision: previous.Revision + 1}
		if now.Before(previous.ExpiresAt) {
			prompt.Message = previous.Message
		}
	}
	if a.OBO == nil {
		return false
	}
	if a.OBO.LinkURL(userID) == "" {
		return false
	}
	err = a.updateAccountLinkState(ctx, channelID, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		if h.AccountLinkPrompts == nil {
			h.AccountLinkPrompts = make(map[string]accountLinkPrompt)
		}
		h.AccountLinkPrompts[userID] = prompt
		return true
	})
	if err != nil {
		return false
	}
	supersedes = supersedes || previous.Ephemeral && now.Sub(previous.NudgedAt) >= signInNudgeTTL
	if err = a.renderAccountLinkPrompt(ctx, channelID, threadID, userID, prompt, supersedes); err != nil {
		a.Logger.Warn("slack: account-link prompt delivery pending", "thread", threadID, "error", err)
		return false
	}
	return true
}

func (a *Adapter) renderAccountLinkPrompt(ctx context.Context, channelID, threadID, userID string, prompt accountLinkPrompt, supersedes bool) error {
	client := a.apiClient()
	if prompt.Linked {
		if prompt.Message.Timestamp != "" {
			if err := client.chatUpdateMarkdown(ctx, prompt.Message.ChannelID, prompt.Message.Timestamp, signedInNotice); err != nil && !hasErrorCode(err, "message_not_found") {
				return err
			}
		}
		a.confirmAccountLinkEphemeral(ctx, channelID, threadID, userID, prompt)
	} else {
		link := a.OBO.LinkURL(userID)
		if link == "" {
			return errors.New("account-link URL unavailable")
		}
		if prompt.Ephemeral {
			origin := a.signInOrigin(ctx, client, channelID, threadID)
			var dmError error
			if prompt.Message.Timestamp != "" {
				dmError = client.updateSignInPromptDM(ctx, userID, prompt.Message.ChannelID, prompt.Message.Timestamp, link, origin, prompt.Trigger)
			}
			if prompt.Message.Timestamp == "" || hasErrorCode(dmError, "message_not_found") {
				prompt.Message = slackMessageRef{}
				dmChannelID, stamp, err := client.postSignInPromptDM(ctx, userID, link, origin, prompt.Trigger)
				if err == nil {
					prompt.Message = slackMessageRef{dmChannelID, stamp}
				}
				dmError = err
			}
			if dmError != nil {
				a.Logger.Warn("slack: account-link DM unavailable", "user", userID, "error", dmError)
			}
			if err := a.saveAccountLinkMessage(ctx, channelID, threadID, userID, prompt); err != nil {
				return err
			}
			if threadID != "" {
				if err := a.updateAccountLinkNotice(ctx, channelID, threadID, userID, dmError == nil && prompt.Message.Timestamp != "", false); err != nil {
					return err
				}
			}
			if err := client.postSignInPromptEphemeral(ctx, channelID, threadID, userID, link, prompt.PromptID, supersedes, prompt.Trigger); err != nil {
				return err
			}
		} else {
			if prompt.Message.Timestamp != "" {
				body := signInPromptBody(channelID, threadID, link, "", false, prompt.Trigger)
				blocks, _ := body[paramBlocks].([]any)
				text, _ := body[paramText].(string)
				err := client.chatUpdate(ctx, prompt.Message.ChannelID, prompt.Message.Timestamp, text, blocks)
				if err != nil && !hasErrorCode(err, "message_not_found") {
					return err
				}
				if err != nil {
					prompt.Message = slackMessageRef{}
				}
			}
			if prompt.Message.Timestamp == "" {
				stamp, err := client.postSignInPrompt(ctx, channelID, threadID, link, prompt.Trigger)
				if err != nil {
					return err
				}
				prompt.Message = slackMessageRef{channelID, stamp}
			}
			if err := a.saveAccountLinkMessage(ctx, channelID, threadID, userID, prompt); err != nil {
				return err
			}
		}
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return a.updateAccountLinkState(ctx, channelID, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		current := h.AccountLinkPrompts[userID]
		if current.PromptID != prompt.PromptID || current.Revision != prompt.Revision {
			return false
		}
		current.DeliveredRevision = prompt.Revision
		h.AccountLinkPrompts[userID] = current
		return true
	})
}

func (a *Adapter) saveAccountLinkMessage(ctx context.Context, channelID, threadID, userID string, prompt accountLinkPrompt) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return a.updateAccountLinkState(ctx, channelID, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		current := h.AccountLinkPrompts[userID]
		if current.PromptID != prompt.PromptID || current.Revision != prompt.Revision {
			return false
		}
		current.Message = prompt.Message
		h.AccountLinkPrompts[userID] = current
		return true
	})
}

func (a *Adapter) updateAccountLinkNotice(ctx context.Context, channelID, threadID, userID string, dmDelivered, linked bool) error {
	err := a.updateAccountLinkState(ctx, channelID, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		if h.AccountLinkNotice == nil {
			h.AccountLinkNotice = &accountLinkNotice{}
		} else if !time.Now().Before(h.AccountLinkNotice.ExpiresAt) {
			h.AccountLinkNotice = &accountLinkNotice{Message: h.AccountLinkNotice.Message, Revision: h.AccountLinkNotice.Revision}
		}
		notice := h.AccountLinkNotice
		before := notice.text()
		remove := func(user string) bool { return user == userID }
		if linked {
			if !slices.Contains(notice.WaitingUsers, userID) {
				return false
			}
			notice.WaitingUsers = slices.DeleteFunc(notice.WaitingUsers, remove)
			notice.UsersWithoutDM = slices.DeleteFunc(notice.UsersWithoutDM, remove)
			if !slices.Contains(notice.LinkedUsers, userID) {
				notice.LinkedUsers = append(notice.LinkedUsers, userID)
			}
		} else {
			if !slices.Contains(notice.WaitingUsers, userID) {
				notice.WaitingUsers = append(notice.WaitingUsers, userID)
			}
			notice.LinkedUsers = slices.DeleteFunc(notice.LinkedUsers, remove)
			notice.UsersWithoutDM = slices.DeleteFunc(notice.UsersWithoutDM, remove)
			if !dmDelivered {
				notice.UsersWithoutDM = append(notice.UsersWithoutDM, userID)
			}
		}
		notice.ExpiresAt = time.Now().Add(heldTTL)
		if notice.Revision == 0 || before != notice.text() {
			notice.Revision++
		}
		return true
	})
	if err != nil {
		return err
	}
	return a.renderAccountLinkNotice(ctx, channelID, threadID)
}

func (a *Adapter) renderAccountLinkNotice(ctx context.Context, channelID, threadID string) error {
	held, err := a.readHeld(ctx, channelID, threadID)
	if err != nil {
		return err
	}
	notice := held.AccountLinkNotice
	if notice == nil || notice.DeliveredRevision == notice.Revision {
		return nil
	}
	message := notice.Message
	text := notice.text()
	client := a.apiClient()
	if message.Timestamp != "" {
		err = client.chatUpdate(ctx, message.ChannelID, message.Timestamp, text, []any{contextBlock(text)})
		if hasErrorCode(err, "message_not_found") {
			message = slackMessageRef{}
			err = nil
		}
	} else {
		message.ChannelID = channelID
	}
	if err != nil {
		return err
	}
	if message.Timestamp == "" {
		message.ChannelID = channelID
		message.Timestamp, err = client.postContextMessage(ctx, channelID, threadID, text)
	}
	if err != nil {
		return err
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return a.updateAccountLinkState(ctx, channelID, threadID, func(_ store.Entry, _ bool, h *heldState) bool {
		current := h.AccountLinkNotice
		if current == nil || current.Revision != notice.Revision || !current.ExpiresAt.Equal(notice.ExpiresAt) {
			return false
		}
		current.Message = message
		current.DeliveredRevision = notice.Revision
		return true
	})
}

func (a *Adapter) recordSignInClick(ctx context.Context, channelID, userID, value, responseURL string) {
	threadID, promptID, ok := decodeSignInValue(value)
	if !ok || responseURL == "" || userID == "" {
		return
	}
	held, err := a.readHeld(ctx, channelID, threadID)
	if err != nil {
		return
	}
	prompt := held.AccountLinkPrompts[userID]
	if prompt.PromptID != promptID || !prompt.Ephemeral || prompt.Linked || !time.Now().Before(prompt.ExpiresAt) {
		return
	}
	// Only Slack response capabilities are process-local; they are never serialized.
	a.promptPresentationMu.Lock()
	defer a.promptPresentationMu.Unlock()
	if a.accountLinkResponses == nil {
		a.accountLinkResponses = make(map[userThread]accountLinkResponse)
	}
	now := time.Now()
	for key, response := range a.accountLinkResponses {
		if !now.Before(response.ExpiresAt) {
			delete(a.accountLinkResponses, key)
		}
	}
	key := userThreadKey(channelID, threadID, userID)
	a.accountLinkResponses[key] = accountLinkResponse{promptID, responseURL, now.Add(30 * time.Minute)}
}

func (a *Adapter) confirmAccountLinkEphemeral(ctx context.Context, channelID, threadID, userID string, prompt accountLinkPrompt) {
	if !prompt.Ephemeral {
		return
	}
	key := userThreadKey(channelID, threadID, userID)
	a.promptPresentationMu.Lock()
	response := a.accountLinkResponses[key]
	delete(a.accountLinkResponses, key)
	a.promptPresentationMu.Unlock()
	if response.PromptID == prompt.PromptID && time.Now().Before(response.ExpiresAt) {
		if err := respondURL(ctx, response.URL, threadID, signedInNotice); err == nil {
			return
		}
	}
	if err := a.apiClient().postEphemeralText(ctx, channelID, userID, threadID, signedInNotice); err != nil {
		a.Logger.Warn("slack: account-link confirmation unavailable", "error", err)
	}
}

func (a *Adapter) reconcileLinkedAccountPrompts(ctx context.Context, userID string) {
	if a.gw == nil {
		return
	}
	rows, err := a.gw.ThreadRecords(ctx, ChannelName)
	if err != nil {
		a.Logger.Warn("slack: account-link prompts unavailable", "error", err)
		return
	}
	a.reconcileAccountLinkPrompts(ctx, rows, userID, true)
}

func (a *Adapter) reconcileAccountLinkPrompts(ctx context.Context, rows []store.KeyEntry, userID string, linked bool) {
	for _, row := range rows {
		held, decodeErr := unmarshalHeld(row.Entry.Held)
		if decodeErr == nil && len(held.AccountLinkPrompts) == 0 && held.AccountLinkNotice == nil {
			continue
		}
		err := a.reconcileAccountLinkThread(ctx, row.Key, userID, linked)
		if err != nil {
			a.Logger.Warn("slack: account-link reconciliation pending", "thread", row.Key.ThreadID, "error", err)
		}
	}
}

func (a *Adapter) reconcileAccountLinkThread(ctx context.Context, key store.Key, userID string, linked bool) error {
	ctx, release, err := a.lockAccountLink(ctx, key.ChannelID, key.ThreadID)
	if err != nil {
		return err
	}
	defer release()
	held, err := a.readHeld(ctx, key.ChannelID, key.ThreadID)
	if err != nil {
		return err
	}
	for sender, prompt := range held.AccountLinkPrompts {
		if userID != "" && sender != userID {
			continue
		}
		if !time.Now().Before(prompt.ExpiresAt) {
			if err := a.updateAccountLinkState(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
				delete(h.AccountLinkPrompts, sender)
				if notice := h.AccountLinkNotice; notice != nil && slices.Contains(notice.WaitingUsers, sender) {
					remove := func(user string) bool { return user == sender }
					notice.WaitingUsers = slices.DeleteFunc(notice.WaitingUsers, remove)
					notice.UsersWithoutDM = slices.DeleteFunc(notice.UsersWithoutDM, remove)
					notice.Revision++
				}
				return true
			}); err != nil {
				return err
			}
			continue
		}
		authenticated := linked
		if !authenticated && a.OBO != nil {
			_, tokenErr := a.OBO.TokenFor(ctx, sender)
			authenticated = tokenErr == nil
		}
		if authenticated && !prompt.Linked {
			prompt.Linked = true
			prompt.Revision++
			if err := a.updateAccountLinkState(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool { h.AccountLinkPrompts[sender] = prompt; return true }); err != nil {
				return err
			}
		}
		if prompt.Linked && prompt.Ephemeral && key.ThreadID != "" {
			if err := a.updateAccountLinkNotice(ctx, key.ChannelID, key.ThreadID, sender, true, true); err != nil {
				return err
			}
		}
		if prompt.DeliveredRevision != prompt.Revision {
			if !prompt.Linked && a.OBO == nil {
				continue
			}
			if err := a.renderAccountLinkPrompt(ctx, key.ChannelID, key.ThreadID, sender, prompt, false); err != nil {
				return err
			}
		}
	}
	held, err = a.readHeld(ctx, key.ChannelID, key.ThreadID)
	if err != nil {
		return err
	}
	if held.AccountLinkNotice != nil && !time.Now().Before(held.AccountLinkNotice.ExpiresAt) {
		if err := a.updateAccountLinkState(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
			notice := h.AccountLinkNotice
			if notice == nil || len(notice.WaitingUsers) == 0 {
				return false
			}
			notice.WaitingUsers, notice.UsersWithoutDM = nil, nil
			notice.Revision++
			return true
		}); err != nil {
			return err
		}
		if err := a.renderAccountLinkNotice(ctx, key.ChannelID, key.ThreadID); err != nil {
			return err
		}
		return a.updateAccountLinkState(ctx, key.ChannelID, key.ThreadID, func(_ store.Entry, _ bool, h *heldState) bool {
			notice := h.AccountLinkNotice
			if notice == nil || time.Now().Before(notice.ExpiresAt) || notice.DeliveredRevision != notice.Revision {
				return false
			}
			h.AccountLinkNotice = nil
			return true
		})
	}
	return a.renderAccountLinkNotice(ctx, key.ChannelID, key.ThreadID)
}

func (a *Adapter) updateAccountLinkState(ctx context.Context, channelID, threadID string, change func(store.Entry, bool, *heldState) bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := a.updateHeld(ctx, channelID, threadID, func(entry store.Entry, found bool, held *heldState) bool {
		return ctx.Err() == nil && change(entry, found, held)
	})
	return errors.Join(err, ctx.Err())
}
