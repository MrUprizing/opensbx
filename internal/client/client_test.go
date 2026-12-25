package client

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"

	"opensbx/internal/localauth"
	"opensbx/models"

	"github.com/stretchr/testify/require"
)

func TestNewLocalReportsDiscoveryAndDialFailures(t *testing.T) {
	const addr = DefaultAddr
	_, err := NewLocal(addr, "", "invalid\x00directory")
	require.ErrorContains(t, err, "check management endpoint")

	dir := t.TempDir()
	release, err := localauth.Bind(dir, netip.MustParseAddrPort(addr))
	require.NoError(t, err)
	defer release()
	_, err = NewLocal(addr, "", dir)
	require.ErrorContains(t, err, "read management key")

	_, err = localauth.EnsureKey(dir)
	require.NoError(t, err)
	c, err := NewLocal(addr, "", dir)
	require.NoError(t, err)
	defer c.Close()
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.http.Transport.(*http.Transport).DialContext(ctx, "tcp", addr)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Resolve(ctx, "sandbox")
	require.ErrorIs(t, err, context.Canceled)
}

func TestGeneratedCredentialOnlySentToLiveEndpoint(t *testing.T) {
	dir := t.TempDir()
	key, err := localauth.EnsureKey(dir)
	require.NoError(t, err)
	headers := make(chan string, 4)
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		headers <- r.Header.Get("Authorization")
		w.WriteHeader(http.StatusNoContent)
	})
	server := httptest.NewServer(handler)
	defer server.Close()
	other := httptest.NewServer(handler)
	defer other.Close()
	addr := server.Listener.Addr().String()
	release, err := localauth.Bind(dir, netip.MustParseAddrPort(addr))
	require.NoError(t, err)
	for _, tc := range []struct{ addr, override, want string }{
		{addr, "", "Bearer " + key},
		{addr, "explicit", "Bearer explicit"},
		{other.Listener.Addr().String(), "", ""},
	} {
		c, err := NewLocal(tc.addr, tc.override, dir)
		require.NoError(t, err)
		require.NoError(t, c.Request(t.Context(), "GET", "/v1/capabilities", nil, nil))
		c.Close()
		require.Equal(t, tc.want, <-headers)
	}
	c, err := NewLocal(addr, "", dir)
	require.NoError(t, err)
	defer c.Close()
	release()
	require.Error(t, c.Request(t.Context(), "GET", "/v1/capabilities", nil, nil))
	require.Empty(t, headers)
}

func localClient(t *testing.T, server *httptest.Server, token string) *Client {
	t.Helper()
	c, err := New(strings.TrimPrefix(server.URL, "http://"), token)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func servingClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	return localClient(t, server, "secret")
}

func TestRequestRejectsInvalidRequestsBeforeSending(t *testing.T) {
	c := servingClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("unexpected request: %s", r.RequestURI)
	})
	ctx := t.Context()
	var unsupported *json.UnsupportedTypeError
	require.ErrorAs(t, c.Request(ctx, "POST", "/v1/x", make(chan int), nil), &unsupported)
	require.ErrorContains(t, c.Request(ctx, "POST", "/v1/x", strings.Repeat("a", models.MaxRequestBytes), nil), "exceeds 1 MiB")
	require.ErrorContains(t, c.Request(ctx, "GET", "/v1/%", nil, nil), "invalid URL escape")
}

func TestNewAcceptsOnlyNumericLoopbackEndpoints(t *testing.T) {
	for _, addr := range []string{"", "127.0.0.1:18089", "[::1]:18089"} {
		c, err := New(addr, "")
		if err != nil {
			t.Errorf("New(%q): %v", addr, err)
			continue
		}
		c.Close()
	}
	for _, addr := range []string{"example.com:80", "0.0.0.0:80", "127.0.0.1:0", "127.0.0.1:65536", "127.0.0.1", "localhost:80"} {
		if c, err := New(addr, ""); err == nil {
			c.Close()
			t.Errorf("New(%q) accepted a non-loopback or invalid endpoint", addr)
		}
	}
}

func TestRequestSendsBearerJSONAndEscapedResourcePath(t *testing.T) {
	type response struct {
		OK bool `json:"ok"`
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPut || r.URL.RawPath == "" || !strings.Contains(r.RequestURI, "a%2Fb%20c") {
			t.Errorf("request method/escaped path = %s %s (raw=%q)", r.Method, r.URL.Path, r.RequestURI)
		}
		if got := r.Header.Get("Authorization"); got != "Bearer secret" {
			t.Errorf("Authorization = %q", got)
		}
		if got := r.Header.Get("Content-Type"); got != "application/json" {
			t.Errorf("Content-Type = %q", got)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil || body["content"] != "" {
			t.Errorf("decoded request body=%v err=%v", body, err)
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, `{"ok":true}`)
	}))
	defer server.Close()
	c := localClient(t, server, "secret")
	var got response
	if err := c.Request(context.Background(), http.MethodPut, Path("sandboxes", "a/b c", "files"), map[string]string{"content": ""}, &got); err != nil {
		t.Fatal(err)
	}
	if !got.OK {
		t.Fatalf("response = %+v", got)
	}
}

func TestRequestRejectsRedirectWithoutForwardingBearerToken(t *testing.T) {
	var targetCalls int
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		targetCalls++
		if r.Header.Get("Authorization") != "" {
			t.Errorf("redirect target received Authorization header")
		}
	}))
	defer target.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL+"/capture", http.StatusTemporaryRedirect)
	}))
	defer source.Close()
	c := localClient(t, source, "secret")
	if err := c.Request(context.Background(), http.MethodGet, "/v1/sandboxes", nil, nil); err == nil || !strings.Contains(err.Error(), "HTTP 307") {
		t.Fatalf("redirect result = %v, want HTTP 307 error", err)
	}
	if targetCalls != 0 {
		t.Fatalf("redirect target received %d requests", targetCalls)
	}
}

func TestClientIgnoresConfiguredHTTPProxyForLoopbackEndpoint(t *testing.T) {
	proxyCalls := 0
	proxy := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) { proxyCalls++ }))
	defer proxy.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{}`)
	}))
	defer server.Close()
	c := localClient(t, server, "")
	if err := c.Request(context.Background(), http.MethodGet, "/v1/health", nil, &map[string]any{}); err != nil {
		t.Fatal(err)
	}
	if proxyCalls != 0 {
		t.Fatalf("configured proxy received %d loopback requests", proxyCalls)
	}
}

func TestMutationFailureIsNotRetried(t *testing.T) {
	calls := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = io.WriteString(w, `{"message":"failed"}`)
	}))
	defer server.Close()
	c := localClient(t, server, "")
	err := c.Request(context.Background(), http.MethodPost, "/v1/sandboxes", map[string]string{"image": "node"}, nil)
	if err == nil || calls != 1 {
		t.Fatalf("mutation error=%v request count=%d, want one failed attempt", err, calls)
	}
}

func TestOrdinaryMutationCanReceiveSuccessfulHeadersAfterTenSeconds(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(10*time.Second + 250*time.Millisecond)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"action":"created","sandbox":{"id":"sbx-1"}}`)
	}))
	defer server.Close()
	c := localClient(t, server, "")
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	result, err := c.CreateSandbox(ctx, models.CreateSandboxRequest{SandboxOptions: models.SandboxOptions{Image: "node:22"}})
	if err != nil {
		t.Fatalf("successful mutation response after 10 seconds was rejected: %v", err)
	}
	if result.ID != "sbx-1" {
		t.Fatalf("mutation result = %#v", result)
	}
}

func TestMutationTransportFailureAfterRequestReceiptReportsUncertainOutcome(t *testing.T) {
	received := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(received)
		hijacker, ok := w.(http.Hijacker)
		if !ok {
			t.Error("test server does not support connection hijacking")
			return
		}
		connection, _, err := hijacker.Hijack()
		if err != nil {
			t.Errorf("hijack mutation response: %v", err)
			return
		}
		_ = connection.Close()
	}))
	defer server.Close()
	c := localClient(t, server, "")
	err := c.Request(context.Background(), http.MethodPost, "/v1/sandboxes", map[string]string{"image": "node:22"}, nil)
	select {
	case <-received:
	default:
		t.Fatal("server did not receive mutation before transport failure")
	}
	if err == nil || !strings.Contains(strings.ToLower(err.Error()), "outcome") || !strings.Contains(strings.ToLower(err.Error()), "inspect") {
		t.Fatalf("post-receipt mutation error = %v; want uncertain outcome and inspect-before-retry guidance", err)
	}
	if strings.Contains(err.Error(), "start the server explicitly") {
		t.Fatalf("received mutation was misclassified as an unavailable server: %v", err)
	}
}

func TestRequestRejectsNonJSONAndTrailingValues(t *testing.T) {
	for _, tc := range []struct{ name, contentType, body string }{
		{"wrong media type", "text/plain", `{"ok":true}`},
		{"trailing value", "application/json", `{"ok":true} {"ok":false}`},
		{"malformed", "application/json", `{"ok":`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				_, _ = io.WriteString(w, tc.body)
			}))
			defer server.Close()
			c := localClient(t, server, "")
			var result map[string]any
			if err := c.Request(context.Background(), http.MethodGet, "/v1/x", nil, &result); err == nil {
				t.Fatalf("accepted response %q (%s)", tc.body, tc.contentType)
			}
		})
	}
}

func TestResolveRequiresExactOrUniquePrefix(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/sandboxes/resolve" || len(r.URL.Query()) != 1 {
			t.Errorf("unexpected request: %s %s", r.Method, r.RequestURI)
		}
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("target") {
		case "alpha", "sbx-abcd", "sbx-abc", "unrelated&target=alpha":
			_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-abcd","name":"alpha"}]}`)
		case "sbx-ab":
			_, _ = io.WriteString(w, `{"sandboxes":[{"id":"sbx-abcd","name":"alpha"},{"id":"sbx-abef","name":"beta"}]}`)
		case "missing":
			_, _ = io.WriteString(w, `{"sandboxes":[]}`)
		default:
			t.Errorf("unexpected lookup: %s", r.RequestURI)
		}
	}))
	defer server.Close()
	c := localClient(t, server, "")
	const full = "sbx-0123456789abcdef0123456789abcdef"
	for target, want := range map[string]string{"alpha": "sbx-abcd", "sbx-abcd": "sbx-abcd", "sbx-abc": "sbx-abcd", "sbx-ab": "", full: full} {
		got, err := c.Resolve(context.Background(), target)
		if target == "sbx-ab" {
			if err == nil || !strings.Contains(err.Error(), "ambiguous") {
				t.Errorf("Resolve(%q) = %q, %v; want ambiguity", target, got, err)
			}
		} else if err != nil || got != want {
			t.Errorf("Resolve(%q) = %q, %v; want %q", target, got, err, want)
		}
	}
	if _, err := c.Resolve(context.Background(), "missing"); err == nil || !strings.Contains(err.Error(), "not found") {
		t.Fatalf("missing target error = %v", err)
	}
	_, err := c.Resolve(t.Context(), "unrelated&target=alpha")
	require.ErrorContains(t, err, "invalid sandbox identity")
}

func TestWaitRequiresMatchingConfirmedTerminalState(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		wantErr    string
	}{
		{"valid terminal", `{"command":{"id":"cmd-1","sandbox_id":"sb-1","exit_code":7}}`, ""},
		{"invalid exit", `{"command":{"id":"cmd-1","sandbox_id":"sb-1","exit_code":-1}}`, "unsupported exit code"},
		{"eof without terminal", `{"command":{"id":"cmd-1","sandbox_id":"sb-1"}}`, "without a confirmed exit code"},
		{"wrong command", `{"command":{"id":"other","sandbox_id":"sb-1","exit_code":0}}`, "mismatched command"},
		{"wrong sandbox", `{"command":{"id":"cmd-1","sandbox_id":"other","exit_code":0}}`, "mismatched command"},
		{"interrupted record", `{"command":`, "invalid or interrupted wait stream"},
		{"progress then exit", `{"command":{"id":"cmd-1","sandbox_id":"sb-1"}}

{"command":{"id":"cmd-1","sandbox_id":"sb-1","exit_code":7}}`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = fmt.Fprintln(w, tc.body)
			}))
			defer server.Close()
			c := localClient(t, server, "")
			got, err := c.Wait(context.Background(), "sb-1", "cmd-1")
			if tc.wantErr == "" {
				if err != nil || got.ExitCode == nil || *got.ExitCode != 7 {
					t.Fatalf("Wait = %+v, %v", got, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
				t.Fatalf("Wait error = %v, want %q", err, tc.wantErr)
			}
		})
	}
}

type failedWriter struct{ err error }

func (w failedWriter) Write([]byte) (int, error) { return 0, w.err }

func TestLogsPreservesOutputFailure(t *testing.T) {
	c := servingClient(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		_, _ = io.WriteString(w, `{"type":"stderr","data":"failure"}`)
	})
	err := c.Logs(t.Context(), "sb-1", "cmd-1", io.Discard, failedWriter{io.ErrClosedPipe})
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

func TestLogsDemultiplexesExactTextAndRejectsInvalidRecords(t *testing.T) {
	for _, tc := range []struct {
		name, record string
		wantErr      bool
	}{
		{"valid raw terminal text", `{"type":"stdout","data":"\u001b[31mraw\u001b[0m\u001b]52;c;payload\u0007\n"}` + "\n" + `{"type":"stderr","data":"終"}`, false},
		{"missing data", `{"type":"stdout"}`, true},
		{"unknown stream", `{"type":"other","data":"x"}`, true},
		{"source error record", `{"type":"error","data":"logs were truncated"}`, true},
		{"malformed", `{`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/x-ndjson")
				_, _ = io.WriteString(w, tc.record)
			}))
			defer server.Close()
			c := localClient(t, server, "")
			var stdout, stderr strings.Builder
			err := c.Logs(context.Background(), "sb-1", "cmd-1", &stdout, &stderr)
			if (err != nil) != tc.wantErr {
				t.Fatalf("Logs error = %v, wantErr=%t", err, tc.wantErr)
			}
			if !tc.wantErr && (stdout.String() != "\x1b[31mraw\x1b[0m\x1b]52;c;payload\x07\n" || stderr.String() != "終") {
				t.Fatalf("stdout=%q stderr=%q", stdout.String(), stderr.String())
			}
		})
	}
}

func TestLogsReturnsWhenObservationContextIsCanceled(t *testing.T) {
	started, canceled := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/x-ndjson")
		w.WriteHeader(http.StatusOK)
		w.(http.Flusher).Flush()
		close(started)
		<-r.Context().Done()
		close(canceled)
	}))
	defer server.Close()
	c := localClient(t, server, "")
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- c.Logs(ctx, "sb-1", "cmd-1", io.Discard, io.Discard) }()
	select {
	case <-started:
	case <-time.After(time.Second):
		t.Fatal("log request did not start")
	}
	cancel()
	select {
	case err := <-done:
		if err == nil {
			t.Fatal("canceled log stream returned nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Logs did not return after cancellation")
	}
	select {
	case <-canceled:
	case <-time.After(time.Second):
		t.Fatal("server did not observe stream cancellation")
	}
}

func TestRequestRedactsTokenFromAPIError(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = io.WriteString(w, `{"message":"invalid secret"}`)
	}))
	defer server.Close()
	c := localClient(t, server, "secret")
	err := c.Request(context.Background(), http.MethodGet, "/v1/health", nil, nil)
	if err == nil || strings.Contains(err.Error(), "secret") || !strings.Contains(err.Error(), "[redacted]") {
		t.Fatalf("API error exposed token: %v", err)
	}
}

func TestRequestReturnsCancellationInsteadOfTransportNoise(t *testing.T) {
	started := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		close(started)
		<-r.Context().Done()
	}))
	defer server.Close()
	c := localClient(t, server, "")
	ctx, cancel := context.WithCancel(context.Background())
	go func() { <-started; cancel() }()
	err := c.Request(ctx, http.MethodGet, "/v1/health", nil, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("Request error = %v, want context cancellation", err)
	}
}

func TestAPIErrorTextCannotEmitTerminalControlSequences(t *testing.T) {
	const hostile = "failure \x1b[31mred\x1b[0m \x1b]52;c;clipboard-payload\x07"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusInternalServerError)
		_ = json.NewEncoder(w).Encode(map[string]string{"message": hostile})
	}))
	defer server.Close()
	c := localClient(t, server, "")
	err := c.Request(context.Background(), http.MethodGet, "/v1/sandboxes", nil, nil)
	if err == nil {
		t.Fatal("expected API error")
	}
	if strings.ContainsAny(err.Error(), "\x1b\x07") {
		t.Fatalf("API diagnostic contains terminal control characters: %q", err.Error())
	}
}

func TestWaitRejectsWrongContentType(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"command":{}}`)
	}))
	defer server.Close()
	c := localClient(t, server, "")
	if _, err := c.Wait(context.Background(), "sb-1", "cmd-1"); err == nil || !strings.Contains(err.Error(), "NDJSON") {
		t.Fatalf("Wait error = %v, want stream content type error", err)
	}
}
