package applecontainer

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestAppleCountersUseSingleXPCReply(t *testing.T) {
	// Exercise symbol resolution and the real dictionary ABI without
	// requiring a running service or opening a connection to the host.
	api, err := loadXPC()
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
	require.ErrorContains(t, err, "invalid Apple XPC reply")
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

func TestInventoryDecodesCompleteSnapshotBeforeRelease(t *testing.T) {
	api, err := loadXPC()
	require.NoError(t, err)
	x := *api
	x.connect = func(string, uintptr, uint64, uintptr) uintptr { return x.message() }
	x.cancel = func(uintptr) {}
	x.set = func(_ uintptr, k, v string) {
		require.Equal(t, "com.apple.container.xpc.route", k)
		require.Equal(t, "containerList", v)
	}
	x.send = func(_, _, _ uintptr) uintptr { return x.message() }
	var payload []byte
	x.data = func(_ uintptr, key string, n *uintptr) *byte {
		require.Equal(t, "containers", key)
		*n = uintptr(len(payload))
		return &payload[0]
	}
	const entry = `{"configuration":{"id":"` + fixtureID + `","labels":{"io.opensbx.managed":"` + fixtureID + `"},"resources":{"cpus":2,"memoryInBytes":123},"networks":[]},"status":"running","startedDate":123.5}`
	payload = []byte(`[` + entry + `]`)
	all, err := x.list(t.Context())
	require.NoError(t, err)
	clear(payload)
	index, err := indexContainers(all)
	require.NoError(t, err)
	got, err := ownedInventoryEntry(index, fixtureID)
	require.NoError(t, err)
	require.Equal(t, "123.5", string(got.Status.StartedDate))
	require.NotNil(t, got.Configuration.Networks)
	require.EqualValues(t, 123, got.Configuration.Resources.MemoryInBytes)
	for _, invalid := range []string{"null", "[", "[\"\xff\"]", `[{"status":{"state":"running"}}]`} {
		payload = []byte(invalid)
		_, err = x.list(t.Context())
		require.Error(t, err)
		require.NotErrorIs(t, err, errInventoryUnavailable)
	}
	payload = []byte(`[` + entry + `,` + entry + `]`)
	all, err = x.list(t.Context())
	require.NoError(t, err)
	_, err = indexContainers(all)
	require.ErrorContains(t, err, "duplicate")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = (cliRunner{systemInventory: true}).snapshots(ctx)
	require.ErrorIs(t, err, context.Canceled)
}

func TestAppleCountersCancelPendingReplyBeforeRelease(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	cancelled := make(chan struct{})
	var released []uintptr
	x := containerXPC{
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
	x.cancel = func(uintptr) {}
	x.send = func(_, _, _ uintptr) uintptr { return 0 }
	_, err = x.list(t.Context())
	require.ErrorIs(t, err, errInventoryUnavailable)
	x.connect = func(string, uintptr, uint64, uintptr) uintptr { return 0 }
	_, err = x.read(t.Context(), fixtureID)
	require.ErrorContains(t, err, "unavailable")
}
