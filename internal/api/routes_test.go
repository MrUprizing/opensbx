package api

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"opensbx/internal/sandbox"
	"opensbx/models"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
)

type routes struct{ http.Handler }

func testRoutes(app sandbox.Application) routes {
	r := gin.New()
	New(app).RegisterRoutes(r.Group("/v1"))
	return routes{r}
}

func (r routes) request(method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, "/v1"+path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func requireAPIError(t *testing.T, w *httptest.ResponseRecorder, status int, code string) {
	t.Helper()
	require.Equal(t, status, w.Code, w.Body.String())
	var body ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
	require.Equal(t, code, body.Code)
	require.NotEmpty(t, body.Message)
}

type metadataApp struct{ sandbox.Application }

func (metadataApp) List(context.Context) ([]sandbox.Summary, error) {
	return []sandbox.Summary{{ID: "sb", Image: "sha256:1", ImageRef: "local:v1"}}, nil
}

func (metadataApp) Inspect(_ context.Context, id sandbox.SandboxID) (sandbox.Detail, error) {
	return sandbox.Detail{
		Summary: sandbox.Summary{ID: id},
		Metadata: sandbox.Metadata{
			CreatedAt: new(time.Unix(1700000000, 0).UTC()), SourceType: "workspace",
			InitialResources: sandbox.ResourceLimits{MemoryMB: 512},
			Workspace:        sandbox.WorkspaceMetadata{Destination: "/work"},
			Activity:         sandbox.Activity{Commands: 12, FailedCommands: 1, PeakMemoryBytes: new(int64(8000))},
		},
		Security: &sandbox.SecurityPolicy{Profile: "restricted", Network: "none", ReadOnly: true, PIDs: 16},
	}, nil
}

func TestSandboxDisplayAndEnforcementMetadata(t *testing.T) {
	r := testRoutes(metadataApp{})
	w := r.request("GET", "/sandboxes", "")
	require.Equal(t, 200, w.Code)
	require.NotContains(t, w.Body.String(), "image_ref")
	w = r.request("GET", "/sandboxes?display=true", "")
	require.Contains(t, w.Body.String(), `"image_ref":"local:v1"`)
	require.Contains(t, w.Body.String(), `"image":"sha256:1"`)

	w = r.request("GET", "/sandboxes/sb", "")
	var detail models.SandboxDetail
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &detail))
	require.Equal(t, &models.SecurityPolicy{Profile: "restricted", Network: "none", ReadOnly: true}, detail.Security)
	require.Equal(t, new(int64(16)), detail.Resources.PIDs)
	require.Nil(t, detail.Resources.StorageMiB)
	require.EqualValues(t, 512, detail.InitialResources.Memory)
	require.Equal(t, "/work", detail.Workspace.Destination)
	require.EqualValues(t, 12, detail.Activity.Commands)
	require.EqualValues(t, 1, detail.Activity.FailedCommands)
	require.EqualValues(t, 8000, *detail.Activity.PeakMemoryBytes)
}

func TestInvalidMutationsRejectedBeforeDispatch(t *testing.T) {
	r := testRoutes(metadataApp{})
	for _, tc := range []struct{ method, path, body string }{
		{"POST", "/sandboxes", `{"image":"local","ports":["65536"]}`},
		{"POST", "/sandboxes", `{"image":"local","timeout":9223372037}`},
		{"POST", "/sandboxes/sb/renew-expiration", `{"timeout":9223372037}`},
		{"PUT", "/sandboxes/sb/files", `{"content":"hello"}`},
		{"PUT", "/sandboxes/sb/files?path=/a", `{"content":"first"} {"content":"second"}`},
		{"DELETE", "/sandboxes/sb/files", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			requireAPIError(t, r.request(tc.method, tc.path, tc.body), 400, "BAD_REQUEST")
		})
	}
}

func TestCapabilitiesFallbacks(t *testing.T) {
	w := testRoutes(metadataApp{}).request("GET", "/capabilities", "")
	require.Equal(t, 503, w.Code)
	require.JSONEq(t, `{"error":"runtime capabilities unavailable"}`, w.Body.String())
	require.Equal(t, "default", capabilityResponse(sandbox.Capabilities{}, "compatible").Isolation)
}

type failedDeadlineWriter struct{ *httptest.ResponseRecorder }

func (failedDeadlineWriter) SetReadDeadline(time.Time) error { return io.ErrClosedPipe }

func TestReadDeadlineFailureClosesUnreadRequest(t *testing.T) {
	reader := strings.NewReader(`{"image":"local"}`)
	body := &trackedRequestBody{reader: reader}
	req := httptest.NewRequest("POST", "/v1/sandboxes", body)
	w := httptest.NewRecorder()
	testRoutes(metadataApp{}).ServeHTTP(failedDeadlineWriter{w}, req)
	requireAPIError(t, w, 400, "BAD_REQUEST")
	require.Equal(t, "close", w.Header().Get("Connection"))
	require.True(t, body.closed)
	require.EqualValues(t, reader.Size(), reader.Len())
}
