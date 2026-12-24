package channels

import (
	"context"
	"fmt"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"

	pkga2a "github.com/giantswarm/klaus-gateway/pkg/a2a"
)

// usageListTimeout bounds the whole task listing behind one SessionUsage.
const usageListTimeout = 10 * time.Second

// usageListPageSize is the A2A ListTasks page size SessionUsage asks for,
// the largest the specification allows (A2A §3.1.4, pageSize 1 to 100). A
// server may return fewer to keep a page within its message size limit.
const usageListPageSize = 100

// usageListMaxPages caps the pages one SessionUsage reads, so a Session with
// an unbounded task count cannot hold the caller.
const usageListMaxPages = 20

// SessionUsage is the token usage of a thread's current Session, summed from
// the task-lifetime usage each of its tasks records (pkga2a.UsageExtensionURI).
type SessionUsage struct {
	// LastTask is the usage of the most recently updated task that records
	// any. It is zero when Partial: A2A §3.1.4 lists the most recently
	// updated tasks first, but kagent lists them oldest first
	// (kagent-dev/kagent#3789), so the tasks left unread may hold it.
	LastTask TokenUsage
	// Session is the usage of every task read.
	Session TokenUsage
	// TasksRead is how many of the Session's tasks were read, and TasksTotal
	// how many the controller reports it has (ListTasksResponse.totalSize).
	TasksRead, TasksTotal int
	// Partial reports that the listing stopped at usageListMaxPages with
	// tasks left unread.
	Partial bool
}

// SessionUsage reads msg's thread's Session usage from the controller with
// A2A ListTasks, as msg's caller. It reports false when the thread has no
// Session or none of its tasks records usage.
func (f *Facade) SessionUsage(ctx context.Context, msg InboundMessage) (SessionUsage, bool, error) {
	if f == nil || f.Agent == nil || f.Routes == nil {
		return SessionUsage{}, false, nil
	}
	entry, found, err := f.Routes.Get(ctx, threadKey(msg.Channel, msg.ChannelID, msg.ThreadID))
	if err != nil {
		return SessionUsage{}, false, fmt.Errorf("channels: read session binding: %w", err)
	}
	if !found || entry.AgentInstanceID == "" {
		return SessionUsage{}, false, nil
	}
	if msg.AgentRef == "" {
		msg.AgentRef = entry.AgentRef
	}
	ctx = withCallerAuth(ctx, msg)
	ctx, err = f.withShare(ctx, msg, entry.AgentInstanceID)
	if err != nil {
		return SessionUsage{}, false, err
	}
	ctx, cancel := context.WithTimeout(ctx, usageListTimeout)
	defer cancel()

	var (
		usage    SessionUsage
		reported bool
		lastAt   time.Time
	)
	request := &a2apkg.ListTasksRequest{
		ContextID:     entry.AgentInstanceID,
		PageSize:      usageListPageSize,
		HistoryLength: new(0),
	}
	for page := 0; ; page++ {
		if page == usageListMaxPages {
			usage.Partial, usage.LastTask = true, TokenUsage{}
			break
		}
		listed, err := f.Agent.ListTasks(ctx, request)
		if err != nil {
			return SessionUsage{}, false, fmt.Errorf("channels: list session tasks: %w", err)
		}
		usage.TasksRead += len(listed.Tasks)
		usage.TasksTotal = max(listed.TotalSize, usage.TasksRead)
		for _, task := range listed.Tasks {
			if task == nil {
				continue
			}
			taskUsage, ok := usageOf(task.Metadata)
			if !ok {
				continue
			}
			usage.Session = usage.Session.add(taskUsage)
			if at := statusTime(task); !reported || !at.Before(lastAt) {
				usage.LastTask, lastAt = taskUsage, at
			}
			reported = true
		}
		if listed.NextPageToken == "" {
			break
		}
		request.PageToken = listed.NextPageToken
	}
	return usage, reported, nil
}

// usageOf reads the task-lifetime token usage kagent's usage extension stores
// in md. Reasoning tokens are generated tokens, so they count as output.
func usageOf(md map[string]any) (TokenUsage, bool) {
	usage, ok := pkga2a.UsageFromMetadata(md)
	if !ok {
		return TokenUsage{}, false
	}
	return TokenUsage{
		InputTokens:  int(usage.InputTokens),
		OutputTokens: int(usage.OutputTokens + usage.ReasoningTokens),
		TotalTokens:  int(usage.TotalTokens),
	}, true
}

func statusTime(task *a2apkg.Task) time.Time {
	if task.Status.Timestamp == nil {
		return time.Time{}
	}
	return *task.Status.Timestamp
}

// since is what u adds to an earlier total of the same task, no count below
// zero.
func (u TokenUsage) since(earlier TokenUsage) TokenUsage {
	return TokenUsage{
		InputTokens:  max(u.InputTokens-earlier.InputTokens, 0),
		OutputTokens: max(u.OutputTokens-earlier.OutputTokens, 0),
		TotalTokens:  max(u.TotalTokens-earlier.TotalTokens, 0),
	}
}

func (u TokenUsage) add(other TokenUsage) TokenUsage {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.TotalTokens += other.TotalTokens
	return u
}
