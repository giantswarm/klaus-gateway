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

// prompts returns the store URL elicitation prompts live in: Adapter.Prompts,
// the gateway's store, or localStore for an adapter given none.
func (a *Adapter) prompts() store.PromptStore {
	if a.Prompts != nil {
		return a.Prompts
	}
	return a.localStore()
}

// promptContinuation is connectorCompletion as its prompt record keeps it.
// The person it is for is the record's For, its return key only the record's
// hash of it.
type promptContinuation struct {
	RequestID     string         `json:"request_id,omitempty"`
	Channel       string         `json:"channel"`
	ThreadTS      string         `json:"thread_ts,omitempty"`
	SignIn        *muster.SignIn `json:"sign_in,omitempty"`
	Review        string         `json:"review,omitempty"`
	Deny          bool           `json:"deny,omitempty"`
	Reason        string         `json:"reason,omitempty"`
	Answer        *promptAnswer  `json:"answer,omitempty"`
	Held          *heldMessage   `json:"held,omitempty"`
	SignInTask    string         `json:"sign_in_task,omitempty"`
	Conversation  string         `json:"conversation,omitempty"`
	ReplyChannel  string         `json:"reply_channel,omitempty"`
	ReplyTS       string         `json:"reply_ts,omitempty"`
	ElicitationID string         `json:"elicitation_id,omitempty"`
}

type promptAnswer struct {
	Choice int    `json:"choice,omitempty"`
	Text   string `json:"text,omitempty"`
}

func continuationOf(entry connectorCompletion) promptContinuation {
	c := promptContinuation{
		RequestID:     entry.requestID,
		Channel:       entry.channel,
		ThreadTS:      entry.threadTS,
		SignIn:        entry.signIn,
		Review:        entry.review,
		Deny:          entry.decision.deny,
		Reason:        entry.decision.reason,
		Held:          entry.held,
		SignInTask:    entry.signInTask,
		Conversation:  entry.conversation,
		ReplyChannel:  entry.reply.channel,
		ReplyTS:       entry.reply.ts,
		ElicitationID: entry.elicitationID,
	}
	if entry.answer != nil {
		c.Answer = &promptAnswer{Choice: entry.answer.choice, Text: entry.answer.text}
	}
	return c
}

// completionOf decodes the continuation of the prompt record p.
func completionOf(p store.PromptRecord) (connectorCompletion, error) {
	var c promptContinuation
	if err := json.Unmarshal(p.Continuation, &c); err != nil {
		return connectorCompletion{}, fmt.Errorf("decode prompt continuation: %w", err)
	}
	entry := connectorCompletion{
		requestID:     c.RequestID,
		slackUser:     p.For,
		channel:       c.Channel,
		threadTS:      c.ThreadTS,
		signIn:        c.SignIn,
		review:        c.Review,
		decision:      teamReviewDecision{deny: c.Deny, reason: c.Reason},
		held:          c.Held,
		signInTask:    c.SignInTask,
		conversation:  c.Conversation,
		reply:         conversationReply{channel: c.ReplyChannel, ts: c.ReplyTS},
		elicitationID: c.ElicitationID,
		consented:     p.Answered,
	}
	if c.Answer != nil {
		entry.answer = &decisionAnswer{choice: c.Answer.Choice, text: c.Answer.Text}
	}
	return entry, nil
}

// returnKeySum is the hash a prompt record keeps of its return key.
func returnKeySum(key string) []byte {
	sum := sha256.Sum256([]byte(key))
	return sum[:]
}

// returnValueSeparator joins a prompt's id and its return key in the return's
// prompt parameter. randomToken never contains it.
const returnValueSeparator = "."

// mintPrompt stores entry's completion state for a prompt opening link, for
// connectorCompletionTTL, and returns the state's ID, which the prompt's
// buttons carry, and the link the prompt shows (promptLink).
func (a *Adapter) mintPrompt(ctx context.Context, entry connectorCompletion, link string) (stateID, shown string, err error) {
	stateID = randomToken()
	if entry.elicitationID == "" && entry.signIn != nil {
		entry.elicitationID = entry.signIn.ElicitationID
	}
	shown, returnKey := a.promptLink(link, stateID)
	continuation, err := json.Marshal(continuationOf(entry))
	if err != nil {
		return "", "", fmt.Errorf("encode prompt continuation: %w", err)
	}
	record := store.PromptRecord{For: entry.slackUser, Continuation: continuation, ExpiresAt: time.Now().Add(connectorCompletionTTL)}
	if returnKey != "" {
		record.ReturnKeySHA256 = returnKeySum(returnKey)
	}
	if err := a.prompts().UpdatePrompt(ctx, stateID, func(p *store.PromptRecord, _ bool) bool {
		*p = record
		return true
	}); err != nil {
		return "", "", fmt.Errorf("store prompt: %w", err)
	}
	return stateID, shown, nil
}

// answerPrompt marks the live, unanswered prompt stateID answered when
// counts says the answer counts, and returns its completion state. ok is
// false when nothing was marked; a store or decoding failure is logged.
func (a *Adapter) answerPrompt(ctx context.Context, stateID string, counts func(p store.PromptRecord, entry connectorCompletion) bool) (connectorCompletion, bool) {
	if stateID == "" {
		return connectorCompletion{}, false
	}
	var taken connectorCompletion
	var ok bool
	var decodeErr error
	err := a.prompts().UpdatePrompt(ctx, stateID, func(p *store.PromptRecord, found bool) bool {
		taken, ok, decodeErr = connectorCompletion{}, false, nil
		if !found || p.Answered {
			return false
		}
		entry, err := completionOf(*p)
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
		return connectorCompletion{}, false
	}
	return taken, ok
}

// takeConnectorAnswer records slackUser's answer to stateID's link, their
// consent or their decline. ok is true only for the first click of the person
// the prompt is for, on a state that is still alive, on any replica.
func (a *Adapter) takeConnectorAnswer(ctx context.Context, slackUser, stateID string) (connectorCompletion, bool) {
	return a.answerPrompt(ctx, stateID, func(p store.PromptRecord, _ connectorCompletion) bool {
		return p.For == slackUser
	})
}

// takeElicitationReturn marks the live, unanswered prompt the return's prompt
// value names answered and returns it. The value is the prompt's ID and its
// return key; the key must match the record's hash. An elicitationID muster
// appended must be the prompt's own; a sign-in's return carries none.
func (a *Adapter) takeElicitationReturn(ctx context.Context, value, elicitationID string) (connectorCompletion, bool) {
	stateID, returnKey, found := strings.Cut(value, returnValueSeparator)
	if !found || returnKey == "" {
		return connectorCompletion{}, false
	}
	return a.answerPrompt(ctx, stateID, func(p store.PromptRecord, entry connectorCompletion) bool {
		if len(p.ReturnKeySHA256) == 0 || subtle.ConstantTimeCompare(p.ReturnKeySHA256, returnKeySum(returnKey)) != 1 {
			return false
		}
		return elicitationID == "" || entry.elicitationID == "" || elicitationID == entry.elicitationID
	})
}

// dropConnectorCompletions marks the prompts named answered, so the buttons
// that carry them continue nothing and say the prompt was answered until the
// prompts expire.
func (a *Adapter) dropConnectorCompletions(ctx context.Context, stateIDs []string) {
	for _, id := range stateIDs {
		err := a.prompts().UpdatePrompt(ctx, id, func(p *store.PromptRecord, found bool) bool {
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
func (a *Adapter) deadPromptNotice(ctx context.Context, slackUser, stateID string) string {
	var record store.PromptRecord
	var found bool
	err := a.prompts().UpdatePrompt(ctx, stateID, func(p *store.PromptRecord, ok bool) bool {
		record, found = *p, ok
		return false
	})
	switch {
	case err != nil || !found:
		return promptGoneNotice
	case record.For != slackUser:
		return ""
	case record.Answered:
		return promptAlreadyContinuedNotice
	}
	return promptGoneNotice
}
