package valkey_test

import (
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/stretchr/testify/require"
	"github.com/valkey-io/valkey-go/valkeylock"
)

// Two stores on one server are two gateway replicas: a lock one holds the
// other cannot take until it is released.
func TestLocker_OneHolderAcrossStores(t *testing.T) {
	server := miniredis.RunT(t)
	first, second := newStore(t, server.Addr()), newStore(t, server.Addr())

	held, release, err := first.Locker().TryWithContext(t.Context(), "turn:slack|C1|T1")
	require.NoError(t, err)
	require.Equal(t, []string{"klaus-gateway:lock:0:turn:slack|C1|T1"}, server.Keys(), "the lock sits next to the routing keys")

	_, _, err = second.Locker().TryWithContext(t.Context(), "turn:slack|C1|T1")
	require.ErrorIs(t, err, valkeylock.ErrNotLocked)

	release()
	require.Error(t, held.Err())
	_, releaseSecond, err := second.Locker().TryWithContext(t.Context(), "turn:slack|C1|T1")
	require.NoError(t, err)
	t.Cleanup(releaseSecond)

	require.NoError(t, first.Close())
	_, _, err = first.Locker().TryWithContext(t.Context(), "turn:slack|C1|T2")
	require.ErrorIs(t, err, valkeylock.ErrLockerClosed)
}
