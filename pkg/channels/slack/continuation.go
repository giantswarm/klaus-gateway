package slack

import (
	"context"
	"errors"
	"strings"
	"time"
	"unicode"

	"github.com/giantswarm/klaus-gateway/pkg/channels"
	"github.com/giantswarm/klaus-gateway/pkg/routing/store"
)

const deliveryProgressWriteTimeout = 2 * time.Second

// continuedNothingNote closes a continued turn whose whole answer had already
// been posted before the restart, so the restart notice's promise of a post is
// kept without repeating the reply.
const continuedNothingNote = "Done. The reply above is complete."

// continueFrom skips rendered text and adopts an existing streamed message.
func (w *batchedWriter) continueFrom(progress store.DeliveryProgress) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.carried = progress
	w.skipText = progress.TextLen
	w.streamTS, w.streamed, w.streamAdopted = progress.StreamTS, progress.StreamLen, progress.StreamTS != ""
	if progress.StreamTS != "" {
		// The adopted message is one of the turn's streamed messages, so a
		// connector prompt taking the turn over retracts it like the rest.
		w.streamMessages = append(w.streamMessages, progress.StreamTS)
	}
}

func (w *batchedWriter) continued() bool {
	return w.carried.TextLen > 0
}

// skipDelivered trims from content the answer text a previous process
// posted, as long as any is left to skip. The recorded length is a length of
// whole deltas, so the cut falls on a rune boundary. The whitespace the cut
// leaves at the front of what follows — the paragraph break before the
// agent's next sentence, usually — is dropped too, so the continued reply
// does not open with blank lines; it is counted with the delivered text so a
// second restart cuts at the right place.
func (w *batchedWriter) skipDelivered(content string) string {
	if w.skipText > 0 {
		n := min(w.skipText, len(content))
		w.skipText -= n
		content = content[n:]
		w.trimLead = w.skipText == 0
	}
	if w.trimLead {
		trimmed := strings.TrimLeftFunc(content, unicode.IsSpace)
		w.mu.Lock()
		w.leadTrimmed += len(content) - len(trimmed)
		w.mu.Unlock()
		content = trimmed
		w.trimLead = content == ""
	}
	return content
}

// noteDelivered records what the turn has delivered so far — the answer text
// that landed (what the previous process posted plus what this one appended)
// and the stream it is landing in — through the writer's sink, when it has
// one. Narration is deliberately absent from the text count: a continuing
// process replays the answer, never the narration, so counting it would cut
// the answer in the wrong place.
func (w *batchedWriter) noteDelivered(ctx context.Context) {
	if w.onDeliveryProgress == nil {
		return
	}
	w.mu.Lock()
	progress := store.DeliveryProgress{
		TextLen:   w.carried.TextLen + w.leadTrimmed + w.appendedLen,
		StreamTS:  w.streamTS,
		StreamLen: w.streamed,
	}
	w.mu.Unlock()
	w.onDeliveryProgress(ctx, progress)
}

// Progress writes survive shutdown's final flush, but never lock loss.
func (a *Adapter) recordDeliveryProgress(ctx context.Context, slackChannel, threadID, taskID string, progress store.DeliveryProgress) {
	wctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliveryProgressWriteTimeout)
	defer cancel()
	err := a.gw.UpdateThreadRecord(wctx, ChannelName, slackChannel, threadID, func(e *store.Entry, found bool) bool {
		if !found || taskID == "" || e.TaskID != taskID || errors.Is(context.Cause(ctx), channels.ErrTurnLockLost) {
			return false
		}
		e.DeliveryProgress = progress
		return true
	})
	if err != nil {
		a.Logger.Warn("slack: record of the turn's delivered reply not written", "thread", threadID, "error", err)
	}
}
