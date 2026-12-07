package slack

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/muster"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// prompts uses local storage only when no prompt store was configured.
func (a *Adapter) elicitationPrompts() store.ElicitationPromptStore {
	if a.ElicitationPrompts != nil {
		return a.ElicitationPrompts
	}
	return a.localStore()
}

// storedElicitationContinuation is application state, separate from the MCP
// wire messages. User identity and return-key verification belong to ElicitationPromptRecord.
type storedElicitationContinuation struct {
	HITLRequestID string                 `json:"hitl_request_id,omitempty"`
	Channel       string                 `json:"channel"`
	ThreadTS      string                 `json:"thread_ts,omitempty"`
	Elicitation   *muster.URLElicitation `json:"elicitation,omitempty"`
	Review        string                 `json:"review,omitempty"`
	Deny          bool                   `json:"deny,omitempty"`
	Reason        string                 `json:"reason,omitempty"`
	Answer        *storedDecisionAnswer  `json:"answer,omitempty"`
	Held          *heldMessage           `json:"held,omitempty"`
	TaskID        string                 `json:"task_id,omitempty"`
	Conversation  string                 `json:"conversation,omitempty"`
	ReplyChannel  string                 `json:"reply_channel,omitempty"`
	ReplyTS       string                 `json:"reply_ts,omitempty"`
	ElicitationID string                 `json:"elicitation_id,omitempty"`
}

type storedDecisionAnswer struct {
	Choice int    `json:"choice,omitempty"`
	Text   string `json:"text,omitempty"`
}

func storedContinuationOf(entry elicitationContinuation) storedElicitationContinuation {
	c := storedElicitationContinuation{
		HITLRequestID: entry.requestID,
		Channel:       entry.channel,
		ThreadTS:      entry.threadTS,
		Elicitation:   entry.elicitation,
		Review:        entry.review,
		Deny:          entry.decision.deny,
		Reason:        entry.decision.reason,
		Held:          entry.held,
		TaskID:        entry.taskID,
		Conversation:  entry.conversation,
		ReplyChannel:  entry.reply.channel,
		ReplyTS:       entry.reply.ts,
		ElicitationID: entry.elicitationID,
	}
	if entry.answer != nil {
		c.Answer = &storedDecisionAnswer{Choice: entry.answer.choice, Text: entry.answer.text}
	}
	return c
}

func decodeContinuation(p store.ElicitationPromptRecord) (elicitationContinuation, error) {
	var c storedElicitationContinuation
	if err := json.Unmarshal(p.Continuation, &c); err != nil {
		return elicitationContinuation{}, fmt.Errorf("decode prompt continuation: %w", err)
	}
	entry := elicitationContinuation{
		requestID:     c.HITLRequestID,
		slackUser:     p.UserID,
		channel:       c.Channel,
		threadTS:      c.ThreadTS,
		elicitation:   c.Elicitation,
		review:        c.Review,
		decision:      teamReviewDecision{deny: c.Deny, reason: c.Reason},
		held:          c.Held,
		taskID:        c.TaskID,
		conversation:  c.Conversation,
		reply:         conversationReply{channel: c.ReplyChannel, ts: c.ReplyTS},
		elicitationID: c.ElicitationID,
	}
	if c.Answer != nil {
		entry.answer = &decisionAnswer{choice: c.Answer.Choice, text: c.Answer.Text}
	}
	return entry, nil
}

func returnKeySum(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// returnValueSeparator joins a prompt's id and its return key in the return's
// prompt parameter. randomToken never contains it.
const returnValueSeparator = "."

// mintPrompt stores entry's continuation for a prompt opening link, for
// elicitationPromptTTL, and returns the prompt's id, which its
// buttons carry, and the link the prompt shows (promptLink).
func (a *Adapter) mintPrompt(ctx context.Context, entry elicitationContinuation, link string) (promptID, shown string, err error) {
	promptID = randomToken()
	if entry.elicitationID == "" && entry.elicitation != nil {
		entry.elicitationID = entry.elicitation.ElicitationID
	}
	shown, returnKey := a.promptLink(link, promptID)
	continuation, err := json.Marshal(storedContinuationOf(entry))
	if err != nil {
		return "", "", fmt.Errorf("encode prompt continuation: %w", err)
	}
	record := store.ElicitationPromptRecord{UserID: entry.slackUser, Continuation: continuation, ExpiresAt: time.Now().Add(elicitationPromptTTL)}
	if returnKey != "" {
		record.ReturnKeySHA256 = returnKeySum(returnKey)
	}
	if err := a.elicitationPrompts().UpdateElicitationPrompt(ctx, promptID, func(p *store.ElicitationPromptRecord, _ bool) bool {
		*p = record
		return true
	}); err != nil {
		return "", "", fmt.Errorf("store prompt: %w", err)
	}
	return promptID, shown, nil
}

// answerPrompt marks the live, unanswered prompt promptID answered when
// counts says the answer counts, and returns its continuation. ok is
// false when nothing was marked; a store or decoding failure is logged.
func (a *Adapter) answerPrompt(ctx context.Context, promptID string, counts func(p store.ElicitationPromptRecord, entry elicitationContinuation) bool) (elicitationContinuation, bool) {
	if promptID == "" || ctx.Err() != nil {
		return elicitationContinuation{}, false
	}
	var taken elicitationContinuation
	var ok bool
	var decodeErr error
	err := a.elicitationPrompts().UpdateElicitationPrompt(ctx, promptID, func(p *store.ElicitationPromptRecord, found bool) bool {
		taken, ok, decodeErr = elicitationContinuation{}, false, nil
		if !found || p.Answered || ctx.Err() != nil {
			return false
		}
		entry, err := decodeContinuation(*p)
		if err != nil {
			decodeErr = err
			return false
		}
		if !counts(*p, entry) {
			return false
		}
		p.Answered = true
		taken, ok = entry, true
		return true
	})
	if err == nil {
		err = decodeErr
	}
	if err != nil {
		a.Logger.Warn("slack: prompt state unavailable, answer continues nothing", "error", err)
		return elicitationContinuation{}, false
	}
	return taken, ok
}

// takePromptAnswer records slackUser's answer to promptID's prompt.
// ok is true only for the first click of the person
// the prompt is for, on a state that is still alive, on any replica.
func (a *Adapter) takePromptAnswer(ctx context.Context, slackUser, promptID string) (elicitationContinuation, bool) {
	return a.answerPrompt(ctx, promptID, func(p store.ElicitationPromptRecord, _ elicitationContinuation) bool {
		return p.UserID == slackUser
	})
}

// takeElicitationReturn marks the live, unanswered prompt the return's prompt
// value names answered and returns it. The value is the prompt's ID and its
// return key; the key must match the record's hash. An elicitationID muster
// appended must be the prompt's own; a sign-in's return carries none.
func (a *Adapter) takeElicitationReturn(ctx context.Context, value, elicitationID string) (elicitationContinuation, bool) {
	promptID, returnKey, found := strings.Cut(value, returnValueSeparator)
	if !found || returnKey == "" {
		return elicitationContinuation{}, false
	}
	return a.answerPrompt(ctx, promptID, func(p store.ElicitationPromptRecord, entry elicitationContinuation) bool {
		if len(p.ReturnKeySHA256) == 0 || subtle.ConstantTimeCompare(p.ReturnKeySHA256, returnKeySum(returnKey)) != 1 {
			return false
		}
		return elicitationID == "" || entry.elicitationID == "" || elicitationID == entry.elicitationID
	})
}

// invalidatePrompts marks the prompts named answered, so the buttons
// that carry them continue nothing and say the prompt was answered until the
// prompts expire.
func (a *Adapter) invalidatePrompts(ctx context.Context, stateIDs []string) {
	for _, id := range stateIDs {
		err := a.elicitationPrompts().UpdateElicitationPrompt(ctx, id, func(p *store.ElicitationPromptRecord, found bool) bool {
			if !found || p.Answered {
				return false
			}
			p.Answered = true
			return true
		})
		if err != nil {
			a.Logger.Warn("slack: settled prompt not marked answered", "error", err)
		}
	}
}

// deadPromptNotice is what a Done or Not now of slackUser's that continued
// nothing tells them: "" for a prompt that is not theirs, which they cannot
// see anyway.
func (a *Adapter) deadPromptNotice(ctx context.Context, slackUser, promptID string) string {
	var record store.ElicitationPromptRecord
	var found bool
	err := a.elicitationPrompts().UpdateElicitationPrompt(ctx, promptID, func(p *store.ElicitationPromptRecord, ok bool) bool {
		record, found = *p, ok
		return false
	})
	switch {
	case err != nil:
		return promptUnavailableNotice
	case !found:
		return promptGoneNotice
	case record.UserID != slackUser:
		return ""
	case record.Answered:
		return elicitationAnsweredNotice
	}
	return promptGoneNotice
}

func (a *Adapter) tellPromptUnavailable(ctx context.Context, channel, user, thread string) {
	if err := a.apiClient().postEphemeralText(ctx, channel, user, thread, promptUnavailableNotice); err != nil {
		a.Logger.Warn("slack: prompt unavailable notice failed", "thread", thread, "error", err)
	}
}
