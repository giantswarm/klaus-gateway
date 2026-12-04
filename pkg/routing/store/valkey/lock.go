package valkey

import (
	"context"
	"fmt"
	"sync"

	"github.com/valkey-io/valkey-go/valkeylock"
)

// lockSuffix replaces routeSuffix in the routing prefix to name the lock
// keys; valkeylock appends ":<n>:<name>" itself.
const lockSuffix = "lock"

// Locker takes locks by name across every process sharing the store's
// server: valkeylock, the Redis distributed lock pattern, with one key per
// lock (KeyMajority 1, for one server). A lock is held through the context
// valkeylock returns, extended while it is held and cancelled the moment it
// is lost; cancelling it releases the lock. Nothing is dialed until the
// first lock, as for the store, so a server that is down at start fails that
// call rather than the process.
type Locker struct {
	option valkeylock.LockerOption

	mu     sync.Mutex
	locker valkeylock.Locker
	closed bool
}

// Locker returns the store's Locker: its server and credentials, its keys
// next to the routing keys under the routing prefix with "route:" swapped
// for "lock". The store's Close closes it.
func (s *Store) Locker() *Locker {
	return s.locker
}

func newLocker(opts Options, keyPrefix string) *Locker {
	return &Locker{option: valkeylock.LockerOption{
		ClientOption: opts.clientOption(),
		KeyPrefix:    keyPrefix,
		KeyMajority:  1,
	}}
}

// TryWithContext takes the lock name when no process holds it, and fails
// with valkeylock.ErrNotLocked when one does.
func (l *Locker) TryWithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	locker, err := l.connect()
	if err != nil {
		return nil, nil, err
	}
	return locker.TryWithContext(ctx, name)
}

// WithContext takes the lock name, waiting within ctx for the process that
// holds it to release it or lose it.
func (l *Locker) WithContext(ctx context.Context, name string) (context.Context, context.CancelFunc, error) {
	locker, err := l.connect()
	if err != nil {
		return nil, nil, err
	}
	return locker.WithContext(ctx, name)
}

func (l *Locker) connect() (valkeylock.Locker, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return nil, valkeylock.ErrLockerClosed
	}
	if l.locker == nil {
		locker, err := valkeylock.NewLocker(l.option)
		if err != nil {
			return nil, fmt.Errorf("valkey: connect locker %s: %w", l.option.ClientOption.InitAddress[0], err)
		}
		l.locker = locker
	}
	return l.locker, nil
}

// Close closes the connection. A lock still held is not released: it lapses
// once its validity runs out, so a holder releases its locks before.
func (l *Locker) Close() {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.locker != nil {
		l.locker.Close()
		l.locker = nil
	}
}
