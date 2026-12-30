package api

import (
	"context"
	"errors"
	"testing"
	"time"

	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

type warmApp struct {
	sandbox.Application
	items   []sandbox.WarmStatus
	entries []sandbox.WarmUsage
	actions []string
	removed []string
	err     error
}

func (a *warmApp) WarmWithSecurity(_ context.Context, image string, count int, options sandbox.SecurityOptions) (sandbox.WarmStatus, error) {
	item := sandbox.WarmStatus{Image: image, Network: options.Network, Manual: true, Ready: count, Target: count}
	a.items = append(a.items, item)
	return item, a.err
}

func (a *warmApp) ListWarm() []sandbox.WarmStatus { return a.items }

func (a *warmApp) RemoveWarm(_ context.Context, image string) error {
	a.removed = append(a.removed, image)
	return a.err
}

func (a *warmApp) WarmHistory(_ context.Context, action string) (bool, []sandbox.WarmUsage, error) {
	a.actions = append(a.actions, action)
	return action != "off", a.entries, a.err
}

func (a *warmApp) ImageMetrics(context.Context) ([]sandbox.ImageMetrics, error) {
	return []sandbox.ImageMetrics{{Runtime: "docker", ImageRoot: "sha256:abc", Creations: 3, AverageMS: 13.5,
		WarmHits: 1, WarmMisses: 2, LastUsed: time.Unix(1, 0).UTC()}}, a.err
}

func TestImageMetrics(t *testing.T) {
	app := &warmApp{}
	r := testRoutes(app)
	require.JSONEq(t, `[{"runtime":"docker","image":"sha256:abc","creations":3,"average_provisioning_ms":13.5,
		"warm_hits":1,"warm_misses":2,"last_used":"1970-01-01T00:00:01Z"}]`, r.request("GET", "/warm/metrics", "").Body.String())
	app.err = errors.New("storage unavailable")
	requireAPIError(t, r.request("GET", "/warm/metrics", ""), 500, "INTERNAL_ERROR")
}

func TestWarmTargets(t *testing.T) {
	require.Equal(t, 404, testRoutes(&mcpDockerStub{}).request("GET", "/warm", "").Code)
	app := &warmApp{}
	r := testRoutes(app)
	require.JSONEq(t, `[]`, r.request("GET", "/warm", "").Body.String())
	w := r.request("POST", "/warm", `{"image":"local:v1","count":2}`)
	require.Equal(t, 200, w.Code)
	const manual = `{"image":"local:v1","mode":"manual","ready":2,"target":2}`
	require.JSONEq(t, manual, w.Body.String())
	app.items = append(app.items, sandbox.WarmStatus{
		Image: "auto:v2", Target: 1, Paused: true, LastUsed: time.Unix(1, 0).UTC(),
	})
	w = r.request("GET", "/warm", "")
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, `[`+manual+`,{"image":"auto:v2","ready":0,"target":1,"mode":"auto",
		"paused":true,"last_used":"1970-01-01T00:00:01Z"}]`, w.Body.String())
	for _, body := range []string{`{"image":"local:v1"}`, `{"all":true}`} {
		w = r.request("DELETE", "/warm", body)
		require.Equal(t, 204, w.Code)
		require.Empty(t, w.Body.Bytes())
	}
	require.Equal(t, []string{"local:v1", ""}, app.removed)
	w = r.request("POST", "/warm", `{"image":"local:v1","count":1,"security":{"network":"none"}}`)
	require.JSONEq(t, `{"image":"local:v1","mode":"manual","network":"none","ready":1,"target":1}`, w.Body.String())
	w = r.request("POST", "/warm", `{"image":"local:v1","count":1,"security":{"allow_domains":["ok.example"]}}`)
	require.Equal(t, 400, w.Code)
	require.Len(t, app.items, 3)
}

func TestWarmHistory(t *testing.T) {
	app := &warmApp{entries: []sandbox.WarmUsage{{
		Image:    sandbox.WarmImage{Ref: "local:v1", Root: "/private", Manifest: "secret"},
		LastUsed: time.Unix(2, 0).UTC(),
	}}}
	r := testRoutes(app)
	w := r.request("GET", "/warm/history", "")
	require.Equal(t, 200, w.Code)
	require.JSONEq(t, `{"enabled":true,"images":[{"image":"local:v1","last_used":"1970-01-01T00:00:02Z"}]}`, w.Body.String())
	app.entries = nil
	for _, action := range []string{"clear", "off", "on"} {
		w = r.request("POST", "/warm/history/"+action, "")
		require.Equal(t, 200, w.Code)
		if action == "off" {
			require.JSONEq(t, `{"enabled":false,"images":[]}`, w.Body.String())
		} else {
			require.JSONEq(t, `{"enabled":true,"images":[]}`, w.Body.String())
		}
	}
	require.Equal(t, []string{"ls", "clear", "off", "on"}, app.actions)
}

func TestWarmRejectsAmbiguousRequestsBeforeMutation(t *testing.T) {
	app := &warmApp{}
	r := testRoutes(app)
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/warm", `{"image":"a","target":2}`},
		{"POST", "/warm", `{"image":"a"} {}`},
		{"DELETE", "/warm", `{"all":true,"unknown":false}`},
		{"DELETE", "/warm", `{"image":"a","all":true}`},
		{"DELETE", "/warm", `{}`},
		{"POST", "/warm/history/ls", ""},
	} {
		requireAPIError(t, r.request(tc.method, tc.path, tc.body), 400, "BAD_REQUEST")
	}
	require.Empty(t, app.items)
	require.Empty(t, app.removed)
	require.Empty(t, app.actions)
}

func TestWarmServiceErrors(t *testing.T) {
	app := &warmApp{err: context.DeadlineExceeded}
	r := testRoutes(app)
	requireAPIError(t, r.request("POST", "/warm", `{"image":"a","count":1}`), 408, "TIMEOUT")
	app.err = sandbox.ErrInvalidInput
	requireAPIError(t, r.request("DELETE", "/warm", `{"image":"a"}`), 400, "BAD_REQUEST")
	app.err = errors.New("store unavailable")
	requireAPIError(t, r.request("POST", "/warm/history/clear", ""), 500, "INTERNAL_ERROR")
}
