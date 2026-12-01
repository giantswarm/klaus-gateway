package slack

import (
	"context"
	"time"
)

const inboundAdmissionTimeout = 2500 * time.Millisecond

type inboundAdmission struct {
	adapter *Adapter
	keys    []string
	done    chan struct{}
}

func (a *Adapter) handleInbound(ctx context.Context, event slackInnerEvent, eventID string) (func(context.Context), error) {
	ctx, cancel := context.WithTimeout(ctx, inboundAdmissionTimeout)
	defer cancel()
	admission := &inboundAdmission{adapter: a, done: make(chan struct{})}
	committed := false
	defer func() { admission.finish(committed) }()
	next, err := a.prepareInbound(ctx, event, eventID, admission)
	if err == nil {
		err = ctx.Err()
	}
	committed = err == nil
	return next, err
}

func (a *inboundAdmission) reserve(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	adapter := a.adapter
	for {
		adapter.seenEventsMu.Lock()
		if expiry, found := adapter.seenEvents[key]; found && time.Now().Before(expiry) {
			adapter.seenEventsMu.Unlock()
			return true, nil
		}
		pending := adapter.pendingAdmissions[key]
		if pending == a {
			adapter.seenEventsMu.Unlock()
			return false, nil
		}
		if pending == nil {
			if adapter.pendingAdmissions == nil {
				adapter.pendingAdmissions = make(map[string]*inboundAdmission)
			}
			adapter.pendingAdmissions[key] = a
			a.keys = append(a.keys, key)
			adapter.seenEventsMu.Unlock()
			return false, nil
		}
		adapter.seenEventsMu.Unlock()
		select {
		case <-pending.done:
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

func (a *inboundAdmission) finish(committed bool) {
	adapter := a.adapter
	adapter.seenEventsMu.Lock()
	defer adapter.seenEventsMu.Unlock()
	now := time.Now()
	if committed && len(a.keys) > 0 {
		if adapter.seenEvents == nil {
			adapter.seenEvents = make(map[string]time.Time)
		}
		for key, expiry := range adapter.seenEvents {
			if !now.Before(expiry) {
				delete(adapter.seenEvents, key)
			}
		}
	}
	for _, key := range a.keys {
		if committed {
			adapter.seenEvents[key] = now.Add(seenEventTTL)
		}
		delete(adapter.pendingAdmissions, key)
	}
	close(a.done)
}

func messageDedupKey(channel, timestamp string) string {
	return "msg\x00" + channel + "\x00" + timestamp
}
