package channels

import (
	"context"
	"fmt"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
)

// usageListTimeout bounds the whole task listing behind one SessionUsage.
const usageListTimeout = 10 * time.Second

// usageListPageSize is the A2A ListTasks page size SessionUsage asks for, the
// largest kagent serves.
const usageListPageSize = 100

// usageListMaxPages caps the pages one SessionUsage reads, so a Session with
// an unbounded task count cannot hold the caller.
const usageListMaxPages = 20

// SessionUsage is the token usage of a thread's current Session, summed from
// the usage its tasks' artifacts record.
type SessionUsage struct {
	// LastTask is the usage of the Session's most recently updated task that
	// reports any.
	LastTask TurnUsage
	// Session is the usage of every task the Session lists.
	Session TurnUsage
	// Partial reports that the listing stopped at usageListMaxPages, so
	// Session counts only the tasks read.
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
		ContextID:        entry.AgentInstanceID,
		PageSize:         usageListPageSize,
		HistoryLength:    new(0),
		IncludeArtifacts: true,
	}
	for page := 0; ; page++ {
		if page == usageListMaxPages {
			usage.Partial = true
			break
		}
		listed, err := f.Agent.ListTasks(ctx, request)
		if err != nil {
			return SessionUsage{}, false, fmt.Errorf("channels: list session tasks: %w", err)
		}
		for _, task := range listed.Tasks {
			taskUsage, ok := artifactUsage(task)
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

// artifactUsage sums the usage task's artifacts record, one count per
// artifact as a turn's stream counts it (eventMapper.taskUsageDeltas).
func artifactUsage(task *a2apkg.Task) (TurnUsage, bool) {
	if task == nil {
		return TurnUsage{}, false
	}
	var (
		total TurnUsage
		ok    bool
	)
	for _, artifact := range task.Artifacts {
		if artifact == nil {
			continue
		}
		if usage := parseTurnUsage(artifact.Metadata); usage != nil {
			total, ok = total.add(*usage), true
		}
	}
	return total, ok
}

func statusTime(task *a2apkg.Task) time.Time {
	if task.Status.Timestamp == nil {
		return time.Time{}
	}
	return *task.Status.Timestamp
}

func (u TurnUsage) add(other TurnUsage) TurnUsage {
	u.InputTokens += other.InputTokens
	u.OutputTokens += other.OutputTokens
	u.TotalTokens += other.TotalTokens
	return u
}
