package applecontainer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppleCountersUseSingleXPCReply(t *testing.T) {
	// Exercise symbol resolution and the real dictionary ABI without
	// requiring a running service or opening a connection to the host.
	api, err := loadStatsXPC()
	require.NoError(t, err)
	x := *api
	x.connect = func(service string, _ uintptr, _ uint64, _ uintptr) uintptr {
		require.Equal(t, "com.apple.container.apiserver", service)
		return x.message()
	}
	var cancellations int
	x.cancel = func(uintptr) { cancellations++ }
	x.send = func(_, _, _ uintptr) uintptr { return x.message() }
	_, err = x.read(t.Context(), fixtureID)
	require.ErrorContains(t, err, "invalid Apple stats reply")
	body := []byte(`{"id":"` + fixtureID + `","cpuUsageUsec":27,"memoryUsageBytes":12,"memoryLimitBytes":42,"numProcesses":2}`)
	x.data = func(_ uintptr, field string, n *uintptr) *byte {
		require.Equal(t, "statistics", field)
		*n = uintptr(len(body))
		return &body[0]
	}
	s, err := x.read(t.Context(), fixtureID)
	require.NoError(t, err)
	require.NoError(t, s.validate(fixtureID))
	require.Error(t, s.validate("other"))
	require.EqualValues(t, 27000, *s.stats().Counters.CPUNS)
	require.Equal(t, 2, cancellations)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = (cliRunner{}).counters(ctx, fixtureID)
	require.ErrorIs(t, err, context.Canceled)
}

func TestAppleCountersCancelPendingReplyBeforeRelease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan struct{})
	var released []uintptr
	x := statsXPC{
		connect: func(string, uintptr, uint64, uintptr) uintptr { return 1 },
		cancel:  func(uintptr) { close(cancelled) },
		message: func() uintptr { return 2 },
		set:     func(uintptr, string, string) {},
		send: func(_, _, _ uintptr) uintptr {
			cancel()
			<-cancelled
			return 0
		},
		release: func(obj uintptr) { released = append(released, obj) },
	}
	_, err := x.read(ctx, fixtureID)
	require.Error(t, err)
	require.Equal(t, []uintptr{2, 1}, released)
	x.connect = func(string, uintptr, uint64, uintptr) uintptr { return 0 }
	_, err = x.read(t.Context(), fixtureID)
	require.ErrorContains(t, err, "unavailable")
}
