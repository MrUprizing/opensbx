package api

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
	"opensbx/models"
)

type volumeApp struct{ sandbox.Application }

func (volumeApp) CreateVolume(_ context.Context, parent, name string, size int64) (sandbox.Volume, error) {
	return sandbox.Volume{Name: name, ParentID: parent, SizeMiB: size}, nil
}
func (a volumeApp) GetVolume(ctx context.Context, parent, ref string) (sandbox.Volume, error) {
	if ref == "missing" {
		return sandbox.Volume{}, sandbox.ErrVolumeNotFound
	}
	if ref == "failed" {
		return sandbox.Volume{}, errors.New("private storage path")
	}
	return a.CreateVolume(ctx, parent, ref, 0)
}
func (a volumeApp) ListVolumes(ctx context.Context, parent string) ([]sandbox.Volume, error) {
	v, err := a.GetVolume(ctx, parent, "example")
	return []sandbox.Volume{v}, err
}
func (volumeApp) DeleteVolume(_ context.Context, parent, ref string) error {
	if ref == "busy" {
		return errors.Join(sandbox.ErrConflict, errors.New("private storage path"))
	}
	return nil
}
func (volumeApp) Inspect(context.Context, sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{Mounts: []sandbox.Mount{{Volume: "example", Destination: "/cache"}}}, nil
}

func TestVolumeContracts(t *testing.T) {
	app := volumeApp{}
	r := testRoutes(app)
	session := newMCPTestSession(t, app)
	call := func(tool string, args any) string {
		t.Helper()
		out, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		return mcpSuccess(t, out, err)
	}
	for _, versions := range []bool{false, true} {
		path, tool, key := "/volumes", "volume_", "volumes"
		listArgs := map[string]string{}
		getArgs := map[string]string{"id": "example"}
		createArgs := map[string]any{"name": "example", "size_mib": 128}
		body := `{"name":"example","size_mib":128}`
		if versions {
			path, tool, key = "/volumes/cache/versions", "volume_version_", "versions"
			listArgs["id"] = "cache"
			getArgs = map[string]string{"id": "cache", "version": "example"}
			createArgs = map[string]any{"id": "cache", "name": "example"}
			body = `{"name":"example"}`
		}
		w := r.request("POST", path, body)
		require.Equal(t, 201, w.Code, w.Body.String())
		require.JSONEq(t, w.Body.String(), call(tool+"create", createArgs))
		w = r.request("GET", path+"/example", "")
		require.Equal(t, 200, w.Code)
		require.JSONEq(t, w.Body.String(), call(tool+"get", getArgs))
		w = r.request("GET", path, "")
		require.Equal(t, 200, w.Code)
		require.JSONEq(t, `{"`+key+`":`+w.Body.String()+`}`, call(tool+"list", listArgs))
		require.Equal(t, 204, r.request("DELETE", path+"/example", "").Code)
		require.JSONEq(t, `{"status":"deleted"}`, call(tool+"delete", getArgs))
		for _, tc := range []struct {
			method, id string
			status     int
		}{{"GET", "missing", 404}, {"GET", "failed", 500}, {"DELETE", "busy", 409}} {
			w = r.request(tc.method, path+"/"+tc.id, "")
			require.Equal(t, tc.status, w.Code)
			require.NotContains(t, w.Body.String(), "private")
		}
	}
	for _, body := range []string{`null`, `{}`, `{"name":"a","size_mib":0}`, `{"name":"a","size_mib":null}`, `{"name":"a","name":"b"}`, `{"name":"a","source":"/host"}`} {
		require.Equal(t, 400, r.request("POST", "/volumes", body).Code)
	}
	for _, body := range []string{`null`, `{}`, `{"name":""}`, `{"name":"a","name":"b"}`} {
		require.Equal(t, 400, r.request("POST", "/volumes/cache/versions", body).Code)
	}
	for _, tool := range []string{"volume_version_delete", "volume_version_get", "volume_version_list", "volume_version_create"} {
		args := map[string]string{"id": ""}
		switch tool {
		case "volume_version_create":
			args["name"] = "example"
		case "volume_version_delete", "volume_version_get":
			args["version"] = "example"
		}
		out, err := session.CallTool(t.Context(), &mcp.CallToolParams{Name: tool, Arguments: args})
		require.NoError(t, err)
		require.True(t, out.IsError)
	}
}

func TestMountConversionAndValidation(t *testing.T) {
	var req models.CreateSandboxRequest
	for _, bad := range []string{`null`, `{}`, `[null]`, `[{"Volume":"cache"}]`, `[{"volume":"cache","volume":"other"}]`, `[{"read_only":null}]`, `[{"source":"/host"}]`} {
		require.Error(t, decodeSandboxJSON(strings.NewReader(`{"mounts":`+bad+`}`), &req))
	}
	require.NoError(t, decodeSandboxJSON(strings.NewReader(`{"image":"app","mounts":[{"volume":"example","destination":"/cache"}]}`), &req))
	opts, err := creationOptions(req)
	require.NoError(t, err)
	require.Equal(t, []sandbox.Mount{{Volume: "example", Destination: "/cache"}}, opts.Mounts)
	detail, err := (&facade{app: volumeApp{}}).Inspect(t.Context(), "id")
	require.NoError(t, err)
	require.Equal(t, req.Mounts, detail.Mounts)
}

func TestVolumeFacadeRejectsUnsupportedApplications(t *testing.T) {
	f := &facade{app: sandbox.Application(nil)}
	_, err := f.createVolume(t.Context(), "", models.CreateVolumeRequest{Name: "cache"})
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = f.getVolume(t.Context(), "", "cache")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	_, err = f.listVolumes(t.Context(), "")
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, f.deleteVolume(t.Context(), "", "cache"), sandbox.ErrUnsupported)
}
