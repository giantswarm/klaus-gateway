package slack

import (
	"bytes"
	"context"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store/memory"
)

// onceNotice is one once-per-window notice: how to post it and the counter of the
// fake Slack call it makes.
type onceNotice struct {
	post  func(ctx context.Context, a *Adapter)
	count func(srv *fakeSlackServer) *atomic.Int32
}

var onceNotices = map[string]onceNotice{
	"DM redirect": {
		post:  func(ctx context.Context, a *Adapter) { a.postDMRedirect(ctx, "D1") },
		count: func(srv *fakeSlackServer) *atomic.Int32 { return &srv.posts },
	},
	"assistant greeting": {
		post:  func(ctx context.Context, a *Adapter) { a.greetAssistantUser(ctx, "U1", "D1") },
		count: func(srv *fakeSlackServer) *atomic.Int32 { return &srv.posts },
	},
	"channel not served": {
		post:  func(ctx context.Context, a *Adapter) { a.postChannelNotServed(ctx, "C9", "U1") },
		count: func(srv *fakeSlackServer) *atomic.Int32 { return &srv.ephemerals },
	},
	"parked messages dropped": {
		post:  func(ctx context.Context, a *Adapter) { a.notifyParkedDrop(ctx, "C1", "T1", "U1") },
		count: func(srv *fakeSlackServer) *atomic.Int32 { return &srv.ephemerals },
	},
	"mute dropped parked messages": {
		post:  func(ctx context.Context, a *Adapter) { a.tellParkedDropped(ctx, "C1", "T1", "100.000", "U1") },
		count: func(srv *fakeSlackServer) *atomic.Int32 { return &srv.ephemerals },
	},
}

// twoReplicas is two adapters posting to one fake Slack, each with the dedup
// store dedup returns for it.
func twoReplicas(t *testing.T, dedup func(t *testing.T) (store.DedupStore, store.DedupStore)) (*Adapter, *Adapter, *fakeSlackServer) {
	t.Helper()
	a, srv := newTestAdapter(t)
	b := &Adapter{APIBase: a.APIBase, Secrets: a.Secrets, Logger: a.Logger}
	b.gw = a.gw
	a.Dedup, b.Dedup = dedup(t)
	for _, replica := range []*Adapter{a, b} {
		replica.botUserID, replica.botResolved = "UBOT", true
	}
	return a, b, srv
}

// A once-per-window notice is posted once across the replicas that share the
// dedup store, whichever replica the next event reaches.
func TestNoticeOncePerWindowAcrossReplicas(t *testing.T) {
	for storeName, stores := range map[string]func(t *testing.T) (store.DedupStore, store.DedupStore){
		"memory": func(t *testing.T) (store.DedupStore, store.DedupStore) {
			s := memory.New()
			t.Cleanup(func() { _ = s.Close() })
			return s, s
		},
		"valkey": func(t *testing.T) (store.DedupStore, store.DedupStore) {
			server := miniredis.RunT(t)
			return newValkeyStore(t, server.Addr()), newValkeyStore(t, server.Addr())
		},
	} {
		for name, notice := range onceNotices {
			t.Run(storeName+"/"+name, func(t *testing.T) {
				a, b, srv := twoReplicas(t, stores)
				notice.post(t.Context(), a)
				require.Equal(t, int32(1), notice.count(srv).Load(), "the first replica posts the notice")
				notice.post(t.Context(), b)
				notice.post(t.Context(), a)
				require.Equal(t, int32(1), notice.count(srv).Load(), "neither replica posts it again within its window")
			})
		}
	}
}

// Without a shared dedup store each process keeps its own marks: a notice is
// posted once per process.
func TestNoticeOncePerProcessWithoutDedup(t *testing.T) {
	for name, notice := range onceNotices {
		t.Run(name, func(t *testing.T) {
			a, b, srv := twoReplicas(t, func(*testing.T) (store.DedupStore, store.DedupStore) { return nil, nil })
			notice.post(t.Context(), a)
			notice.post(t.Context(), a)
			require.Equal(t, int32(1), notice.count(srv).Load(), "a process posts the notice once")
			notice.post(t.Context(), b)
			require.Equal(t, int32(2), notice.count(srv).Load(), "another process keeps its own marks")
		})
	}
}

// A dedup store that fails never stops a notice: it is marked in the process's
// memory instead, with a warning, and posted once per process.
func TestNoticeOncePerProcessWhenTheDedupStoreFails(t *testing.T) {
	for name, notice := range onceNotices {
		t.Run(name, func(t *testing.T) {
			a, srv := newTestAdapter(t)
			var logs bytes.Buffer
			a.Logger = slog.New(slog.NewTextHandler(&logs, nil))
			a.botUserID, a.botResolved = "UBOT", true
			a.Dedup = failingDedupStore{}
			notice.post(t.Context(), a)
			notice.post(t.Context(), a)
			require.Equal(t, int32(1), notice.count(srv).Load(), "the process marks the notice in its own memory")
			require.Contains(t, logs.String(), "notice marked in this process only")
		})
	}
}
