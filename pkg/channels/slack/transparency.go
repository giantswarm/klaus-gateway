package slack

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
	"github.com/giantswarm/klaus-gateway/pkg/channels"
)

// threadStateTTL bounds how long per-thread state a replica keeps in memory
// (the tool log, the agent session title) is retained. Entries past the TTL
// are swept opportunistically on insert, so an idle thread's state cannot
// accumulate forever on a long-lived pod.
const threadStateTTL = 24 * time.Hour

// ttlEntry pairs a value with its eviction deadline.
type ttlEntry[V any] struct {
	value   V
	expires time.Time
}

// sweepExpired deletes entries past their deadline. The caller holds the lock
// guarding entries.
func sweepExpired[K comparable, V any](entries map[K]ttlEntry[V], now time.Time) {
	for key, entry := range entries {
		if now.After(entry.expires) {
			delete(entries, key)
		}
	}
}

// markOnce claims key in the throttle map for ttl and reports whether the
// caller won the claim (no live entry existed). Check and set are atomic under
// mu, so concurrent callers act at most once per window; expired siblings are
// swept on insert. entries points at the (possibly nil) map field so the lazy
// init lands back on the adapter.
func markOnce[K comparable](mu *sync.Mutex, entries *map[K]ttlEntry[struct{}], key K, ttl time.Duration) bool {
	now := time.Now()
	mu.Lock()
	defer mu.Unlock()
	if entry, seen := (*entries)[key]; seen && now.Before(entry.expires) {
		return false
	}
	if *entries == nil {
		*entries = make(map[K]ttlEntry[struct{}])
	}
	sweepExpired(*entries, now)
	(*entries)[key] = ttlEntry[struct{}]{expires: now.Add(ttl)}
	return true
}

const usageGuidance = "No token usage recorded for this thread yet. `usage` counts the agent's answers in the thread it is sent in, so it has figures once the agent has answered there."

const usageUnavailableNotice = "Token usage is unavailable right now: the agent controller did not answer. Try again in a moment."

// usageNotPermittedNotice answers a usage the controller refuses: the
// Session's tasks are readable only by its creator and those it is shared with.
const usageNotPermittedNotice = "Token usage of this thread's Session is not available to you: the agent controller shows it only to the person who started the conversation and those it is shared with."

// usageSignInNotice answers a usage from someone with no account link: the
// controller serves a Session's tasks only to a signed-in person.
const usageSignInNotice = "`usage` reads the thread's token usage as you, so it needs your Giant Swarm sign-in. Mention the bot with `login` to sign in."

// usageReport renders the usage reply from the thread's Session as the agent
// controller records it, read as slackUser (ctx carries their token). Any
// replica answers the same: the gateway keeps no usage of its own. A message
// outside a thread the agent answered in, a top-level DM message among them,
// has no Session, so the reply says which thread the command reads.
func (a *Adapter) usageReport(ctx context.Context, slackUser, threadID, channelID string) string {
	msg := channels.InboundMessage{
		Channel:     ChannelName,
		ChannelID:   channelID,
		ThreadID:    threadID,
		SenderID:    slackUser,
		BearerToken: pkga2a.ForwardedTokenFromContext(ctx),
		AgentRef:    a.boundAgentOrDefault(ctx, channelID, threadID),
	}
	a.applySessionOwner(ctx, &msg, threadID, slackUser)
	usage, ok, err := a.gw.SessionUsage(ctx, msg)
	switch {
	case errors.Is(err, a2apkg.ErrUnauthorized):
		return usageNotPermittedNotice
	case err != nil:
		a.Logger.Warn("slack: session usage read failed", "thread", threadID, "error", err)
		return usageUnavailableNotice
	}
	if !ok {
		return usageGuidance
	}
	report := fmt.Sprintf("*Token usage*\n• Last turn — %s\n• Session — %s", formatUsage(usage.LastTask), formatUsage(usage.Session))
	if usage.Partial {
		// The unread tasks may hold the last turn, so it is not shown.
		report = fmt.Sprintf("*Token usage*\n• Session — at least %s, from %d of its %d tasks", formatUsage(usage.Session), usage.TasksRead, usage.TasksTotal)
	}
	if model := a.agentModelLabel(ctx, msg.AgentRef); model != "" {
		report += "\n• Model — " + model
	}
	return report
}

func formatUsage(u channels.TokenUsage) string {
	return fmt.Sprintf("in %d · out %d", u.InputTokens, u.OutputTokens)
}

// AgentModelSource resolves the model id and provider behind an agent.
// Implemented by pkg/a2a.Client from the AgentTemplate's ModelConfig; empty
// strings with a nil error mean the template names no model.
type AgentModelSource interface {
	AgentModel(ctx context.Context, agentRef string) (model, provider string, err error)
}

// agentModelLabel returns "provider/model" (or just the model when the
// provider is not reported) for agentRef — the thread's bound agent, or the
// default — or "" when no model source is configured, the agent exposes no
// model, or the lookup fails. It is looked up as the caller each time: the
// agent is one of theirs only if the controller says so.
func (a *Adapter) agentModelLabel(ctx context.Context, agentRef string) string {
	if a.Models == nil || agentRef == "" {
		return ""
	}
	model, provider, err := a.Models.AgentModel(ctx, agentRef)
	if err != nil {
		a.Logger.Warn("slack: agent model lookup failed", "agent", agentRef, "error", err)
		return ""
	}
	if provider != "" && model != "" {
		return provider + "/" + model
	}
	return model
}

// postStartingFreshNotice tells the thread that its agent starts without the
// earlier conversation. Best-effort.
func (a *Adapter) postStartingFreshNotice(ctx context.Context, slackChannel, threadID string) {
	if _, err := a.apiClient().postNote(ctx, slackChannel, startingFreshNotice, threadID); err != nil {
		a.Logger.Warn("slack: post starting-fresh notice failed", "thread", threadID, "error", err)
	}
}
