package bolt_test

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	bolt "go.etcd.io/bbolt"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	boltstore "github.com/giantswarm/klaus-gateway/pkg/routing/store/bolt"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
)

// A thread's kagent binding carries the task in flight and the channel's
// resume data across a restart: that record is what lets the next process
// deliver the turn's result.
func TestPersistence_InFlightTask(t *testing.T) {
	path := t.TempDir() + "/routes.bolt"
	ctx := context.Background()

	s1, err := boltstore.Open(path)
	require.NoError(t, err)
	k := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "1700.0001"}
	require.NoError(t, storetest.Put(ctx, s1, k, store.Entry{
		AgentRef: "sre", AgentInstanceID: "inst-1", TaskID: "task-7",
		Recovery:  map[string]string{"slack_user": "U1", "message_ts": "1700.0001"},
		CreatedAt: time.Now(), LastSeen: time.Now(),
	}))
	require.NoError(t, s1.Close())

	s2, err := boltstore.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = s2.Close() })

	got, ok, err := s2.Get(ctx, k)
	require.NoError(t, err)
	require.True(t, ok)
	require.Equal(t, "sre", got.AgentRef)
	require.Equal(t, "inst-1", got.AgentInstanceID)
	require.Equal(t, "task-7", got.TaskID)
	require.Equal(t, map[string]string{"slack_user": "U1", "message_ts": "1700.0001"}, got.Recovery)
}

// A database a 4.22.4 gateway wrote keeps its elicitation prompts in a
// "prompts" bucket; their 30 minutes make them not worth moving, so the
// bucket is dropped when the store opens.
func TestOpen_DropsThe4224PromptsBucket(t *testing.T) {
	path := t.TempDir() + "/routes.bolt"
	db, err := bolt.Open(path, 0o600, nil)
	require.NoError(t, err)
	require.NoError(t, db.Update(func(tx *bolt.Tx) error {
		b, err := tx.CreateBucket([]byte("prompts"))
		if err != nil {
			return err
		}
		return b.Put([]byte("P1"), []byte(`{"user_id":"U1"}`))
	}))
	require.NoError(t, db.Close())

	s, err := boltstore.Open(path)
	require.NoError(t, err)
	require.NoError(t, s.Close())

	db, err = bolt.Open(path, 0o600, nil)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	require.NoError(t, db.View(func(tx *bolt.Tx) error {
		require.Nil(t, tx.Bucket([]byte("prompts")), "the 4.22.4 bucket is gone")
		require.NotNil(t, tx.Bucket([]byte("elicitations")))
		return nil
	}))
}
