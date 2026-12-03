// Package bolt provides a bbolt-backed implementation of routing.Store.
// Entries survive process restarts; one bucket ("routes") holds the
// canonicalised key -> JSON-encoded entry mapping, a second ("reviews") the
// team-review records by id, a third ("admissions") the admissions of inbound
// events by key.
package bolt

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	bolt "go.etcd.io/bbolt"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// EvictionInterval is how often the background goroutine scans for expired
// entries.
const EvictionInterval = time.Minute

var (
	bucketName       = []byte("routes")
	reviewsBucket    = []byte("reviews")
	admissionsBucket = []byte("admissions")
)

// Store is a bbolt-backed routing store.
type Store struct {
	db *bolt.DB

	stopOnce  sync.Once
	stopEvict chan struct{}
	evictDone chan struct{}
}

// Open opens or creates a bbolt database at path.
func Open(path string) (*Store, error) {
	db, err := bolt.Open(path, 0o600, &bolt.Options{Timeout: 5 * time.Second})
	if err != nil {
		return nil, fmt.Errorf("open bolt %s: %w", path, err)
	}
	if err := db.Update(func(tx *bolt.Tx) error {
		for _, name := range [][]byte{bucketName, reviewsBucket, admissionsBucket} {
			if _, err := tx.CreateBucketIfNotExists(name); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		_ = db.Close()
		return nil, err
	}
	s := &Store{
		db:        db,
		stopEvict: make(chan struct{}),
		evictDone: make(chan struct{}),
	}
	go s.evictLoop()
	return s, nil
}

// Get returns the entry for k, or (_, false, nil) if absent or expired.
func (s *Store) Get(_ context.Context, k store.Key) (store.Entry, bool, error) {
	var e store.Entry
	var found bool
	err := s.db.View(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		v := b.Get([]byte(k.String()))
		if v == nil {
			return nil
		}
		if err := json.Unmarshal(v, &e); err != nil {
			return err
		}
		found = true
		return nil
	})
	if err != nil {
		return store.Entry{}, false, err
	}
	if !found {
		return store.Entry{}, false, nil
	}
	if e.Expired(time.Now()) {
		return store.Entry{}, false, nil
	}
	return e, true, nil
}

// Update applies mutate to the entry at k inside one write transaction, so two
// writers of the same row cannot lose each other's fields. An expired entry is
// presented as absent.
func (s *Store) Update(_ context.Context, k store.Key, mutate func(e *store.Entry, found bool) bool) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucketName)
		var e store.Entry
		found := false
		if v := b.Get([]byte(k.String())); v != nil {
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			found = !e.Expired(time.Now())
		}
		if !found {
			e = store.Entry{}
		}
		if !mutate(&e, found) {
			return nil
		}
		buf, err := json.Marshal(e)
		if err != nil {
			return err
		}
		return b.Put([]byte(k.String()), buf)
	})
}

// List returns every live entry. Expired entries are filtered out but not deleted;
// the background eviction pass handles deletion.
func (s *Store) List(_ context.Context) ([]store.KeyEntry, error) {
	var out []store.KeyEntry
	now := time.Now()
	skipped := 0
	err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucketName).ForEach(func(k, v []byte) error {
			var e store.Entry
			if err := json.Unmarshal(v, &e); err != nil {
				return err
			}
			if e.Expired(now) {
				return nil
			}
			key, err := store.ParseKey(string(k))
			if err != nil {
				skipped++ // a key of an older layout: not this table's any more
				return nil
			}
			out = append(out, store.KeyEntry{Key: key, Entry: e})
			return nil
		})
	})
	store.LogSkippedKeys("bolt", skipped)
	return out, err
}

// PutReview upserts a review record; an expired one is removed instead.
func (s *Store) PutReview(_ context.Context, r store.Review) error {
	if r.Expired(time.Now()) {
		return s.db.Update(func(tx *bolt.Tx) error {
			return tx.Bucket(reviewsBucket).Delete([]byte(r.ID))
		})
	}
	buf, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		return tx.Bucket(reviewsBucket).Put([]byte(r.ID), buf)
	})
}

// GetReview returns the record for id, or (_, false, nil) when absent or expired.
func (s *Store) GetReview(_ context.Context, id string) (store.Review, bool, error) {
	var r store.Review
	found := false
	err := s.db.View(func(tx *bolt.Tx) error {
		v := tx.Bucket(reviewsBucket).Get([]byte(id))
		if v == nil {
			return nil
		}
		if err := json.Unmarshal(v, &r); err != nil {
			return err
		}
		found = !r.Expired(time.Now())
		return nil
	})
	if err != nil || !found {
		return store.Review{}, false, err
	}
	return r, true, nil
}

// UpdateReview applies mutate to the record at id inside one write
// transaction, so no two writers interleave. An expired record is absent.
func (s *Store) UpdateReview(_ context.Context, id string, mutate func(r *store.Review) bool) (bool, error) {
	found := false
	err := s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(reviewsBucket)
		v := b.Get([]byte(id))
		if v == nil {
			return nil
		}
		var r store.Review
		if err := json.Unmarshal(v, &r); err != nil {
			return err
		}
		if r.Expired(time.Now()) {
			return nil
		}
		found = true
		if !mutate(&r) {
			return nil
		}
		buf, err := json.Marshal(r)
		if err != nil {
			return err
		}
		return b.Put([]byte(id), buf)
	})
	return found, err
}

// UpdateAdmission applies mutate to the admission at key inside one write
// transaction, so no two writers interleave. A lapsed admission is absent,
// and one mutate leaves lapsed is removed.
func (s *Store) UpdateAdmission(_ context.Context, key string, mutate func(a *store.Admission, found bool) bool) error {
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(admissionsBucket)
		now := time.Now()
		var a store.Admission
		found := false
		if v := b.Get([]byte(key)); v != nil {
			if err := json.Unmarshal(v, &a); err != nil {
				return err
			}
			found = !a.Lapsed(now)
		}
		if !found {
			a = store.Admission{}
		}
		if !mutate(&a, found) {
			return nil
		}
		if a.Lapsed(now) {
			return b.Delete([]byte(key))
		}
		buf, err := json.Marshal(a)
		if err != nil {
			return err
		}
		return b.Put([]byte(key), buf)
	})
}

// Close stops the eviction goroutine and closes the database.
func (s *Store) Close() error {
	s.stopOnce.Do(func() {
		close(s.stopEvict)
		<-s.evictDone
	})
	return s.db.Close()
}

func (s *Store) evictLoop() {
	defer close(s.evictDone)
	t := time.NewTicker(EvictionInterval)
	defer t.Stop()
	for {
		select {
		case <-s.stopEvict:
			return
		case <-t.C:
			_ = s.evict()
		}
	}
}

// evict scans every bucket and deletes expired entries and reviews and
// lapsed admissions.
func (s *Store) evict() error {
	now := time.Now()
	expiredEntry := func(v []byte) (bool, error) {
		var e store.Entry
		err := json.Unmarshal(v, &e)
		return e.Expired(now), err
	}
	expiredReview := func(v []byte) (bool, error) {
		var r store.Review
		err := json.Unmarshal(v, &r)
		return r.Expired(now), err
	}
	lapsedAdmission := func(v []byte) (bool, error) {
		var a store.Admission
		err := json.Unmarshal(v, &a)
		return a.Lapsed(now), err
	}
	if err := s.evictBucket(bucketName, expiredEntry); err != nil {
		return err
	}
	if err := s.evictBucket(reviewsBucket, expiredReview); err != nil {
		return err
	}
	return s.evictBucket(admissionsBucket, lapsedAdmission)
}

// evictBucket deletes the keys of bucket whose value expired reports stale.
func (s *Store) evictBucket(bucket []byte, expired func(v []byte) (bool, error)) error {
	var toDelete [][]byte
	if err := s.db.View(func(tx *bolt.Tx) error {
		return tx.Bucket(bucket).ForEach(func(k, v []byte) error {
			stale, err := expired(v)
			if err != nil {
				return err
			}
			if stale {
				kc := make([]byte, len(k))
				copy(kc, k)
				toDelete = append(toDelete, kc)
			}
			return nil
		})
	}); err != nil {
		return err
	}
	if len(toDelete) == 0 {
		return nil
	}
	return s.db.Update(func(tx *bolt.Tx) error {
		b := tx.Bucket(bucket)
		for _, k := range toDelete {
			if err := b.Delete(k); err != nil {
				return err
			}
		}
		return nil
	})
}
