package bolt

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

func TestEvictionPreservesConcurrentRenewal(t *testing.T) {
	backend, err := Open(t.TempDir() + "/routing.bolt")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, backend.Close()) })
	key := []byte("Ev1")
	expired, err := json.Marshal(store.DedupRecord{Holder: "old", ExpiresAt: time.Now().Add(-time.Hour)})
	require.NoError(t, err)
	live, err := json.Marshal(store.DedupRecord{Holder: "new", ExpiresAt: time.Now().Add(time.Hour)})
	require.NoError(t, err)
	require.NoError(t, backend.db.Update(func(transaction *bolt.Tx) error {
		return transaction.Bucket(dedupBucket).Put(key, expired)
	}))
	scanned := make(chan struct{})
	resume := make(chan struct{})
	evicted := make(chan error, 1)
	go func() {
		evicted <- backend.evictBucket(dedupBucket, func(value []byte) (bool, error) {
			close(scanned)
			<-resume
			var record store.DedupRecord
			decodeError := json.Unmarshal(value, &record)
			return record.Expired(time.Now()), decodeError
		})
	}()
	<-scanned
	writeStarted := make(chan struct{})
	renewed := make(chan error, 1)
	go func() {
		renewed <- backend.db.Update(func(transaction *bolt.Tx) error {
			close(writeStarted)
			return transaction.Bucket(dedupBucket).Put(key, live)
		})
	}()
	select {
	case <-writeStarted:
	case <-time.After(200 * time.Millisecond):
	}
	close(resume)
	require.NoError(t, <-evicted)
	require.NoError(t, <-renewed)
	require.NoError(t, backend.UpdateDedup(t.Context(), string(key), func(record *store.DedupRecord, found bool) bool {
		require.True(t, found)
		require.Equal(t, "new", record.Holder)
		return false
	}))
}
