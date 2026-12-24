package api_test

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"opensbx/internal/api"
	"opensbx/models"
)

func sendRawJSON(r http.Handler, method, path, body string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestMutationsRequireOneCompleteDocument(t *testing.T) {
	for path, body := range map[string]string{
		"/v1/sandboxes/sb/cmd":              `{"command":"true"}`,
		"/v1/sandboxes/sb/cmd/id/kill":      `{"signal":15}`,
		"/v1/sandboxes/sb/renew-expiration": `{"timeout":40}`,
		"/v1/images/pull":                   `{"image":"alpine"}`,
	} {
		t.Run(path, func(t *testing.T) {
			calls := 0
			r := newRouter(&stub{
				execCommand: func(string, models.ExecCommandRequest) (models.CommandDetail, error) {
					calls++
					return models.CommandDetail{}, nil
				},
				killCommand: func(string, string, int) (models.CommandDetail, error) {
					calls++
					return models.CommandDetail{}, nil
				},
				renewExpiration: func(string, int) error { calls++; return nil },
				pullImage:       func(string) error { calls++; return nil },
			})
			for _, invalid := range []string{"", "null", "{}", body[:len(body)-1], body + "{}", body + " null", body + "\n42", body + "oops", body + " ["} {
				w := sendRawJSON(r, "POST", path, invalid)
				require.Zero(t, calls, "dispatched %q", invalid)
				require.Equal(t, 400, w.Code)
				require.Contains(t, w.Body.String(), "BAD_REQUEST")
			}
			w := sendRawJSON(r, "POST", path, body+" \t\r\n")
			require.Equal(t, 200, w.Code)
			require.Equal(t, 1, calls)
		})
	}
}

func TestFilePathsRejectInvalidUTF8BeforeDispatch(t *testing.T) {
	var paths []string
	record := func(_, p string) error { paths = append(paths, p); return nil }
	read := func(id, p string) (string, error) { return "", record(id, p) }
	r := newRouter(&stub{
		readFile: read, listDir: read, deleteFile: record,
		writeFile: func(id, p, _ string) error { return record(id, p) },
	})
	for _, tc := range []struct{ method, suffix string }{{"GET", ""}, {"GET", "/list"}, {"PUT", ""}, {"DELETE", ""}} {
		base := "/v1/sandboxes/sb/files" + tc.suffix + "?path=/tmp/name"
		for _, suffix := range []string{"%FF", "%ED%A0%80", "%E2%82", "%C0%AF"} {
			w := sendRawJSON(r, tc.method, base+suffix, `{"content":"changed"}`)
			require.Empty(t, paths)
			require.Equal(t, 400, w.Code)
			require.Contains(t, w.Body.String(), "BAD_REQUEST")
		}
		w := sendRawJSON(r, tc.method, base+"%EF%BF%BD", `{"content":"control"}`)
		require.Less(t, w.Code, 300)
		require.Equal(t, []string{"/tmp/name�"}, paths)
		paths = nil
	}
}

func TestManagementJSONPreservesUnicodeOrRejectsBeforeDispatch(t *testing.T) {
	var writes []string
	r := newRouter(&stub{writeFile: func(_, _, text string) error {
		writes = append(writes, text)
		return nil
	}})
	mcp := gin.New()
	mcp.POST("/v1/mcp", api.MCPMetadataLogger(), func(c *gin.Context) {
		writes = append(writes, "dispatched to SDK")
		c.Status(200)
	})
	const path = "/v1/sandboxes/sb/files?path=/tmp/control"
	for _, input := range []string{"\xff", "\xf0\x90", `\ud800`, `\uDC00`, `\udfff\ud800`, `\ud800\ud800`, `\ud800\u0041`, `\ud800\\udc00`, `\ud800x\udc00`} {
		body := `{"content":"prefix` + input + `end"}`
		w := sendRawJSON(r, "PUT", path, body)
		require.Empty(t, writes, "input %q", input)
		require.Equal(t, 400, w.Code)
		require.Contains(t, w.Body.String(), "BAD_REQUEST")
		w = sendRawJSON(mcp, "POST", "/v1/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"file_write","arguments":`+body+`}}`)
		require.Empty(t, writes, "input %q", input)
		require.Equal(t, 400, w.Code)
	}
	for input, want := range map[string]string{
		`�`: "�", `\uFFFD`: "�", `\uD83d\uDE00`: "😀", `\\ud800`: `\ud800`, `\\\ud800\udc00`: "\\\U00010000",
		`\uD7FF\uE000`: "\ud7ff\ue000", `\uDBFF\uDFFF`: "\U0010ffff", `\u2028\u2029`: "\u2028\u2029", "": "",
	} {
		w := sendRawJSON(r, "PUT", path, `{"content":"`+input+`"}`)
		require.Equal(t, 200, w.Code, "input %q", input)
		require.Equal(t, []string{want}, writes)
		writes = nil
	}
}
