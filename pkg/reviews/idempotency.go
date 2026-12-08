package reviews

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"strings"
	"time"

	"github.com/giantswarm/klaus-gateway/pkg/auth/satoken"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

// A caller makes a request safe to send again by giving it an Idempotency-Key
// (draft-ietf-httpapi-idempotency-key-header). The first request with a key
// reserves it in the store, runs, and keeps its answer under it; the same
// request sent again with the key is answered from there and posts nothing,
// and another request with the key is refused. A key is its caller's own: two
// ServiceAccounts never share one.
const (
	idempotencyKeyHeader = "Idempotency-Key"
	// idempotencyKeyMax bounds a key, in bytes.
	idempotencyKeyMax = 128
	// idempotencyDocs is the published idempotency specification the draft
	// asks a resource for (section 2.3); every refusal's problem type points
	// at it.
	idempotencyDocs = "https://github.com/giantswarm/klaus-gateway/blob/main/docs/api.md#retries-idempotency-key"
	// idempotencyRetention is how long the answer to a request with a key is
	// kept.
	idempotencyRetention = 7 * 24 * time.Hour
	// reservedRunTimeout bounds the request that reserved a key. A reservation
	// still without an answer after reservationTimeout expires, left by a
	// gateway that stopped before answering, and the request runs again: the
	// gap above reservedRunTimeout leaves room for saving the answer.
	reservedRunTimeout = 2 * time.Minute
	reservationTimeout = 5 * time.Minute
)

// requestHandler serves one route for an authenticated caller and the request
// decoded from its body.
type requestHandler[T any] func(w http.ResponseWriter, r *http.Request, caller satoken.Identity, request T)

// serve authenticates the caller, decodes the body into the route's request,
// then runs next: once per Idempotency-Key when the request carries one.
func serve[T any](h *Handler, next requestHandler[T]) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		caller, ok := h.authenticate(w, r)
		if !ok {
			return
		}
		fieldLines := r.Header.Values(idempotencyKeyHeader)
		var key string
		if len(fieldLines) > 0 {
			var err error
			if key, err = parseIdempotencyKey(strings.Join(fieldLines, ", ")); err != nil {
				writeProblem(w, http.StatusBadRequest, "Idempotency-Key is invalid", err.Error())
				return
			}
		}
		var request T
		if !decodeBody(w, r, &request) {
			return
		}
		if len(fieldLines) == 0 {
			next(w, r, caller, request)
			return
		}
		once(h, w, r, caller, key, request, next)
	}
}

// once runs next for the first request with key and answers every later one
// from its idempotency record. The reservation is a compare-and-set in the
// store, so of requests sent at once, on any replica, one runs and the others
// are told it is running.
func once[T any](h *Handler, w http.ResponseWriter, r *http.Request, caller satoken.Identity, key string, request T, next requestHandler[T]) {
	fingerprint, err := idempotencyFingerprint(r.Method, r.URL.EscapedPath(), request)
	if err != nil {
		h.Logger.Error("idempotency: the request could not be fingerprinted", "caller", caller.Username, "path", r.URL.Path, "error", err)
		http.Error(w, "the request could not be fingerprinted", http.StatusInternalServerError)
		return
	}
	id := idempotencyRecordID(caller, key)
	now := time.Now()
	reservation := store.IdempotencyRecord{
		Fingerprint: fingerprint,
		ReservedAt:  now,
		ExpiresAt:   now.Add(reservationTimeout),
	}
	var held store.IdempotencyRecord
	reserved := false
	// Detached like the run: a reservation written as the caller hangs up
	// must be answered, or it holds the key until it expires.
	err = h.Idempotency.UpdateIdempotencyRecord(context.WithoutCancel(r.Context()), id, func(record *store.IdempotencyRecord, found bool) bool {
		reserved = !found
		if !reserved {
			held = *record
			return false
		}
		*record = reservation
		return true
	})
	switch {
	case err != nil:
		h.Logger.Error("idempotency: the key could not be reserved", "record", "idempotency_store_failed", "caller", caller.Username, "path", r.URL.Path, "error", err)
		writeProblem(w, http.StatusServiceUnavailable, "Idempotency-Key could not be checked", "the routing store did not answer; send the request again")
	case reserved:
		run(h, w, r, caller, id, reservation, request, next)
	case held.Fingerprint != reservation.Fingerprint:
		h.Logger.Warn("idempotency: the key was sent with a different request", "record", "idempotency_key_reused", "caller", caller.Username, "path", r.URL.Path)
		writeProblem(w, http.StatusUnprocessableEntity, "Idempotency-Key is already used", "this Idempotency-Key was sent with another method, path or body")
	case held.Status == 0:
		h.Logger.Info("idempotency: the request with the key is still running", "record", "idempotency_outstanding", "caller", caller.Username, "path", r.URL.Path)
		w.Header().Set("Retry-After", "1")
		writeProblem(w, http.StatusConflict, "A request is outstanding for this Idempotency-Key", "the first request with this Idempotency-Key is still running; send it again in a moment")
	default:
		h.Logger.Info("idempotency: answered from the idempotency record", "record", "idempotency_replayed", "caller", caller.Username, "path", r.URL.Path, "status", held.Status)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(held.Status)
		_, _ = io.WriteString(w, held.Body)
	}
}

// run serves the request that reserved the key and keeps its answer: a
// success under the key for idempotencyRetention; any other answer frees the
// key, since the gateway reports the request as not done and it may be sent
// again. The request keeps running when its caller hangs up, so that the
// caller's retry finds the answer instead of posting a second time.
func run[T any](h *Handler, w http.ResponseWriter, r *http.Request, caller satoken.Identity, id string, reservation store.IdempotencyRecord, request T, next requestHandler[T]) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(r.Context()), reservedRunTimeout)
	defer cancel()
	recorded := &recorder{header: http.Header{}}
	next(recorded, r.WithContext(ctx), caller, request)
	succeeded := recorded.status >= 200 && recorded.status < 300
	err := h.Idempotency.UpdateIdempotencyRecord(context.WithoutCancel(r.Context()), id, func(record *store.IdempotencyRecord, found bool) bool {
		if !found || record.Fingerprint != reservation.Fingerprint || !record.ReservedAt.Equal(reservation.ReservedAt) {
			return false
		}
		if succeeded {
			record.Status, record.Body = recorded.status, recorded.body.String()
			record.ExpiresAt = time.Now().Add(idempotencyRetention)
		} else {
			*record = store.IdempotencyRecord{}
		}
		return true
	})
	if err != nil {
		h.Logger.Error("idempotency: the answer could not be kept", "record", "idempotency_store_failed", "caller", caller.Username, "path", r.URL.Path, "status", recorded.status, "error", err)
	}
	recorded.writeTo(w)
}

// idempotencyRecordID names the record of key sent by caller: the draft's
// composite key of the client's key and attributes known only to the resource
// (section 5). The ServiceAccount's UID is part of it, so a ServiceAccount
// deleted and created again under the same name does not inherit the records
// of the one before.
func idempotencyRecordID(caller satoken.Identity, key string) string {
	sum := sha256.Sum256([]byte(caller.Username + "\n" + caller.UID + "\n" + key))
	return hex.EncodeToString(sum[:])
}

// idempotencyFingerprint is the draft's idempotency fingerprint (section 2.4),
// by field value match: a digest of the request's method, path and the request
// as the route decoded it, encoded again. Two bodies the route reads as the
// same request share a fingerprint, whatever their field order, whitespace or
// escaping; bodies it reads differently never do.
func idempotencyFingerprint(method, path string, request any) (string, error) {
	encoded, err := json.Marshal(request)
	if err != nil {
		return "", err
	}
	h := sha256.New()
	_, _ = io.WriteString(h, method+" "+path+"\n")
	_, _ = h.Write(encoded)
	return hex.EncodeToString(h.Sum(nil)), nil
}

// recorder holds the answer of the request that reserved a key until the
// answer is kept, then writes it out.
type recorder struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (rec *recorder) Header() http.Header { return rec.header }

func (rec *recorder) WriteHeader(status int) {
	if rec.status == 0 {
		rec.status = status
	}
}

func (rec *recorder) Write(b []byte) (int, error) {
	rec.WriteHeader(http.StatusOK)
	return rec.body.Write(b)
}

func (rec *recorder) writeTo(w http.ResponseWriter) {
	maps.Copy(w.Header(), rec.header)
	if rec.status != 0 {
		w.WriteHeader(rec.status)
	}
	_, _ = w.Write(rec.body.Bytes())
}

// parseIdempotencyKey parses the field value as an RFC 9651 Item whose bare
// item is a String (RFC 9651 section 4.2.5), as the draft requires. Parameters
// are refused: the draft defines none. The key is 1 to idempotencyKeyMax bytes.
func parseIdempotencyKey(value string) (string, error) {
	value = strings.Trim(value, " ")
	if !strings.HasPrefix(value, `"`) {
		return "", fmt.Errorf("%s must be a quoted Structured Field String, such as \"review-4711-1\"", idempotencyKeyHeader)
	}
	var key strings.Builder
	for i := 1; i < len(value); i++ {
		c := value[i]
		switch {
		case c == '\\':
			i++
			if i == len(value) || (value[i] != '"' && value[i] != '\\') {
				return "", fmt.Errorf("%s has an invalid escape", idempotencyKeyHeader)
			}
			key.WriteByte(value[i])
		case c == '"':
			if i != len(value)-1 {
				return "", fmt.Errorf("%s must be a single String with no parameters", idempotencyKeyHeader)
			}
			if key.Len() == 0 || key.Len() > idempotencyKeyMax {
				return "", fmt.Errorf("%s must be 1 to %d bytes", idempotencyKeyHeader, idempotencyKeyMax)
			}
			return key.String(), nil
		case c < 0x20 || c > 0x7e:
			return "", fmt.Errorf("%s may hold printable ASCII only", idempotencyKeyHeader)
		default:
			key.WriteByte(c)
		}
	}
	return "", fmt.Errorf("%s has no closing quote", idempotencyKeyHeader)
}

// problem is an RFC 9457 problem detail, the shape of the draft's refusals.
type problem struct {
	Type   string `json:"type"`
	Title  string `json:"title"`
	Status int    `json:"status"`
	Detail string `json:"detail"`
}

func writeProblem(w http.ResponseWriter, status int, title, detail string) {
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(problem{Type: idempotencyDocs, Title: title, Status: status, Detail: detail})
}
