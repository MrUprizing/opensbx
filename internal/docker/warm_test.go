package docker

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/stretchr/testify/require"
)

func TestWarmCheckClaimFailuresAndDiscard(t *testing.T) {
	c, f := newDockerFixture(t)
	deadline := time.Now().Add(time.Hour)
	id := f.containerID
	row := fixtureOwner("public", id, "demo")
	row.Warm, row.Ephemeral, row.ExpiresAt = true, true, &deadline
	require.NoError(t, c.repo.CreateOwnership(row))
	f.responses = map[string][]int{"GET /containers/container-1/json": {404}}
	limits := sandbox.ResourceLimits{MemoryMB: 1024, CPUs: 1}
	image := sandbox.WarmImage{Root: row.ImageRoot, Isolation: row.Isolation, Policy: *row.Security, Resources: limits}
	action := runtimeio.WarmAction{ID: "public", Image: image, Resources: limits, TTL: time.Minute}
	for _, invalid := range []sandbox.ResourceLimits{{CPUs: 0.001}, {MemoryMB: 5}} {
		check := action
		check.Image.Resources = invalid
		require.ErrorIs(t, c.HandleWarm(t.Context(), id, check), sandbox.ErrInvalidInput)
		claim := action
		claim.Claim, claim.Resources = true, invalid
		require.ErrorIs(t, c.HandleWarm(t.Context(), id, claim), sandbox.ErrInvalidInput)
	}
	require.Empty(t, f.requests)
	require.ErrorIs(t, c.HandleWarm(t.Context(), id, runtimeio.WarmAction{ID: "other"}), sandbox.ErrNotFound)
	require.ErrorIs(t, c.HandleWarm(t.Context(), id, action), sandbox.ErrNotFound)
	require.NoError(t, c.HandleWarm(t.Context(), id, action))
	action.Claim = true
	require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_claim BEFORE UPDATE ON sandboxes
		BEGIN SELECT RAISE(ABORT, 'claim failed'); END`).Error)
	require.ErrorContains(t, c.HandleWarm(t.Context(), id, action), "claim failed")
	require.Nil(t, c.getTimerEntry(id))
	require.NoError(t, c.HandleWarm(t.Context(), id, runtimeio.WarmAction{ID: "public", Discard: true}))
	owner, err := c.repo.FindByNativeID(id)
	require.NoError(t, err)
	require.Nil(t, owner)
	require.Contains(t, f.requests, "DELETE /containers/container-1")
}

type warmTransport struct {
	info      container.InspectResponse
	sampling  chan struct{}
	onUpdate  func(*container.InspectResponse)
	warnings  []string
	updates   int
	updateErr error
}

func (tr *warmTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	var data any
	switch req.Method + " " + req.URL.Path {
	case "GET /v1.53/containers/container-1/json":
		if tr.updates > 0 && tr.sampling != nil {
			select {
			case <-tr.sampling:
			case <-time.After(time.Second):
				return nil, fmt.Errorf("verification did not overlap the baseline read")
			}
		}
		data = tr.info
	case "GET /v1.53/containers/container-1/stats":
		if tr.sampling == nil || tr.updates != 1 || req.URL.Query().Get("one-shot") != "true" {
			return nil, fmt.Errorf("unexpected baseline request: %s", req.URL)
		}
		close(tr.sampling)
		data = map[string]any{"memory_stats": map[string]int{"limit": 1024}, "cpu_stats": map[string]int{"system_cpu_usage": 1}}
	case "POST /v1.53/containers/container-1/update":
		tr.updates++
		if tr.updateErr != nil {
			return nil, tr.updateErr
		}
		var update container.UpdateConfig
		if err := json.NewDecoder(req.Body).Decode(&update); err != nil {
			return nil, err
		}
		tr.info.HostConfig.Resources = update.Resources
		if tr.onUpdate != nil {
			tr.onUpdate(&tr.info)
		}
		data = map[string]any{"Warnings": tr.warnings}
	default:
		return nil, fmt.Errorf("unexpected Docker request: %s %s", req.Method, req.URL.Path)
	}
	body, err := json.Marshal(data)
	return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(body))}, err
}

func TestElasticClaimRequiresVerifiedLiveUpdate(t *testing.T) {
	for _, tc := range []struct {
		name   string
		change func(*container.InspectResponse)
	}{
		{"success", nil},
		{"defaults", nil},
		{"restart", func(i *container.InspectResponse) { i.State.Pid++ }},
		{"swap ignored", func(i *container.InspectResponse) { i.HostConfig.MemorySwap = 512 << 20 }},
		{"CPU ignored", func(i *container.InspectResponse) { i.HostConfig.NanoCPUs = 250000000 }},
		{"memory ignored", func(i *container.InspectResponse) { i.HostConfig.Memory = 256 << 20 }},
		{"owner changed", func(i *container.InspectResponse) { i.Config.Labels[ownerLabel] = "other" }},
		{"volume appeared", func(i *container.InspectResponse) { i.Config.Volumes = map[string]struct{}{"/data": {}} }},
		{"bind appeared", func(i *container.InspectResponse) { i.HostConfig.Binds = []string{"/data:/data"} }},
		{"warning", nil},
		{"transport failure", nil},
		{"shrink", nil},
		{"isolation changed", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tr := &warmTransport{onUpdate: tc.change, info: container.InspectResponse{
				ID: "container-1", Image: "image-id",
				Config: &container.Config{Labels: map[string]string{ownerLabel: "token"}},
				State:  &container.State{Running: true, Pid: 42, StartedAt: "2026-01-01T00:00:00Z"},
				HostConfig: &container.HostConfig{Runtime: "runc", Resources: container.Resources{
					Memory: 256 << 20, MemorySwap: 512 << 20, NanoCPUs: 250000000,
				}},
			}}
			dc, _ := newDockerFixtureWithRoundTripper(t, tr)
			dc.startup.ElasticWarm = true
			expires := time.Now().Add(time.Hour)
			row := fixtureOwner("public", tr.info.ID, "demo")
			row.NativeImage, row.AttemptToken = tr.info.Image, tr.info.Config.Labels[ownerLabel]
			row.Warm, row.Ephemeral, row.ExpiresAt = true, true, &expires
			require.NoError(t, dc.repo.CreateOwnership(row))
			action := runtimeio.WarmAction{ID: "public", Claim: true, TTL: time.Minute,
				Image: sandbox.WarmImage{Root: row.ImageRoot, Isolation: row.Isolation, Policy: *row.Security,
					Resources: sandbox.ResourceLimits{MemoryMB: 256, CPUs: 0.25}},
				Resources: sandbox.ResourceLimits{MemoryMB: 2048, CPUs: 1.5}}
			if tc.name == "warning" {
				tr.warnings = []string{"ignored"}
			}
			if tc.name == "transport failure" {
				tr.updateErr = io.ErrUnexpectedEOF
			}
			if tc.name == "shrink" {
				action.Resources.MemoryMB = 128
			}
			if tc.name == "isolation changed" {
				dc.startup.Isolation = "gvisor"
			}
			if tc.name == "defaults" {
				action.Resources = sandbox.ResourceLimits{}
			}
			if tc.name == "success" || tc.name == "restart" {
				tr.sampling = make(chan struct{})
				action.ProvisioningStarted = time.Now()
			}
			err := dc.HandleWarm(t.Context(), row.NativeID, action)
			success := tc.name == "success" || tc.name == "defaults"
			if success {
				require.NoError(t, err)
				dc.cancelTimer(row.NativeID)
				if tc.name == "defaults" {
					require.EqualValues(t, 1024<<20, tr.info.HostConfig.Memory)
					require.EqualValues(t, 1e9, tr.info.HostConfig.NanoCPUs)
					require.EqualValues(t, 2048<<20, tr.info.HostConfig.MemorySwap)
				} else {
					require.EqualValues(t, 4096<<20, tr.info.HostConfig.MemorySwap)
				}
			} else {
				require.Error(t, err)
			}
			require.Equal(t, tc.name != "shrink" && tc.name != "isolation changed", tr.updates == 1)
			stored, err := dc.repo.FindByNativeID(row.NativeID)
			require.NoError(t, err)
			require.NotNil(t, stored)
			require.Equal(t, !success, stored.Warm)
			require.Equal(t, stored.Warm, stored.Ephemeral)
		})
	}
}
