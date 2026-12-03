// Package memory provides an in-process implementation of routing.Store.
// It is the default in tests and in single-instance deployments where the
// routing table can be rebuilt from channel adapters on restart.
package memory

import (
	"context"
	"sync"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// EvictionInterval is how often the background goroutine scans for expired
// entries.
const EvictionInterval = time.Minute

// Store is a concurrency-safe in-memory routing store with TTL eviction.
type Store struct {
	mu         sync.RWMutex
	data       map[string]store.Entry
	reviews    map[string]store.Review
	admissions map[string]store.Admission
	now        func() time.Time

	evictOnce sync.Once
	stopEvict chan struct{}
	evictDone chan struct{}
}

// New returns an empty Store.
func New() *Store {
	return &Store{
		data:       make(map[string]store.Entry),
		reviews:    make(map[string]store.Review),
		admissions: make(map[string]store.Admission),
		now:        time.Now,
		stopEvict:  make(chan struct{}),
		evictDone:  make(chan struct{}),
	}
}

// Get looks up an entry. Returns (_, false, nil) when absent or expired.
func (s *Store) Get(_ context.Context, k store.Key) (store.Entry, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	e, ok := s.data[k.String()]
	if !ok {
		return store.Entry{}, false, nil
	}
	if e.Expired(s.now()) {
		return store.Entry{}, false, nil
	}
	return e, true, nil
}

// Update applies mutate to the entry at k under the store's lock, so two
// writers of the same row cannot lose each other's fields. An expired entry is
// presented as absent.
func (s *Store) Update(_ context.Context, k store.Key, mutate func(e *store.Entry, found bool) bool) error {
	s.mu.Lock()
	e, found := s.data[k.String()]
	if found && e.Expired(s.now()) {
		e, found = store.Entry{}, false
	}
	if !found {
		e = store.Entry{}
	}
	changed := mutate(&e, found)
	if changed {
		s.data[k.String()] = e
	}
	s.mu.Unlock()
	if changed {
		s.evictOnce.Do(s.startEvict)
	}
	return nil
}

// List returns every live entry.
func (s *Store) List(_ context.Context) ([]store.KeyEntry, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	out := make([]store.KeyEntry, 0, len(s.data))
	now := s.now()
	skipped := 0
	for ks, e := range s.data {
		if e.Expired(now) {
			continue
		}
		k, err := store.ParseKey(ks)
		if err != nil {
			skipped++ // a key of an older layout: not this table's any more
			continue
		}
		out = append(out, store.KeyEntry{Key: k, Entry: e})
	}
	store.LogSkippedKeys("memory", skipped)
	return out, nil
}

// PutReview upserts a review record; an expired one is removed instead.
func (s *Store) PutReview(_ context.Context, r store.Review) error {
	s.mu.Lock()
	if r.Expired(s.now()) {
		delete(s.reviews, r.ID)
	} else {
		s.reviews[r.ID] = r
	}
	s.mu.Unlock()
	s.evictOnce.Do(s.startEvict)
	return nil
}

// GetReview returns the record for id, or (_, false, nil) when absent or expired.
func (s *Store) GetReview(_ context.Context, id string) (store.Review, bool, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r, ok := s.reviews[id]
	if !ok || r.Expired(s.now()) {
		return store.Review{}, false, nil
	}
	return r, true, nil
}

// UpdateReview applies mutate to the record at id under the store's lock, so
// no two writers interleave. An expired record is absent.
func (s *Store) UpdateReview(_ context.Context, id string, mutate func(r *store.Review) bool) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.reviews[id]
	if !ok || r.Expired(s.now()) {
		return false, nil
	}
	if mutate(&r) {
		s.reviews[id] = r
	}
	return true, nil
}

// UpdateAdmission applies mutate to the admission at key under the store's
// lock, so no two writers interleave. A lapsed admission is absent, and one
// mutate leaves lapsed is removed.
func (s *Store) UpdateAdmission(_ context.Context, key string, mutate func(a *store.Admission, found bool) bool) error {
	s.mu.Lock()
	now := s.now()
	a, found := s.admissions[key]
	if found && a.Lapsed(now) {
		a, found = store.Admission{}, false
	}
	changed := mutate(&a, found)
	if changed {
		if a.Lapsed(now) {
			delete(s.admissions, key)
		} else {
			s.admissions[key] = a
		}
	}
	s.mu.Unlock()
	if changed {
		s.evictOnce.Do(s.startEvict)
	}
	return nil
}

// Close stops the eviction goroutine and releases resources.
func (s *Store) Close() error {
	select {
	case <-s.stopEvict:
		return nil
	default:
	}
	close(s.stopEvict)
	// Only wait for the goroutine if it was ever started.
	started := true
	s.evictOnce.Do(func() { started = false })
	if started {
		<-s.evictDone
	}
	return nil
}

func (s *Store) startEvict() {
	go func() {
		defer close(s.evictDone)
		t := time.NewTicker(EvictionInterval)
		defer t.Stop()
		for {
			select {
			case <-s.stopEvict:
				return
			case <-t.C:
				s.evict()
			}
		}
	}()
}

func (s *Store) evict() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for k, e := range s.data {
		if e.Expired(now) {
			delete(s.data, k)
		}
	}
	for id, r := range s.reviews {
		if r.Expired(now) {
			delete(s.reviews, id)
		}
	}
	for key, a := range s.admissions {
		if a.Lapsed(now) {
			delete(s.admissions, key)
		}
	}
}

// SetNowFunc is a test hook to override the clock.
func (s *Store) SetNowFunc(f func() time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.now = f
}
