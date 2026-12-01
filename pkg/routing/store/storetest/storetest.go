// Package storetest holds helpers for tests that put rows in a routing store.
// The store has no plain write: every writer goes through Store.Update.
package storetest

import (
	"context"
	"sync/atomic"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// Put writes e at k through Update, replacing whatever the row held.
func Put(ctx context.Context, s store.Store, k store.Key, e store.Entry) error {
	return s.Update(ctx, k, func(cur *store.Entry, _ bool) bool {
		*cur = e
		return true
	})
}

// Expire replaces the row at k with one that has already expired, which every
// store reads as absent (Valkey removes the key): the stand-in for a row that
// was lost or aged out.
func Expire(ctx context.Context, s store.Store, k store.Key) error {
	return Put(ctx, s, k, store.Entry{LastSeen: time.Unix(1, 0), TTL: time.Nanosecond})
}

// ConflictOnceStore is a store whose next Update, once armed, loses its first
// attempt to another writer, as an Update on a store shared by processes does
// when its compare-and-set fails: mutate runs on the entry as read and its
// result is dropped, the other writer's write is applied, and mutate runs
// again on what the other writer left.
type ConflictOnceStore struct {
	store.Store
	next atomic.Pointer[func(e *store.Entry, found bool) bool]
}

// NewConflictOnceStore wraps s; it behaves as s until armed.
func NewConflictOnceStore(s store.Store) *ConflictOnceStore {
	return &ConflictOnceStore{Store: s}
}

// Arm makes write the other writer's write in the next Update.
func (c *ConflictOnceStore) Arm(write func(e *store.Entry, found bool) bool) {
	c.next.Store(&write)
}

// Update runs mutate twice around the armed write, once; otherwise it is the
// wrapped store's Update.
func (c *ConflictOnceStore) Update(ctx context.Context, k store.Key, mutate func(e *store.Entry, found bool) bool) error {
	write := c.next.Swap(nil)
	if write == nil {
		return c.Store.Update(ctx, k, mutate)
	}
	entry, found, err := c.Get(ctx, k)
	if err != nil {
		return err
	}
	mutate(&entry, found)
	if err := c.Store.Update(ctx, k, *write); err != nil {
		return err
	}
	return c.Store.Update(ctx, k, mutate)
}
