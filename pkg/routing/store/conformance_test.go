package store_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	boltstore "github.com/giantswarm/klaus-gateway/pkg/routing/store/bolt"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/storetest"
	valkeystore "github.com/giantswarm/klaus-gateway/pkg/routing/store/valkey"
)

const channelSlack = "slack"

// runConformance exercises the Store contract. Every backend must pass.
func runConformance(t *testing.T, factory func(t *testing.T) store.Store) {
	t.Helper()

	t.Run("put-get-expire", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "c1", ThreadID: "t1"}
		e := store.Entry{AgentInstanceID: "i1", CreatedAt: time.Now(), LastSeen: time.Now(), TTL: time.Hour}

		_, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.False(t, ok)

		require.NoError(t, storetest.Put(ctx, s, k, e))
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, e.AgentInstanceID, got.AgentInstanceID)

		require.NoError(t, storetest.Expire(ctx, s, k))
		_, ok, err = s.Get(ctx, k)
		require.NoError(t, err)
		require.False(t, ok)
	})

	t.Run("list", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		keys := []store.Key{
			{Channel: channelSlack, ChannelID: "c1", ThreadID: "t1"},
			{Channel: "slack", ChannelID: "c2", ThreadID: "t2"},
		}
		for _, k := range keys {
			require.NoError(t, storetest.Put(ctx, s, k, store.Entry{
				AgentInstanceID: "inst", CreatedAt: time.Now(), LastSeen: time.Now(), TTL: time.Hour,
			}))
		}
		entries, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, entries, 2)
	})

	t.Run("keys-with-pipes-round-trip", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "c|pipe", ThreadID: `t\back`}
		require.NoError(t, storetest.Put(ctx, s, k, store.Entry{AgentInstanceID: "inst", LastSeen: time.Now(), TTL: time.Hour}))
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "inst", got.AgentInstanceID)
	})

	t.Run("session-round-trip", func(t *testing.T) {
		// A thread is bound to a Session; the id must survive the
		// backend's serialisation.
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: "slack", ChannelID: "C1", ThreadID: "1700000000.000100"}
		e := store.Entry{AgentInstanceID: "0192f1c2-7d1e-7a3b-9c4d-5e6f7a8b9c0d", CreatedAt: time.Now(), LastSeen: time.Now()}

		require.NoError(t, storetest.Put(ctx, s, k, e))
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, e.AgentInstanceID, got.AgentInstanceID)

		entries, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, k, entries[0].Key)
		require.Equal(t, e.AgentInstanceID, entries[0].Entry.AgentInstanceID)
	})

	t.Run("one-row-per-thread", func(t *testing.T) {
		// A thread has one row: the agent it is bound to, the Session and
		// the task in flight on it, and the channel's initiator and grants.
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "1700000000.000100"}
		now := time.Now().UTC().Truncate(time.Second)
		in := store.Entry{
			AgentRef: "kagent/sre-agent", AgentInstanceID: "i-1", TaskID: "task-7",
			Recovery: map[string]string{"slack_user": "U1"},
			DeliveryProgress: store.DeliveryProgress{
				TextLen: 42, StreamTS: "1700000000.000200", StreamLen: 30,
			},
			Initiator: "U1", Granted: []string{"U2", "U3"},
			CreatedAt: now, LastSeen: now, TTL: 30 * 24 * time.Hour,
		}
		require.NoError(t, storetest.Put(ctx, s, k, in))
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, in.AgentRef, got.AgentRef)
		require.Equal(t, in.AgentInstanceID, got.AgentInstanceID)
		require.Equal(t, in.TaskID, got.TaskID)
		require.Equal(t, in.Recovery, got.Recovery)
		require.Equal(t, in.DeliveryProgress, got.DeliveryProgress)
		require.Equal(t, in.Initiator, got.Initiator)
		require.Equal(t, in.Granted, got.Granted)

		entries, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, entries, 1)
		require.Equal(t, k, entries[0].Key)
		require.Equal(t, in.AgentInstanceID, entries[0].Entry.AgentInstanceID)
		require.Equal(t, in.Initiator, entries[0].Entry.Initiator)
	})

	t.Run("workspace-choice-round-trip", func(t *testing.T) {
		// A thread's workspace choice is three states: a workspace, an
		// explicit none, and not asked yet. Each must read back as written.
		s := factory(t)
		ctx := context.Background()
		for name, ws := range map[string]*store.WorkspaceChoice{
			"chosen": {Namespace: "kagent", Name: "klaus-dev"},
			"none":   {None: true},
			"unset":  nil,
		} {
			k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: name}
			require.NoError(t, storetest.Put(ctx, s, k, store.Entry{
				AgentRef: "kagent/worker", AgentInstanceID: "i-" + name, Workspace: ws,
				LastSeen: time.Now(), TTL: time.Hour,
			}))
			got, ok, err := s.Get(ctx, k)
			require.NoError(t, err)
			require.True(t, ok)
			require.Equal(t, ws, got.Workspace, name)
		}
		entries, err := s.List(ctx)
		require.NoError(t, err)
		require.Len(t, entries, 3)
		for _, ke := range entries {
			require.Equal(t, ke.Key.ThreadID == "unset", ke.Entry.Workspace == nil, ke.Key.ThreadID)
		}
	})

	t.Run("update-creates-and-merges", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T1"}

		require.NoError(t, s.Update(ctx, k, func(e *store.Entry, found bool) bool {
			require.False(t, found)
			require.Equal(t, store.Entry{}, *e)
			e.AgentInstanceID, e.LastSeen, e.TTL = "i1", time.Now(), time.Hour
			return true
		}))
		require.NoError(t, s.Update(ctx, k, func(e *store.Entry, found bool) bool {
			require.True(t, found)
			require.Equal(t, "i1", e.AgentInstanceID)
			e.Initiator, e.Granted = "U1", []string{"U2"}
			return true
		}))

		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "i1", got.AgentInstanceID, "the first writer's field survives the second")
		require.Equal(t, "U1", got.Initiator)
		require.Equal(t, []string{"U2"}, got.Granted)
	})

	t.Run("update-no-write-when-unchanged", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T1"}

		require.NoError(t, s.Update(ctx, k, func(*store.Entry, bool) bool { return false }))
		_, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.False(t, ok, "a mutate that reports no change creates nothing")

		require.NoError(t, storetest.Put(ctx, s, k, store.Entry{AgentInstanceID: "i1", LastSeen: time.Now(), TTL: time.Hour}))
		require.NoError(t, s.Update(ctx, k, func(e *store.Entry, _ bool) bool {
			e.AgentInstanceID = "other"
			return false
		}))
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "i1", got.AgentInstanceID, "the row is untouched")
	})

	t.Run("update-expired-is-absent", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T1"}
		require.NoError(t, storetest.Put(ctx, s, k, store.Entry{
			AgentInstanceID: "i1", Initiator: "U1",
			CreatedAt: time.Now().Add(-2 * time.Hour), LastSeen: time.Now().Add(-2 * time.Hour), TTL: time.Hour,
		}))
		require.NoError(t, s.Update(ctx, k, func(e *store.Entry, found bool) bool {
			require.False(t, found, "an expired entry is absent")
			require.Equal(t, store.Entry{}, *e)
			return false
		}))
	})

	t.Run("update-serialises-writers", func(t *testing.T) {
		// The grant of one user must not erase another's: every writer reads
		// what the previous one wrote.
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T1"}
		const writers = 32
		var wg sync.WaitGroup
		errs := make([]error, writers)
		for i := range writers {
			wg.Go(func() {
				errs[i] = s.Update(ctx, k, func(e *store.Entry, _ bool) bool {
					e.Granted = append(e.Granted, fmt.Sprintf("U%02d", i))
					e.LastSeen, e.TTL = time.Now(), time.Hour
					return true
				})
			})
		}
		wg.Wait()
		for _, err := range errs {
			require.NoError(t, err)
		}
		got, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.Len(t, got.Granted, writers, "no writer lost another's grant")
	})

	t.Run("review-put-get", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		_, ok, err := s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.False(t, ok)

		in := sampleReview("r1", time.Now())
		require.NoError(t, s.PutReview(ctx, in))
		got, ok, err := s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, in.ID, got.ID)
		require.Equal(t, in.Channel, got.Channel)
		require.Equal(t, in.TS, got.TS)
		require.Equal(t, in.Team, got.Team)
		require.Equal(t, in.Text, got.Text)
		require.Equal(t, in.Link, got.Link)
		require.Equal(t, in.Tool, got.Tool)
		require.Equal(t, in.Arguments, got.Arguments, "the arguments come back as JSON would hand them over")
		require.Equal(t, in.Status, got.Status)
		require.Empty(t, got.DecidedBy)
		require.False(t, got.Done)
		require.True(t, in.PostedAt.Equal(got.PostedAt))
		require.Equal(t, in.TTL, got.TTL)
	})

	t.Run("review-expired-is-absent", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		stale := sampleReview("r1", time.Now().Add(-8*24*time.Hour))
		require.NoError(t, s.PutReview(ctx, stale))
		_, ok, err := s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.False(t, ok, "a review past its TTL is gone")
		found, err := s.UpdateReview(ctx, "r1", func(*store.Review) bool {
			t.Fatal("mutate must not run for an expired review")
			return false
		})
		require.NoError(t, err)
		require.False(t, found)
	})

	t.Run("review-update-writes-and-reports", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		found, err := s.UpdateReview(ctx, "nope", func(*store.Review) bool { return true })
		require.NoError(t, err)
		require.False(t, found, "an unknown review is reported, not created")

		require.NoError(t, s.PutReview(ctx, sampleReview("r1", time.Now())))
		found, err = s.UpdateReview(ctx, "r1", func(r *store.Review) bool {
			r.DecidedBy, r.Status = "U1", "🔗 <@U1> is connecting"
			return true
		})
		require.NoError(t, err)
		require.True(t, found)
		got, ok, err := s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, "U1", got.DecidedBy)
		require.Equal(t, "🔗 <@U1> is connecting", got.Status)
		require.Equal(t, "team-bumblebee", got.Team, "the ask survives the update")

		found, err = s.UpdateReview(ctx, "r1", func(r *store.Review) bool {
			r.DecidedBy = "U2"
			return false
		})
		require.NoError(t, err)
		require.True(t, found)
		got, _, err = s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.Equal(t, "U1", got.DecidedBy, "a mutate that reports no change writes nothing")
	})

	t.Run("review-claimed-once-under-contention", func(t *testing.T) {
		// Every clicker tries to take the review at once; the record's
		// decided_by is the arbiter and exactly one claim lands.
		s := factory(t)
		ctx := context.Background()
		require.NoError(t, s.PutReview(ctx, sampleReview("r1", time.Now())))
		const clickers = 32
		var wg sync.WaitGroup
		wins := make([]bool, clickers)
		errs := make([]error, clickers)
		for i := range clickers {
			wg.Go(func() {
				user := fmt.Sprintf("U%02d", i)
				_, errs[i] = s.UpdateReview(ctx, "r1", func(r *store.Review) bool {
					wins[i] = false
					if r.DecidedBy != "" {
						return false
					}
					r.DecidedBy, wins[i] = user, true
					return true
				})
			})
		}
		wg.Wait()
		var winners []int
		for i := range clickers {
			require.NoError(t, errs[i])
			if wins[i] {
				winners = append(winners, i)
			}
		}
		require.Len(t, winners, 1, "one claim lands, every other clicker is told who holds it")
		got, ok, err := s.GetReview(ctx, "r1")
		require.NoError(t, err)
		require.True(t, ok)
		require.Equal(t, fmt.Sprintf("U%02d", winners[0]), got.DecidedBy)
	})

	t.Run("dedup-round-trip-and-expiry", func(t *testing.T) {
		s := factory(t)
		ctx := t.Context()
		held := store.DedupRecord{Holder: "h1", ExpiresAt: time.Now().Add(time.Hour)}
		require.NoError(t, s.UpdateDedup(ctx, "Ev1", func(a *store.DedupRecord, found bool) bool {
			require.False(t, found)
			require.Zero(t, *a)
			*a = held
			return true
		}))
		got, found := readDedup(t, s, "Ev1")
		require.True(t, found)
		require.Equal(t, held.Holder, got.Holder)
		require.False(t, got.Accepted)
		require.WithinDuration(t, held.ExpiresAt, got.ExpiresAt, time.Millisecond)

		require.NoError(t, s.UpdateDedup(ctx, "Ev1", func(a *store.DedupRecord, _ bool) bool {
			*a = store.DedupRecord{}
			return true
		}))
		_, found = readDedup(t, s, "Ev1")
		require.False(t, found, "an expired record is removed")

		require.NoError(t, s.UpdateDedup(ctx, "Ev2", func(a *store.DedupRecord, _ bool) bool {
			*a = store.DedupRecord{Accepted: true, ExpiresAt: time.Now().Add(-time.Second)}
			return true
		}))
		_, found = readDedup(t, s, "Ev2")
		require.False(t, found, "an expired record is absent")
	})

	t.Run("prompt-round-trip-and-expiry", func(t *testing.T) {
		s := factory(t)
		ctx := t.Context()
		posted := store.ElicitationPromptRecord{
			UserID:          "U1",
			ReturnKeySHA256: []byte{1, 2, 3},
			Continuation:    json.RawMessage(`{"thread":"T1"}`),
			ExpiresAt:       time.Now().Add(time.Hour),
		}
		require.NoError(t, s.UpdateElicitationPrompt(ctx, "P1", func(p *store.ElicitationPromptRecord, found bool) bool {
			require.False(t, found)
			require.Zero(t, *p)
			*p = posted
			return true
		}))
		got, found := readPrompt(t, s, "P1")
		require.True(t, found)
		require.Equal(t, posted.UserID, got.UserID)
		require.False(t, got.Answered)
		require.Equal(t, posted.ReturnKeySHA256, got.ReturnKeySHA256)
		require.JSONEq(t, string(posted.Continuation), string(got.Continuation))
		require.WithinDuration(t, posted.ExpiresAt, got.ExpiresAt, time.Millisecond)

		require.NoError(t, s.UpdateElicitationPrompt(ctx, "P1", func(p *store.ElicitationPromptRecord, _ bool) bool {
			p.ExpiresAt = time.Now().Add(-time.Second)
			return true
		}))
		_, found = readPrompt(t, s, "P1")
		require.False(t, found, "an expired record is removed")
	})

	t.Run("idempotency-reserve-answer-release", func(t *testing.T) {
		// A request reserves its key, then keeps its answer under it; an
		// answer that is not kept is written expired, which frees the key.
		s := factory(t)
		ctx := t.Context()
		reserved := store.IdempotencyRecord{Fingerprint: "h1", ReservedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
		require.NoError(t, s.UpdateIdempotencyRecord(ctx, "k1", func(r *store.IdempotencyRecord, found bool) bool {
			require.False(t, found)
			require.Equal(t, store.IdempotencyRecord{}, *r)
			*r = reserved
			return true
		}))
		const answer = `{"id":"rv1","channel":"C1","ts":"1.000"}` + "\n"
		require.NoError(t, s.UpdateIdempotencyRecord(ctx, "k1", func(r *store.IdempotencyRecord, found bool) bool {
			require.True(t, found)
			require.Equal(t, "h1", r.Fingerprint)
			require.True(t, reserved.ReservedAt.Equal(r.ReservedAt))
			r.Status, r.Body = 201, answer
			return true
		}))
		got, found := idempotencyRecordAt(t, s, "k1")
		require.True(t, found)
		require.Equal(t, 201, got.Status)
		require.Equal(t, answer, got.Body, "the answer comes back byte for byte")

		require.NoError(t, s.UpdateIdempotencyRecord(ctx, "k1", func(r *store.IdempotencyRecord, _ bool) bool {
			*r = store.IdempotencyRecord{}
			return true
		}))
		_, found = idempotencyRecordAt(t, s, "k1")
		require.False(t, found, "a record written expired is gone")
	})

	t.Run("idempotency-reserved-once-under-contention", func(t *testing.T) {
		// Every request sent with one key tries to reserve it at once; the
		// store is the arbiter and exactly one reservation lands.
		s := factory(t)
		ctx := t.Context()
		const requests = 32
		var wg sync.WaitGroup
		wins := make([]bool, requests)
		errs := make([]error, requests)
		for i := range requests {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = s.UpdateIdempotencyRecord(ctx, "k1", func(r *store.IdempotencyRecord, found bool) bool {
					wins[i] = !found
					if found {
						return false
					}
					*r = store.IdempotencyRecord{Fingerprint: fmt.Sprintf("h%02d", i), ReservedAt: time.Now(), ExpiresAt: time.Now().Add(time.Hour)}
					return true
				})
			}()
		}
		wg.Wait()
		var winners []int
		for i := range requests {
			require.NoError(t, errs[i])
			if wins[i] {
				winners = append(winners, i)
			}
		}
		require.Len(t, winners, 1, "one reservation lands, every other request finds it")
		got, found := idempotencyRecordAt(t, s, "k1")
		require.True(t, found)
		require.Equal(t, fmt.Sprintf("h%02d", winners[0]), got.Fingerprint)
	})

	t.Run("ttl-expired-filtered", func(t *testing.T) {
		s := factory(t)
		ctx := context.Background()
		k := store.Key{Channel: channelSlack, ChannelID: "c1", ThreadID: "t1"}
		e := store.Entry{
			AgentInstanceID: "i1",
			CreatedAt:       time.Now().Add(-2 * time.Hour),
			LastSeen:        time.Now().Add(-2 * time.Hour),
			TTL:             time.Hour,
		}
		require.NoError(t, storetest.Put(ctx, s, k, e))
		_, ok, err := s.Get(ctx, k)
		require.NoError(t, err)
		require.False(t, ok, "expired entry should not be returned")

		entries, err := s.List(ctx)
		require.NoError(t, err)
		for _, kv := range entries {
			require.NotEqual(t, "i1", kv.Entry.AgentInstanceID)
		}
	})
}

// runSharedConformance exercises Update on two stores over one backend: two
// gateway processes on one Valkey, or one store passed twice where the
// backend cannot be shared between processes. Neither writer may lose the
// other's fields.
func runSharedConformance(t *testing.T, factory func(t *testing.T) (first, second store.Store)) {
	t.Helper()

	t.Run("update-retries-on-a-concurrent-write", func(t *testing.T) {
		first, second := factory(t)
		if first == second {
			t.Skip("requires independent clients of a shared backend")
		}
		ctx := t.Context()
		key := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "retry"}
		require.NoError(t, storetest.Put(ctx, first, key, store.Entry{Granted: []string{"initial"}}))
		calls := 0
		require.NoError(t, first.Update(ctx, key, func(entry *store.Entry, found bool) bool {
			calls++
			require.True(t, found)
			if calls == 1 {
				require.NoError(t, second.Update(ctx, key, func(other *store.Entry, _ bool) bool {
					other.Granted = append(other.Granted, "second")
					return true
				}))
			}
			entry.Granted = append(entry.Granted, "first")
			return true
		}))
		entry, found, err := second.Get(ctx, key)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, []string{"initial", "second", "first"}, entry.Granted)
		require.Equal(t, 2, calls)
	})

	t.Run("stale-expiry-preserves-a-newer-row", func(t *testing.T) {
		first, second := factory(t)
		if first == second {
			t.Skip("requires independent clients of a shared backend")
		}
		ctx := t.Context()
		key := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "expiry"}
		require.NoError(t, storetest.Put(ctx, first, key, store.Entry{Initiator: "initial"}))
		calls := 0
		require.NoError(t, first.Update(ctx, key, func(entry *store.Entry, found bool) bool {
			calls++
			require.True(t, found)
			if calls > 1 {
				return false
			}
			require.NoError(t, second.Update(ctx, key, func(other *store.Entry, _ bool) bool {
				other.Initiator = "fresh"
				return true
			}))
			entry.LastSeen, entry.TTL = time.Unix(1, 0), time.Nanosecond
			return true
		}))
		entry, found, err := second.Get(ctx, key)
		require.NoError(t, err)
		require.True(t, found)
		require.Equal(t, "fresh", entry.Initiator)
		require.Equal(t, 2, calls)
	})

	t.Run("update-keeps-both-writers-fields", func(t *testing.T) {
		first, second := factory(t)
		ctx := t.Context()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T1"}
		require.NoError(t, storetest.Put(ctx, first, k, store.Entry{Initiator: "U0", LastSeen: time.Now(), TTL: time.Hour}))
		granted := appendGrantsConcurrently(t, k, first, second)
		got, ok, err := second.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.ElementsMatch(t, granted, got.Granted, "no writer lost another's grant")
		require.Equal(t, "U0", got.Initiator)
	})

	t.Run("dedup-reserved-once-under-contention", func(t *testing.T) {
		// Every holder on either store tries to take one key at once; the
		// stored holder is the arbiter and exactly one take lands.
		first, second := factory(t)
		ctx := t.Context()
		const perStore = 16
		stores := []store.Store{first, second}
		var wg sync.WaitGroup
		wins := make([]bool, perStore*len(stores))
		errs := make([]error, len(wins))
		for i := range wins {
			s := stores[i%len(stores)]
			holder := fmt.Sprintf("h%02d", i)
			wg.Go(func() {
				errs[i] = s.UpdateDedup(ctx, "Ev1", func(a *store.DedupRecord, found bool) bool {
					wins[i] = !found
					if found {
						return false
					}
					*a = store.DedupRecord{Holder: holder, ExpiresAt: time.Now().Add(time.Hour)}
					return true
				})
			})
		}
		wg.Wait()
		var winners []int
		for i := range wins {
			require.NoError(t, errs[i])
			if wins[i] {
				winners = append(winners, i)
			}
		}
		require.Len(t, winners, 1, "one holder takes the key, every other one finds it held")
		got, found := readDedup(t, second, "Ev1")
		require.True(t, found)
		require.Equal(t, fmt.Sprintf("h%02d", winners[0]), got.Holder)
	})

	t.Run("prompt-answered-once-under-contention", func(t *testing.T) {
		// Every answer on either store tries to mark one prompt answered at
		// once; exactly one finds it unanswered.
		first, second := factory(t)
		ctx := t.Context()
		require.NoError(t, first.UpdateElicitationPrompt(ctx, "P1", func(p *store.ElicitationPromptRecord, _ bool) bool {
			*p = store.ElicitationPromptRecord{UserID: "U1", ExpiresAt: time.Now().Add(time.Hour)}
			return true
		}))
		const perStore = 16
		stores := []store.Store{first, second}
		var wg sync.WaitGroup
		wins := make([]bool, perStore*len(stores))
		errs := make([]error, len(wins))
		for i := range wins {
			s := stores[i%len(stores)]
			wg.Go(func() {
				errs[i] = s.UpdateElicitationPrompt(ctx, "P1", func(p *store.ElicitationPromptRecord, found bool) bool {
					wins[i] = found && !p.Answered
					if !wins[i] {
						return false
					}
					p.Answered = true
					return true
				})
			})
		}
		wg.Wait()
		answered := 0
		for i := range wins {
			require.NoError(t, errs[i])
			if wins[i] {
				answered++
			}
		}
		require.Equal(t, 1, answered, "one answer counts, every other one finds the prompt answered")
		got, found := readPrompt(t, second, "P1")
		require.True(t, found)
		require.True(t, got.Answered)
	})

	t.Run("update-of-an-expired-row-under-contention", func(t *testing.T) {
		first, second := factory(t)
		ctx := t.Context()
		k := store.Key{Channel: channelSlack, ChannelID: "C1", ThreadID: "T2"}
		require.NoError(t, storetest.Expire(ctx, first, k))
		granted := appendGrantsConcurrently(t, k, first, second)
		got, ok, err := first.Get(ctx, k)
		require.NoError(t, err)
		require.True(t, ok)
		require.ElementsMatch(t, granted, got.Granted, "the writers that started the row over kept each other's grants")
	})
}

func readDedup(t *testing.T, s store.Store, key string) (store.DedupRecord, bool) {
	t.Helper()
	var got store.DedupRecord
	var found bool
	require.NoError(t, s.UpdateDedup(t.Context(), key, func(a *store.DedupRecord, ok bool) bool {
		got, found = *a, ok
		return false
	}))
	return got, found
}

func readPrompt(t *testing.T, s store.Store, id string) (store.ElicitationPromptRecord, bool) {
	t.Helper()
	var got store.ElicitationPromptRecord
	var found bool
	require.NoError(t, s.UpdateElicitationPrompt(t.Context(), id, func(p *store.ElicitationPromptRecord, ok bool) bool {
		got, found = *p, ok
		return false
	}))
	return got, found
}

// appendGrantsConcurrently has 16 writers on each store append their own
// grant to k at once, and returns every grant written.
func appendGrantsConcurrently(t *testing.T, k store.Key, stores ...store.Store) []string {
	t.Helper()
	ctx := t.Context()
	const perStore = 16
	var wg sync.WaitGroup
	var granted []string
	errs := make(chan error, perStore*len(stores))
	for si, s := range stores {
		for i := range perStore {
			user := fmt.Sprintf("S%dU%02d", si, i)
			granted = append(granted, user)
			wg.Go(func() {
				errs <- s.Update(ctx, k, func(e *store.Entry, _ bool) bool {
					e.Granted = append(e.Granted, user)
					e.LastSeen, e.TTL = time.Now(), time.Hour
					return true
				})
			})
		}
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		require.NoError(t, err)
	}
	return granted
}

// sampleReview uses JSON-compatible arguments so serialized backends round-trip it.
func sampleReview(id string, postedAt time.Time) store.Review {
	return store.Review{
		ID: id, Channel: "C1", TS: "1700000000.000100",
		Team: "team-bumblebee", Text: "*Archive* `giantswarm/old-thing`.", Link: "https://github.com/giantswarm/github/pull/4711",
		Tool: "x_giantswarm-repo-manager_approve_change", Arguments: map[string]any{"pr": float64(4711)},
		Status:   "",
		PostedAt: postedAt.UTC().Truncate(time.Millisecond), TTL: 7 * 24 * time.Hour,
	}
}

// idempotencyRecordAt reads the idempotency record at id through an update that writes nothing.
func idempotencyRecordAt(t *testing.T, s store.Store, id string) (store.IdempotencyRecord, bool) {
	t.Helper()
	var got store.IdempotencyRecord
	var found bool
	require.NoError(t, s.UpdateIdempotencyRecord(t.Context(), id, func(r *store.IdempotencyRecord, ok bool) bool {
		got, found = *r, ok
		return false
	}))
	return got, found
}

func TestMemoryStore_Conformance(t *testing.T) {
	runConformance(t, func(t *testing.T) store.Store {
		s := memory.New()
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}

func TestMemoryStore_SharedConformance(t *testing.T) {
	runSharedConformance(t, func(t *testing.T) (store.Store, store.Store) {
		s := memory.New()
		t.Cleanup(func() { _ = s.Close() })
		return s, s
	})
}

func TestBoltStore_Conformance(t *testing.T) {
	runConformance(t, func(t *testing.T) store.Store {
		path := t.TempDir() + "/routes.bolt"
		s, err := boltstore.Open(path)
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}

// The Valkey store is exercised against a server speaking the real protocol
// over TCP (miniredis), not a fake client: a fake validates nothing about the
// wire format.
func TestValkeyStore_Conformance(t *testing.T) {
	runConformance(t, func(t *testing.T) store.Store {
		m := miniredis.RunT(t)
		s, err := valkeystore.New(valkeystore.Options{URL: m.Addr(), Timeout: time.Second})
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s
	})
}

func TestBoltStore_SharedConformance(t *testing.T) {
	runSharedConformance(t, func(t *testing.T) (store.Store, store.Store) {
		s, err := boltstore.Open(t.TempDir() + "/routes.bolt")
		require.NoError(t, err)
		t.Cleanup(func() { _ = s.Close() })
		return s, s
	})
}

// Two stores on one server are two gateway replicas.
func TestValkeyStore_SharedConformance(t *testing.T) {
	runSharedConformance(t, func(t *testing.T) (store.Store, store.Store) {
		m := miniredis.RunT(t)
		return newValkeyStore(t, m.Addr()), newValkeyStore(t, m.Addr())
	})
}

func newValkeyStore(t *testing.T, url string) *valkeystore.Store {
	t.Helper()
	s, err := valkeystore.New(valkeystore.Options{URL: url, Timeout: time.Second})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// TestValkeyStore_ConformanceReal runs the same contract against a real Valkey
// named by KLAUS_GATEWAY_TEST_VALKEY_URL (host:port; password in
// KLAUS_GATEWAY_TEST_VALKEY_PASSWORD), for the cases where miniredis and the
// server diverge. Every run uses its own key prefix and cleans up after itself.
func TestValkeyStore_ConformanceReal(t *testing.T) {
	url := realValkeyURL(t)
	runConformance(t, func(t *testing.T) store.Store {
		return realValkeyStore(t, url, realValkeyPrefix(t))
	})
	runSharedConformance(t, func(t *testing.T) (store.Store, store.Store) {
		prefix := realValkeyPrefix(t)
		return realValkeyStore(t, url, prefix), realValkeyStore(t, url, prefix)
	})
}

func realValkeyURL(t *testing.T) string {
	t.Helper()
	url := os.Getenv("KLAUS_GATEWAY_TEST_VALKEY_URL")
	if url == "" {
		t.Skip("KLAUS_GATEWAY_TEST_VALKEY_URL not set")
	}
	return url
}

func realValkeyPrefix(t *testing.T) string {
	return "klaus-gateway-test:" + t.Name() + ":" + time.Now().Format("150405.000") + ":"
}

// realValkeyStore opens a store under prefix and expires every row under it
// when the test ends.
func realValkeyStore(t *testing.T, url, prefix string) *valkeystore.Store {
	t.Helper()
	s, err := valkeystore.New(valkeystore.Options{
		URL:       url,
		Password:  os.Getenv("KLAUS_GATEWAY_TEST_VALKEY_PASSWORD"),
		KeyPrefix: prefix,
		Timeout:   2 * time.Second,
	})
	require.NoError(t, err)
	t.Cleanup(func() {
		ctx := context.WithoutCancel(t.Context())
		entries, err := s.List(ctx)
		require.NoError(t, err)
		for _, ke := range entries {
			require.NoError(t, storetest.Expire(ctx, s, ke.Key))
		}
		_ = s.Close()
	})
	return s
}
