package a2a

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"testing/synctest"
	"time"

	a2apkg "github.com/a2aproject/a2a-go/v2/a2a"
	"github.com/stretchr/testify/require"
)

func notAccepted(metadata map[string]string) error {
	metadata["reason"] = reasonSendNotAccepted
	return a2apkg.NewError(a2apkg.ErrUnsupportedOperation, "input was not accepted").WithErrorInfoMeta(metadata)
}

func TestRetryUnaccepted(t *testing.T) {
	client := &Client{logger: slog.New(slog.DiscardHandler)}

	t.Run("waits retryAfterMs, doubled up to the longest wait, within the window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			start := time.Now()
			var sentAt []time.Duration
			err := client.retryUnaccepted(t.Context(), "s1", func() error {
				sentAt = append(sentAt, time.Since(start))
				return notAccepted(map[string]string{"retryAfterMs": "1000"})
			})
			require.ErrorIs(t, err, a2apkg.ErrUnsupportedOperation, "past the window the refusal is the caller's")
			require.Equal(t, []time.Duration{0, time.Second, 3 * time.Second, 5 * time.Second}, sentAt[:4])
			require.LessOrEqual(t, time.Since(start), sendRetryWindow)
			require.Greater(t, time.Since(start), sendRetryWindow-sendRetryMaxWait)
		})
	})

	t.Run("a stopped turn is not sent again", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			sends := 0
			err := client.retryUnaccepted(ctx, "s1", func() error {
				sends++
				cancel()
				return notAccepted(map[string]string{})
			})
			require.ErrorIs(t, err, context.Canceled)
			require.Equal(t, 1, sends)
		})
	})

	t.Run("any other error is returned at once", func(t *testing.T) {
		for _, refused := range []error{
			errors.New("connection reset"),
			a2apkg.ErrTaskNotFound,
			a2apkg.NewError(a2apkg.ErrUnsupportedOperation, "input was not accepted"),
			a2apkg.NewError(a2apkg.ErrUnsupportedOperation, "busy").WithErrorInfoMeta(map[string]string{"reason": reasonTurnActive}),
			a2apkg.NewError(a2apkg.ErrInternalError, "x").WithErrorInfoMeta(map[string]string{"reason": reasonSendNotAccepted}),
		} {
			sends := 0
			err := client.retryUnaccepted(t.Context(), "s1", func() error { sends++; return refused })
			require.Equal(t, refused, err)
			require.Equal(t, 1, sends)
		}
	})
}
