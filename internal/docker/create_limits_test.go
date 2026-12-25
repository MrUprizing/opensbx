package docker

import (
	"math"
	"net/http"
	"testing"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestCreateInvalidLimitsBeforeDockerOrIntent(t *testing.T) {
	c, f := newDockerFixture(t)
	for _, limits := range []runtimeio.ResourceLimits{
		{CPUs: 1e-10}, {CPUs: 0.001}, {CPUs: 0.009}, {CPUs: math.Nextafter(0.01, 0)},
		{Memory: 1}, {Memory: 5}, {CPUs: math.NaN()}, {CPUs: math.Inf(1)}, {Memory: math.MaxInt64},
	} {
		req := fixtureCreateRequest(t, "alpine")
		req.Resources = &limits
		_, err := c.Create(t.Context(), req)
		require.ErrorIs(t, err, sandbox.ErrInvalidInput, "limits: %+v", limits)
	}
	require.Empty(t, f.requests)
	requireNoCreatedSandbox(t, c, f.containerID)
}

func requireNoCreatedSandbox(t *testing.T, c *Client, id string) {
	t.Helper()
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Empty(t, ops)
	rows, err := c.repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
	require.Nil(t, c.getTimerEntry(id))
}

func TestCreateEffectiveLimits(t *testing.T) {
	for _, tc := range []struct {
		name             string
		limits           *runtimeio.ResourceLimits
		memory, nanoCPUs int64
	}{
		{"omitted", nil, 1024 << 20, 1e9},
		{"zero", &runtimeio.ResourceLimits{}, 1024 << 20, 1e9},
		{"minimum", &runtimeio.ResourceLimits{Memory: 6, CPUs: 0.01}, 6 << 20, 1e7},
		{"fraction", &runtimeio.ResourceLimits{CPUs: 0.1234567899}, 1024 << 20, 123456789},
		{"maximum", &runtimeio.ResourceLimits{Memory: 8192, CPUs: 4}, 8192 << 20, 4e9},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			req := fixtureCreateRequest(t, "alpine")
			req.Resources = tc.limits
			created, err := c.Create(t.Context(), req)
			require.NoError(t, err)
			adoptFixtureCreation(t, t.Context(), c, created.ID)
			require.Equal(t, tc.memory, f.createHost.Memory)
			require.Equal(t, tc.nanoCPUs, f.createHost.NanoCPUs)
		})
	}
}

func TestCreateRollsBackUnconfirmedLimits(t *testing.T) {
	for _, tc := range []struct{ name, host string }{
		{"missing config", `null`},
		{"CPU disabled", `{"Memory":1073741824,"NanoCpus":0}`},
		{"different CPU", `{"Memory":1073741824,"NanoCpus":500000000}`},
		{"different memory", `{"Memory":536870912,"NanoCpus":1000000000}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, _ *http.Request) {
				f.inspectWithHostConfig(w, tc.host)
			}
			created, err := c.Create(t.Context(), fixtureCreateRequest(t, "alpine"))
			require.ErrorIs(t, err, sandbox.ErrUnsupported)
			require.Empty(t, created.ID)
			require.Contains(t, f.requests, "POST /containers/container-1/start")
			require.Contains(t, f.requests, "DELETE /containers/container-1")
			requireNoCreatedSandbox(t, c, f.containerID)
		})
	}
}
