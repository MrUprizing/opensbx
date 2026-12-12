package docker

import (
	"context"
	"net/http"
	"runtime"
	"strings"
	"testing"
)

func TestValidateEndpointAcceptsOnlyLocalDockerTransports(t *testing.T) {
	for _, tc := range []struct {
		endpoint string
		valid    bool
	}{
		{"unix:///var/run/docker.sock", true}, {"tcp://127.0.0.1:2375", true}, {"http://[::1]:2375", true},
		{"tcp://0.0.0.0:2375", false}, {"tcp://192.0.2.1:2375", false}, {"tcp://user@localhost:2375", false},
		{"https://localhost:2375/path", false}, {"npipe:////./pipe/docker_engine", true}, {"tcp://[not-an-ip", false},
	} {
		t.Run(tc.endpoint, func(t *testing.T) {
			wantValid := tc.valid
			if runtime.GOOS == "windows" && strings.HasPrefix(tc.endpoint, "unix://") {
				wantValid = false
			}
			err := ValidateEndpoint(tc.endpoint)
			if (err == nil) != wantValid {
				t.Fatalf("ValidateEndpoint(%q) err=%v want valid=%v", tc.endpoint, err, wantValid)
			}
		})
	}
}

func TestDockerCapabilitiesNormalizeDaemonPlatformAndVersion(t *testing.T) {
	dc, _ := newDockerFixture(t)
	caps, err := dc.Capabilities(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if caps.Runtime != "docker" || caps.Version != "27.1.2/docker-archive-v2" || caps.Platform.OS != "linux" || caps.Platform.Architecture != "arm64" || !caps.Pause || !caps.FractionalCPU {
		t.Fatalf("Docker capabilities=%+v", caps)
	}
}

func TestDockerCapabilitiesPropagatesDaemonInfoFailures(t *testing.T) {
	client, fixture := newDockerFixture(t)
	fixture.fail["GET /info"] = http.StatusInternalServerError
	caps, err := client.Capabilities(context.Background())
	if err == nil || caps.Runtime != "" || caps.Platform.OS != "" {
		t.Fatalf("failed Docker info probe returned usable capabilities=%+v err=%v", caps, err)
	}
}
