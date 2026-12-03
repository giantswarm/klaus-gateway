package slack

import (
	"context"
	"crypto/rand"
	"slices"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

const (
	// inboundAdmissionTimeout bounds an event's admission: the part of its
	// handling that runs before Slack is answered.
	inboundAdmissionTimeout = 2500 * time.Millisecond
	// admissionFinishTimeout bounds recording an admission's outcome: what
	// is left of Slack's 3 s acknowledgement budget.
	admissionFinishTimeout = 500 * time.Millisecond
	// admissionLeaseTTL is how long an admission holds a key: twice the bound
	// on an admission, so a live holder always finishes first, and a holder
	// that died stops blocking the key well before Slack's next retry.
	admissionLeaseTTL = 2 * inboundAdmissionTimeout
	// admittedTTL is how long an admitted key guards against duplicates.
	// Slack redelivers an event within an hour at most.
	admittedTTL = time.Hour
	// admissionPollInterval is how often a delivery whose key another
	// admission holds reads the key again.
	admissionPollInterval = 100 * time.Millisecond
)

// inboundAdmission is one delivery's admission: the keys it reserved in the
// admission store, under its own holder name.
type inboundAdmission struct {
	adapter *Adapter
	holder  string
	keys    []string
}

func newInboundAdmission(adapter *Adapter) *inboundAdmission {
	return &inboundAdmission{adapter: adapter, holder: rand.Text()}
}

func (a *Adapter) handleInbound(ctx context.Context, event slackInnerEvent, eventID string) (func(context.Context), error) {
	ctx, cancel := context.WithTimeout(ctx, inboundAdmissionTimeout)
	defer cancel()
	admission := newInboundAdmission(a)
	committed := false
	defer func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), admissionFinishTimeout)
		defer cancel()
		admission.finish(ctx, committed)
	}()
	next, err := a.prepareInbound(ctx, event, eventID, admission)
	if err == nil {
		err = ctx.Err()
	}
	committed = err == nil
	return next, err
}

// reserve takes key for this admission in the admission store, so no other
// delivery of the same event or message, on this process or another one
// sharing the store, runs it too. It reports a duplicate when the key was
// admitted already. A key another admission holds is read again until that
// admission finishes or its lease lapses, within ctx: its outcome decides
// whether this delivery is a duplicate. A store that fails lets the delivery
// through: a duplicate turn is better than a dropped message.
func (a *inboundAdmission) reserve(ctx context.Context, key string) (bool, error) {
	if key == "" {
		return false, nil
	}
	for {
		var admitted, heldByOther bool
		err := a.adapter.admissions().UpdateAdmission(ctx, key, func(rec *store.Admission, found bool) bool {
			admitted = found && rec.Admitted
			heldByOther = found && !rec.Admitted && rec.Holder != a.holder
			if found {
				return false
			}
			*rec = store.Admission{Holder: a.holder, Until: time.Now().Add(admissionLeaseTTL)}
			return true
		})
		switch {
		case ctx.Err() != nil:
			return false, ctx.Err()
		case err != nil:
			a.adapter.Logger.Warn("slack: admission store failed, delivery let through undeduplicated", "key", key, "error", err)
			return false, nil
		case admitted:
			return true, nil
		case !heldByOther:
			if !slices.Contains(a.keys, key) {
				a.keys = append(a.keys, key)
			}
			return false, nil
		}
		select {
		case <-time.After(admissionPollInterval):
		case <-ctx.Done():
			return false, ctx.Err()
		}
	}
}

// finish records the admission's outcome on every key it holds: admitted
// keys guard against duplicates for admittedTTL; the keys of a failed
// admission are released so Slack's retry can admit the event. A key whose
// lease lapsed and another admission took is left to that admission on
// failure. A store that fails leaves the key to lapse with its lease.
func (a *inboundAdmission) finish(ctx context.Context, committed bool) {
	for _, key := range a.keys {
		err := a.adapter.admissions().UpdateAdmission(ctx, key, func(rec *store.Admission, found bool) bool {
			if committed {
				*rec = store.Admission{Admitted: true, Until: time.Now().Add(admittedTTL)}
				return true
			}
			if !found || rec.Holder != a.holder {
				return false
			}
			*rec = store.Admission{}
			return true
		})
		if err != nil {
			a.adapter.Logger.Warn("slack: admission store failed to record the outcome", "key", key, "admitted", committed, "error", err)
		}
	}
}

// admissions returns the store the admissions of inbound events live in:
// Adapter.Admissions, the gateway's store, or localStore for an adapter given
// none.
func (a *Adapter) admissions() store.AdmissionStore {
	if a.Admissions != nil {
		return a.Admissions
	}
	return a.localStore()
}

func messageDedupKey(channel, timestamp string) string {
	return "msg\x00" + channel + "\x00" + timestamp
}
