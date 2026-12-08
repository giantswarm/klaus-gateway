// Package valkey persists routing entries, reviews, delivery deduplication
// records, URL elicitation prompt records and idempotency records as JSON
// under separate key prefixes with
// server-side expiry.
// Compare-and-set coordinates concurrent updates across replicas.
//
// Dialing and each command are bounded by Options.Timeout. A compare-and-set
// update shares one deadline across all its attempts.
// The connection is opened on first use and re-established by the client on
// its own once the server is back; a store that could not connect is retried
// on the next call, never left broken.
package valkey

import (
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"net"
	"strings"
	"sync"
	"syscall"
	"time"

	valkeygo "github.com/valkey-io/valkey-go"

	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

const (
	// DefaultKeyPrefix is prepended to every routing key. The serialised
	// routing key starts with the channel, so one SCAN by channel prefix lists
	// a channel's entries.
	DefaultKeyPrefix = "klaus-gateway:route:"
	// DefaultTimeout bounds the dial and every command.
	DefaultTimeout = 2 * time.Second

	scanCount = 256
	mgetBatch = 128
	minExpiry = time.Millisecond

	// routeSuffix is the last segment of the default routing prefix; the
	// review and deduplication prefixes are derived by swapping it (see
	// Store.reviewPrefix).
	routeSuffix       = "route:"
	reviewSuffix      = "review:"
	dedupSuffix       = "dedup:"
	elicitationSuffix = "elicitation:"
	idempotencySuffix = "idempotency:"
	maxUpdateAttempts = 32
)

// compareAndSetScript writes ARGV[2] at KEYS[1] only while the key still
// holds ARGV[1], with ARGV[3] milliseconds of expiry (0 for none); an empty
// ARGV[1] stands for an absent key and an empty ARGV[2] deletes the key. It
// answers 1 when it wrote and 0 when the key changed meanwhile. Run as one
// script, the compare and the write cannot interleave with another client's.
// Stored values are JSON, never empty, so the empty string is free to mean
// absent.
const compareAndSetScript = `local current = redis.call('GET', KEYS[1])
if current == false then current = '' end
if current ~= ARGV[1] then return 0 end
if ARGV[2] == '' then redis.call('DEL', KEYS[1]) return 1 end
if tonumber(ARGV[3]) > 0 then redis.call('SET', KEYS[1], ARGV[2], 'PX', ARGV[3]) else redis.call('SET', KEYS[1], ARGV[2]) end
return 1`

// Options configure the Valkey-backed store.
type Options struct {
	// URL is the server address as host:port.
	URL string
	// Username and Password authenticate the connection (ACL AUTH). An empty
	// Username means the server's default user.
	Username string
	Password string
	// DB is the logical database to SELECT.
	DB int
	// TLS enables TLS with the given configuration; nil keeps plaintext.
	TLS *tls.Config
	// KeyPrefix namespaces the routing keys; DefaultKeyPrefix when empty.
	KeyPrefix string
	// Timeout bounds dialing, each command and each compare-and-set update;
	// DefaultTimeout when zero.
	Timeout time.Duration
}

// Store persists routing entries in Valkey.
type Store struct {
	opts Options
	// reviewPrefix namespaces the review keys. It is derived from KeyPrefix:
	// a prefix ending in "route:" swaps that for "review:"
	// ("klaus-gateway:review:" for the default), any other has "review:"
	// appended — so a gateway that moves its routing keys moves its reviews
	// with them. It sits next to the routing keys, not under them, so the
	// routing SCAN never reads a review.
	reviewPrefix string
	// dedupPrefix namespaces the delivery deduplication keys, derived from KeyPrefix
	// as reviewPrefix is, with "dedup:".
	dedupPrefix string
	// elicitationPrefix namespaces the elicitation prompt keys, derived from
	// KeyPrefix as reviewPrefix is, with "elicitation:".
	elicitationPrefix string
	// idempotencyPrefix namespaces the idempotency record keys, derived from
	// KeyPrefix as reviewPrefix is, with "idempotency:".
	idempotencyPrefix string
	// locker takes the locks of processes sharing the server (Locker).
	locker *Locker

	connectionGate chan struct{}
	client         valkeygo.Client
	closed         bool

	// keyLocks serialise Update on one key inside this process, so writers
	// of one row in the same process do not spend each other's
	// compare-and-set attempts.
	keyLocks [64]sync.Mutex
}

// New returns a Store for opts. Nothing is dialed here: the first operation
// connects, so a server that is down at start fails that operation (and the
// readiness probe) rather than the process.
func New(opts Options) (*Store, error) {
	if opts.URL == "" {
		return nil, errors.New("valkey: url is required")
	}
	if opts.KeyPrefix == "" {
		opts.KeyPrefix = DefaultKeyPrefix
	}
	if opts.Timeout <= 0 {
		opts.Timeout = DefaultTimeout
	}
	base := strings.TrimSuffix(opts.KeyPrefix, routeSuffix)
	return &Store{
		connectionGate:    make(chan struct{}, 1),
		opts:              opts,
		reviewPrefix:      base + reviewSuffix,
		dedupPrefix:       base + dedupSuffix,
		elicitationPrefix: base + elicitationSuffix,
		idempotencyPrefix: base + idempotencySuffix,
		locker:            newLocker(opts, base+lockSuffix),
	}, nil
}

// Get returns the entry for k, or (_, false, nil) when absent or expired.
func (s *Store) Get(ctx context.Context, k store.Key) (store.Entry, bool, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return store.Entry{}, false, err
	}
	raw, err := s.readRaw(ctx, c, s.key(k))
	if err != nil {
		return store.Entry{}, false, fmt.Errorf("valkey: get: %w", err)
	}
	return decodeEntry(raw, time.Now())
}

// decodeEntry decodes the value of a routing key; a nil raw (no key) and an
// entry that has expired are not found.
func decodeEntry(raw []byte, now time.Time) (store.Entry, bool, error) {
	if raw == nil {
		return store.Entry{}, false, nil
	}
	var e store.Entry
	if err := json.Unmarshal(raw, &e); err != nil {
		return store.Entry{}, false, fmt.Errorf("valkey: decode entry: %w", err)
	}
	if e.Expired(now) {
		return store.Entry{}, false, nil
	}
	return e, true, nil
}

// readRaw returns the bytes stored at key, nil when there is no key.
func (s *Store) readRaw(ctx context.Context, c valkeygo.Client, key string) ([]byte, error) {
	raw, err := s.do(ctx, c, c.B().Get().Key(key).Build()).AsBytes()
	if valkeygo.IsValkeyNil(err) {
		return nil, nil
	}
	return raw, err
}

// set writes value at key, expiring after px when it is positive.
func (s *Store) set(ctx context.Context, c valkeygo.Client, key string, value []byte, px time.Duration) error {
	set := c.B().Set().Key(key).Value(string(value))
	var cmd valkeygo.Completed
	if px > 0 {
		cmd = set.Px(px).Build()
	} else {
		cmd = set.Build()
	}
	return s.do(ctx, c, cmd).Error()
}

// Update applies mutate to the entry at k and writes the result when mutate
// reports a change, as a compare-and-set on the entry's bytes: an entry
// another client changed between the read and the write is re-read and
// mutate runs again on it, so replicas sharing the server never lose each
// other's fields. An entry mutate leaves expired is deleted.
func (s *Store) Update(ctx context.Context, k store.Key, mutate func(e *store.Entry, found bool) bool) error {
	mu := s.keyLock(k)
	mu.Lock()
	defer mu.Unlock()
	c, err := s.conn(ctx)
	if err != nil {
		return err
	}
	return s.compareAndSet(ctx, c, s.key(k), func(raw []byte) ([]byte, time.Duration, bool, error) {
		now := time.Now()
		e, found, err := decodeEntry(raw, now)
		if err != nil {
			return nil, 0, false, err
		}
		if !mutate(&e, found) {
			return nil, 0, false, nil
		}
		if e.Expired(now) {
			return nil, 0, true, nil
		}
		buf, err := json.Marshal(e)
		if err != nil {
			return nil, 0, false, fmt.Errorf("valkey: encode entry: %w", err)
		}
		return buf, remaining(e.TTL, e.LastSeen, now), true, nil
	})
}

// compareAndSet reads key and hands its bytes (nil for no key) to mutate,
// which returns the next value with its expiry, or nil to delete the key,
// and whether to write at all. The write happens only while the key still
// holds what was read (compareAndSetScript); otherwise the key is read again
// and mutate runs again, up to maxUpdateAttempts times, then it fails with
// store.ErrConflict.
func (s *Store) compareAndSet(ctx context.Context, c valkeygo.Client, key string, mutate func(raw []byte) (next []byte, px time.Duration, write bool, err error)) error {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	for range maxUpdateAttempts {
		raw, err := s.readRaw(ctx, c, key)
		if err != nil {
			return fmt.Errorf("valkey: get: %w", err)
		}
		next, px, write, err := mutate(raw)
		if err != nil || !write {
			return err
		}
		cmd := c.B().Eval().Script(compareAndSetScript).Numkeys(1).Key(key).
			Arg(string(raw), string(next), fmt.Sprint(px.Milliseconds())).Build()
		written, err := s.do(ctx, c, cmd).AsInt64()
		if err != nil {
			return fmt.Errorf("valkey: compare-and-set: %w", err)
		}
		if written == 1 {
			return nil
		}
	}
	return fmt.Errorf("valkey: %s kept changing under %d update attempts: %w", key, maxUpdateAttempts, store.ErrConflict)
}

// keyLock is the stripe serialising updates of k.
func (s *Store) keyLock(k store.Key) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(k.String()))
	return &s.keyLocks[h.Sum32()%uint32(len(s.keyLocks))]
}

// List returns every live entry under the key prefix: a SCAN by prefix, then
// the values in batches. A key under the prefix that no longer parses as a
// routing key is skipped: a key of an older layout outlives the upgrade until
// an operator removes it, and must not break the listing.
func (s *Store) List(ctx context.Context) ([]store.KeyEntry, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return nil, err
	}
	keys, err := s.scan(ctx, c)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	out := make([]store.KeyEntry, 0, len(keys))
	skipped := 0
	for start := 0; start < len(keys); start += mgetBatch {
		batch := keys[start:min(start+mgetBatch, len(keys))]
		values, err := s.do(ctx, c, c.B().Mget().Key(batch...).Build()).ToArray()
		if err != nil {
			return nil, fmt.Errorf("valkey: mget: %w", err)
		}
		for i, v := range values {
			if v.IsNil() {
				continue // expired or deleted between the SCAN and the MGET
			}
			raw, err := v.AsBytes()
			if err != nil {
				return nil, fmt.Errorf("valkey: mget %s: %w", batch[i], err)
			}
			var e store.Entry
			if err := json.Unmarshal(raw, &e); err != nil {
				return nil, fmt.Errorf("valkey: decode entry %s: %w", batch[i], err)
			}
			if e.Expired(now) {
				continue
			}
			k, err := store.ParseKey(strings.TrimPrefix(batch[i], s.opts.KeyPrefix))
			if err != nil {
				skipped++ // a key of an older layout: not this table's any more
				continue
			}
			out = append(out, store.KeyEntry{Key: k, Entry: e})
		}
	}
	store.LogSkippedKeys("valkey", skipped)
	return out, nil
}

// PutReview upserts a review record under the review prefix, what is left of
// its TTL (counted from PostedAt) as the key's expiry; one that has already
// expired removes the key instead.
func (s *Store) PutReview(ctx context.Context, r store.Review) error {
	c, err := s.conn(ctx)
	if err != nil {
		return err
	}
	now := time.Now()
	if r.Expired(now) {
		if err := s.do(ctx, c, c.B().Del().Key(s.reviewKey(r.ID)).Build()).Error(); err != nil {
			return fmt.Errorf("valkey: del review: %w", err)
		}
		return nil
	}
	buf, err := json.Marshal(r)
	if err != nil {
		return fmt.Errorf("valkey: encode review: %w", err)
	}
	if err := s.set(ctx, c, s.reviewKey(r.ID), buf, remaining(r.TTL, r.PostedAt, now)); err != nil {
		return fmt.Errorf("valkey: set review: %w", err)
	}
	return nil
}

// GetReview returns the record for id, or (_, false, nil) when absent or expired.
func (s *Store) GetReview(ctx context.Context, id string) (store.Review, bool, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return store.Review{}, false, err
	}
	raw, err := s.readRaw(ctx, c, s.reviewKey(id))
	if err != nil {
		return store.Review{}, false, fmt.Errorf("valkey: get review: %w", err)
	}
	return decodeReview(raw, time.Now())
}

// UpdateReview applies mutate to the record at id and writes the result as a
// compare-and-set on the record's bytes (compareAndSet): a record another
// client changed between the read and the write is not overwritten but
// re-read, and mutate runs again on it. Replicas sharing the server therefore
// never lose each other's writes — two clicks cannot both claim one review.
func (s *Store) UpdateReview(ctx context.Context, id string, mutate func(r *store.Review) bool) (bool, error) {
	c, err := s.conn(ctx)
	if err != nil {
		return false, err
	}
	found := false
	err = s.compareAndSet(ctx, c, s.reviewKey(id), func(raw []byte) ([]byte, time.Duration, bool, error) {
		now := time.Now()
		r, ok, err := decodeReview(raw, now)
		found = ok
		if err != nil || !ok || !mutate(&r) {
			return nil, 0, false, err
		}
		buf, err := json.Marshal(r)
		if err != nil {
			return nil, 0, false, fmt.Errorf("valkey: encode review: %w", err)
		}
		return buf, remaining(r.TTL, r.PostedAt, now), true, nil
	})
	return found, err
}

// decodeReview decodes the value of a review key; a nil raw (no key) and a
// record that has expired are not found.
func decodeReview(raw []byte, now time.Time) (store.Review, bool, error) {
	if raw == nil {
		return store.Review{}, false, nil
	}
	var r store.Review
	if err := json.Unmarshal(raw, &r); err != nil {
		return store.Review{}, false, fmt.Errorf("valkey: decode review: %w", err)
	}
	if r.Expired(now) {
		return store.Review{}, false, nil
	}
	return r, true, nil
}

// UpdateDedup atomically updates a delivery record with server-side expiry.
func (s *Store) UpdateDedup(ctx context.Context, key string, mutate func(a *store.DedupRecord, found bool) bool) error {
	return updateExpiring(ctx, s, s.dedupKey(key), "dedup record", func(a store.DedupRecord) time.Time { return a.ExpiresAt }, mutate)
}

// UpdateElicitationPrompt atomically updates an elicitation prompt record with server-side expiry.
func (s *Store) UpdateElicitationPrompt(ctx context.Context, id string, mutate func(p *store.ElicitationPromptRecord, found bool) bool) error {
	return updateExpiring(ctx, s, s.elicitationKey(id), "elicitation prompt record", func(p store.ElicitationPromptRecord) time.Time { return p.ExpiresAt }, mutate)
}

// UpdateIdempotencyRecord atomically updates an idempotency record with server-side expiry.
func (s *Store) UpdateIdempotencyRecord(ctx context.Context, id string, mutate func(r *store.IdempotencyRecord, found bool) bool) error {
	return updateExpiring(ctx, s, s.idempotencyKey(id), "idempotency record", func(r store.IdempotencyRecord) time.Time { return r.ExpiresAt }, mutate)
}

// updateExpiring is UpdateDedup, UpdateElicitationPrompt and UpdateIdempotencyRecord on key, a record named what
// that ends at expiresAt. A record is found while its key lives: the server's
// expiry decides, so a reader's clock cannot end another pod's record early.
func updateExpiring[R any](ctx context.Context, s *Store, key, what string, expiresAt func(R) time.Time, mutate func(r *R, found bool) bool) error {
	c, err := s.conn(ctx)
	if err != nil {
		return err
	}
	return s.compareAndSet(ctx, c, key, func(raw []byte) ([]byte, time.Duration, bool, error) {
		now := time.Now()
		var r R
		found := raw != nil
		if found {
			if err := json.Unmarshal(raw, &r); err != nil {
				return nil, 0, false, fmt.Errorf("valkey: decode %s: %w", what, err)
			}
		}
		if !mutate(&r, found) {
			return nil, 0, false, nil
		}
		ttl := expiresAt(r).Sub(now)
		if ttl <= 0 {
			return nil, 0, true, nil
		}
		buf, err := json.Marshal(r)
		if err != nil {
			return nil, 0, false, fmt.Errorf("valkey: encode %s: %w", what, err)
		}
		return buf, max(ttl, minExpiry), true, nil
	})
}

// Ping checks the connection; the readiness probe uses it instead of List.
func (s *Store) Ping(ctx context.Context) error {
	c, err := s.conn(ctx)
	if err != nil {
		return err
	}
	if err := s.do(ctx, c, c.B().Ping().Build()).Error(); err != nil {
		return fmt.Errorf("valkey: ping: %w", err)
	}
	return nil
}

// Close releases the connection. Further calls fail.
func (s *Store) Close() error {
	s.connectionGate <- struct{}{}
	defer func() { <-s.connectionGate }()
	s.closed = true
	s.locker.Close()
	if s.client != nil {
		s.client.Close()
		s.client = nil
	}
	return nil
}

func (s *Store) key(k store.Key) string { return s.opts.KeyPrefix + k.String() }

func (s *Store) reviewKey(id string) string { return s.reviewPrefix + id }

func (s *Store) dedupKey(key string) string { return s.dedupPrefix + key }

func (s *Store) elicitationKey(id string) string { return s.elicitationPrefix + id }

func (s *Store) idempotencyKey(id string) string { return s.idempotencyPrefix + id }

// conn returns the client, dialing on first use. A failed dial is not
// remembered: the next call tries again.
func (s *Store) conn(ctx context.Context) (valkeygo.Client, error) {
	select {
	case s.connectionGate <- struct{}{}:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		<-s.connectionGate
		return nil, err
	}
	if s.closed {
		<-s.connectionGate
		return nil, errors.New("valkey: store is closed")
	}
	if s.client != nil {
		client := s.client
		<-s.connectionGate
		return client, nil
	}
	// Initialization belongs to the store; callers may stop waiting without
	// changing the client's timeout for later reconnects. Close joins it.
	connected := make(chan struct{})
	var client valkeygo.Client
	var err error
	go func() {
		defer func() { <-s.connectionGate }()
		client, err = s.newClient()
		if err == nil {
			s.client = client
		}
		close(connected)
	}()
	select {
	case <-connected:
		return client, err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// clientOption is how every client of opts' server connects: the store's and
// the Locker's.
func (opts Options) clientOption() valkeygo.ClientOption {
	return valkeygo.ClientOption{
		InitAddress:      []string{opts.URL},
		Username:         opts.Username,
		Password:         opts.Password,
		SelectDB:         opts.DB,
		TLSConfig:        opts.TLS,
		ClientName:       "klaus-gateway",
		Dialer:           net.Dialer{Timeout: opts.Timeout},
		ConnWriteTimeout: opts.Timeout,
		// Plain commands only: no client-side cache (CLIENT TRACKING, which
		// the server's ACL may not grant), no cluster probe, and no retry
		// that would stretch an outage past the timeout.
		DisableCache: true,
		DisableRetry: true,
		// One connection: PING and every keyed command share it, so the
		// readiness check proves the connection the next command uses, and a
		// connection the server closed is discovered and replaced by the first
		// failing command's retry (see do). The store sends a handful of small
		// commands per turn and needs no multiplexing.
		PipelineMultiplex: -1,
		ForceSingleClient: true,
	}
}

func (s *Store) newClient() (valkeygo.Client, error) {
	c, err := valkeygo.NewClient(s.opts.clientOption())
	if err != nil {
		if c != nil {
			c.Close()
		}
		return nil, fmt.Errorf("valkey: connect %s: %w", s.opts.URL, err)
	}
	return c, nil
}

// do runs cmd under the store's timeout (tighter of ctx and Options.Timeout).
//
// A command that fails because its connection was closed is retried once,
// inside the same deadline: the client drops the dead connection on that
// failure and re-dials it on the retry, so after a Valkey restart or failover
// the first command no longer fails with EOF once the server is back
// (klaus-gateway#261; the store holds one connection, see conn). An outage
// still fails within the timeout, because the second attempt shares the first
// one's deadline. The client's own retry covers read-only commands only, so it
// stays disabled and this covers SET and DEL too.
func (s *Store) do(ctx context.Context, c valkeygo.Client, cmd valkeygo.Completed) valkeygo.ValkeyResult {
	ctx, cancel := context.WithTimeout(ctx, s.opts.Timeout)
	defer cancel()
	// A guard, not a requirement: the client recycles a command's buffers
	// after a successful Do and keeps a failed one intact, so the retry would
	// be safe unpinned. Pinning makes the two sends independent of that detail.
	cmd = cmd.Pin()
	res := c.Do(ctx, cmd)
	if connectionClosed(res.Error()) && ctx.Err() == nil {
		res = c.Do(ctx, cmd)
	}
	return res
}

// connectionClosed reports whether err is the failure of a command whose
// connection went away — not a timeout, not a server reply.
func connectionClosed(err error) bool {
	if err == nil {
		return false
	}
	return errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, net.ErrClosed) || errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, valkeygo.ErrClosing)
}

// scan collects the keys under the prefix. SCAN may repeat a key across
// iterations, so the result is deduplicated.
func (s *Store) scan(ctx context.Context, c valkeygo.Client) ([]string, error) {
	pattern := globEscape(s.opts.KeyPrefix) + "*"
	seen := make(map[string]struct{})
	var keys []string
	var cursor uint64
	for {
		page, err := s.do(ctx, c, c.B().Scan().Cursor(cursor).Match(pattern).Count(scanCount).Build()).AsScanEntry()
		if err != nil {
			return nil, fmt.Errorf("valkey: scan: %w", err)
		}
		for _, k := range page.Elements {
			if _, dup := seen[k]; dup {
				continue
			}
			seen[k] = struct{}{}
			keys = append(keys, k)
		}
		cursor = page.Cursor
		if cursor == 0 {
			return keys, nil
		}
	}
}

// remaining is what is left of ttl counted from since, clamped to
// [minExpiry, ttl] so a future since cannot extend it. A ttl of zero or less
// means no expiry and stays 0.
func remaining(ttl time.Duration, since, now time.Time) time.Duration {
	if ttl <= 0 {
		return 0
	}
	left := max(min(ttl-now.Sub(since), ttl), minExpiry)
	return left
}

// globEscape quotes the characters SCAN MATCH treats as glob syntax.
func globEscape(s string) string {
	var b strings.Builder
	for _, r := range s {
		switch r {
		case '*', '?', '[', ']', '\\':
			b.WriteRune('\\')
		}
		b.WriteRune(r)
	}
	return b.String()
}
