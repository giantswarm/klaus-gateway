package slack

import (
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
)

// Test hooks: the external test package builds adapters around a shared
// in-process recorder to simulate a restart with a surviving store.

type MemoryRecorder = channels.Facade

func NewMemoryRecorder() *MemoryRecorder { return newMemoryRecorder() }

// newMemoryRecorder is a gateway for tests: the Facade's own row logic over a
// memory store, with the default thread lifetime and no kagent client, so
// every turn, resume and session call answers "not available".
func newMemoryRecorder() *channels.Facade {
	return &channels.Facade{Routes: memory.New(), ThreadTTL: channels.DefaultThreadTTL}
}

// ThreadIdle reports whether all turn slots and inbox drainers with threadID
// are idle, including messages parked behind a prompt.
func (a *Adapter) ThreadIdle(threadID string) bool {
	a.threadsMu.Lock()
	for key, state := range a.threads {
		if key.ThreadID == threadID && state.slot != nil {
			a.threadsMu.Unlock()
			return false
		}
	}
	a.threadsMu.Unlock()
	a.inboxMu.Lock()
	defer a.inboxMu.Unlock()
	for key, state := range a.inboxes {
		if key.ThreadID == threadID && state.draining {
			return false
		}
	}
	return true
}

// FlowWait re-exports the flow tests' wait budget for the external test
// package, so the value and its rationale live in one place.
const FlowWait = flowWait

// SetRecoverBackoff shortens the start-up recovery's backoff (first wait, cap,
// whole window) for t, so a test drives retries and the give-up in
// milliseconds. The tests of this package do not run in parallel.
func SetRecoverBackoff(t interface{ Cleanup(func()) }, delay, maxDelay, window time.Duration) {
	oldDelay, oldMax, oldWindow := recoverRetryDelay, recoverRetryMax, recoverWindow
	recoverRetryDelay, recoverRetryMax, recoverWindow = delay, maxDelay, window
	t.Cleanup(func() { recoverRetryDelay, recoverRetryMax, recoverWindow = oldDelay, oldMax, oldWindow })
}

// WaitHeldRestored blocks until Open's restore of the held thread state
// has read the rows back, so a test acts on the restored state.
func (a *Adapter) WaitHeldRestored() {
	if ch := a.heldRestored.Load(); ch != nil {
		<-*ch
	}
}
