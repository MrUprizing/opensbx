package docs

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestSwaggerMetadataIsRegistered(t *testing.T) {
	if SwaggerInfo == nil {
		t.Fatal("SwaggerInfo is nil")
	}
	if SwaggerInfo.Title != "Opensbx API" || SwaggerInfo.Version != "1.0" || SwaggerInfo.BasePath != "/v1" || SwaggerInfo.Host != "localhost:18089" {
		t.Fatalf("unexpected Swagger metadata: title=%q version=%q host=%q basePath=%q", SwaggerInfo.Title, SwaggerInfo.Version, SwaggerInfo.Host, SwaggerInfo.BasePath)
	}
}

func TestSandboxIdentitySchemas(t *testing.T) {
	var spec struct {
		Definitions map[string]struct {
			Required   []string
			Properties map[string]struct {
				Ref string `json:"$ref"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(SwaggerInfo.ReadDoc()), &spec))
	defs := spec.Definitions
	require.ElementsMatch(t, []string{"image"}, defs["models.CreateSandboxRequest"].Required)
	require.ElementsMatch(t, []string{"image", "name"}, defs["models.EnsureSandboxRequest"].Required)
	require.Equal(t, "#/definitions/models.CreatedSandbox", defs["models.CreateSandboxResponse"].Properties["sandbox"].Ref)
	require.Equal(t, "#/definitions/models.SandboxOptions", defs["models.RunRequest"].Properties["sandbox"].Ref)
	for _, field := range []string{"name", "tags"} {
		require.Contains(t, defs["models.CreateSandboxRequest"].Properties, field)
		require.Contains(t, defs["models.EnsureSandboxRequest"].Properties, field)
		require.NotContains(t, defs["models.SandboxOptions"].Properties, field)
	}
}
