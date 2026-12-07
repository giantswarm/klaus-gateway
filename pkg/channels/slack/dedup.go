package slack

import (
	"context"
	"crypto/rand"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

const (
	// inboundPreparationTimeout bounds preparation before Slack is acknowledged. With
	// dedupFinishTimeout it leaves half a second of Slack's 3 s
	// acknowledgement budget to the network and the response.
	inboundPreparationTimeout = 2000 * time.Millisecond
	// dedupFinishTimeout bounds the write of a delivery's outcome after
	// preparation.
	dedupFinishTimeout = 500 * time.Millisecond
	// reservationTTL bounds how long a crashed delivery blocks its retry.
	reservationTTL = 5 * time.Second
	// acceptedTTL covers Slack's default two-hour delivery window.
	acceptedTTL = 2 * time.Hour
	// dedupStoreTimeout bounds one call to the dedup store, so a slow store
	// lets the delivery through within inboundPreparationTimeout instead of failing it.
	dedupStoreTimeout = 500 * time.Millisecond
	// dedupPollInterval bounds reads while another delivery holds a reservation.
	dedupPollInterval = 100 * time.Millisecond
)

// inboundDedup holds deduplication keys until pre-acknowledgement preparation ends.
type inboundDedup struct {
	adapter     *Adapter
	holder      string
	keys        []string
	storeFailed bool
}

func newInboundDedup(adapter *Adapter) *inboundDedup {
	return &inboundDedup{adapter: adapter, holder: rand.Text()}
}

func (a *Adapter) handleInbound(ctx context.Context, event slackInnerEvent, eventID string) (func(context.Context), error) {
	ctx, cancel := context.WithTimeout(ctx, inboundPreparationTimeout)
	defer cancel()
	dedup := newInboundDedup(a)
	accepted := false
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), dedupFinishTimeout)
		defer cancel()
		dedup.finish(ctx, accepted)
	}()
	next, err := a.prepareInbound(ctx, event, eventID, dedup)
	if err == nil {
		err = ctx.Err()
	}
	accepted = err == nil
	return next, err
}

// reserve waits for another delivery's reservation to resolve within ctx.
// Accepted deliveries are duplicates; a store failure bypasses deduplication.
func (a *inboundDedup) reserve(ctx context.Context, key string) (bool, error) {
	if key == "" || a.storeFailed {
		return false, nil
	}
	for {
		var accepted, heldByOther bool
		storeContext, cancel := context.WithTimeout(ctx, dedupStoreTimeout)
		err := a.adapter.dedup().UpdateDedup(storeContext, key, func(rec *store.DedupRecord, found bool) bool {
			accepted = found && rec.Accepted
			heldByOther = found && !rec.Accepted && rec.Holder != a.holder
			if found {
				return false
			}
			*rec = store.DedupRecord{Holder: a.holder, ExpiresAt: time.Now().Add(reservationTTL)}
			return true
		})
		cancel()
		if err == nil && !accepted && !heldByOther && !slices.Contains(a.keys, key) {
			a.keys = append(a.keys, key)
		}
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case err != nil:
			a.storeFailed = true
			a.adapter.Logger.Warn("slack: dedup store failed, delivery let through undeduplicated", "key", key, "error", err)
			return false, nil
		case accepted:
			return true, nil
		case !heldByOther:
			return false, nil
		}
		select {
		case <-time.After(dedupPollInterval):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// finish retains accepted keys and releases failed reservations owned by this delivery.
func (a *inboundDedup) finish(ctx context.Context, accepted bool) {
	for _, key := range a.keys {
		err := a.adapter.dedup().UpdateDedup(ctx, key, func(rec *store.DedupRecord, found bool) bool {
			if accepted {
				*rec = store.DedupRecord{Accepted: true, ExpiresAt: time.Now().Add(acceptedTTL)}
				return true
			}
			if !found || rec.Holder != a.holder {
				return false
			}
			*rec = store.DedupRecord{}
			return true
		})
		if err != nil {
			a.adapter.Logger.Warn("slack: dedup store failed to record the outcome", "key", key, "accepted", accepted, "error", err)
		}
	}
}

func (a *Adapter) dedup() store.DedupStore {
	if a.Dedup != nil {
		return a.Dedup
	}
	return a.localStore()
}

// The once-per-window notices markNoticeOnce marks, one key space each.
const (
	noticeDMRedirect        = "dm-redirect"
	noticeAssistantGreeting = "assistant-greeting"
	noticeChannelNotServed  = "channel-not-served"
	noticeParkedDropped     = "parked-dropped"
	noticeMuteDropped       = "mute-dropped"
)

// markNoticeOnce is markOnce in the dedup store: it marks the notice kind for
// key for window and reports whether no live mark existed, on every process
// sharing the store. When the store fails the mark falls back to this
// process's memory, so a person may hear the notice once per process but is
// never left without it.
func (a *Adapter) markNoticeOnce(ctx context.Context, kind, key string, window time.Duration) bool {
	ctx, cancel := context.WithTimeout(ctx, dedupStoreTimeout)
	defer cancel()
	marked := false
	mark := func(rec *store.DedupRecord, found bool) bool {
		marked = !found
		if found {
			return false
		}
		*rec = store.DedupRecord{ExpiresAt: time.Now().Add(window)}
		return true
	}
	key = "notice\x00" + kind + "\x00" + key
	if err := a.dedup().UpdateDedup(ctx, key, mark); err != nil {
		a.Logger.Warn("slack: dedup store failed, notice marked in this process only", "notice", kind, "error", err)
		_ = a.localStore().UpdateDedup(ctx, key, mark)
	}
	return marked
}

func messageDedupKey(channel, timestamp string) string {
	return "msg\x00" + channel + "\x00" + timestamp
}
