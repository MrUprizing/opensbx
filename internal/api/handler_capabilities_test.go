package api

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"opensbx/internal/sandbox"

	"github.com/gin-gonic/gin"
)

type capabilitiesApp struct {
	sandbox.Application
}

func (capabilitiesApp) DoctorCapabilities() (sandbox.Capabilities, string) {
	return sandbox.Capabilities{
		Runtime: "docker", Version: "27.1", Isolation: "default", Snapshots: true,
		Platform: sandbox.Platform{OS: "linux", Architecture: "amd64"},
		Security: sandbox.SecurityCapabilities{ReadOnly: true},
		Pause:    true,
	}, "compatible"
}

func TestCapabilitiesHandlerReturnsProviderSnapshot(t *testing.T) {
	handler := New(capabilitiesApp{})
	router := gin.New()
	v1 := router.Group("/v1")
	v1.GET("/capabilities", handler.capabilities)

	response := httptest.NewRecorder()
	router.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/v1/capabilities", nil))
	if response.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", response.Code, response.Body.String())
	}
	for _, value := range []string{`"runtime":"docker"`, `"profile":"compatible"`, `"isolation":"default"`, `"availability"`, `"snapshots":true`} {
		if !strings.Contains(response.Body.String(), value) {
			t.Fatalf("response missing %s: %s", value, response.Body.String())
		}
	}
}
