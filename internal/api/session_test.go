package api

import (
	"archive/tar"
	"bytes"
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"opensbx/internal/client"
	"opensbx/internal/sandbox"
	"opensbx/internal/transfer"
	"opensbx/models"
)

type directApp struct {
	sandbox.Application
	execute func(context.Context, sandbox.Session) (int, error)
}

func (a directApp) Session(ctx context.Context, _ sandbox.SandboxID, _ sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	return a.execute(ctx, s)
}

func (a directApp) Run(ctx context.Context, _ sandbox.CreateOptions, _ sandbox.ProcessRequest, s sandbox.Session) (int, error) {
	if s.Ready != nil {
		if err := s.Ready(); err != nil {
			return 0, err
		}
	}
	return a.execute(ctx, s)
}

func directServer(t *testing.T, app directApp) (*Handler, *client.Client, string) {
	t.Helper()
	h := New(app)
	r := gin.New()
	h.RegisterRoutes(r.Group("/v1", APIKeyAuth("test-token")))
	server := httptest.NewServer(r)
	t.Cleanup(server.Close)
	addr := strings.TrimPrefix(server.URL, "http://")
	c, err := client.New(addr, "test-token")
	require.NoError(t, err)
	t.Cleanup(c.Close)
	return h, c, addr
}

func TestTerminalBinaryResizeAndExit(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	data := bytes.Repeat([]byte{0xff, 0, 0x1b}, 30000)
	_, c, addr := directServer(t, directApp{execute: func(ctx context.Context, s sandbox.Session) (int, error) {
		if s.Window.Width != 80 || s.Window.Height != 24 {
			return 0, errors.New("wrong initial window")
		}
		if _, err := io.Copy(s.Out, s.Input); err != nil {
			return 0, err
		}
		select {
		case w := <-s.Resize:
			if w.Width != 110 || w.Height != 30 {
				return 0, errors.New("wrong resize")
			}
		case <-ctx.Done():
			return 0, ctx.Err()
		}
		return 9, nil
	}})
	_, res, err := websocket.Dial(ctx, "ws://"+addr+"/v1/runs/terminal", nil)
	require.Error(t, err)
	require.Equal(t, 401, res.StatusCode)
	_, res, err = websocket.Dial(ctx, "ws://"+addr+"/v1/runs/terminal", &websocket.DialOptions{
		HTTPHeader: http.Header{"Authorization": {"Bearer test-token"}, "Origin": {"https://foreign.invalid"}},
	})
	require.Error(t, err)
	require.Equal(t, http.StatusForbidden, res.StatusCode)
	req := models.TerminalRequest{Interactive: true, Exec: models.ExecCommandRequest{Command: "cat"}, TerminalControl: models.TerminalControl{Type: "start", Width: 80, Height: 24}}
	var out bytes.Buffer
	code, err := c.Terminal(ctx, "sbx-1", req, bytes.NewReader(data), &out, io.Discard, func() (uint16, uint16) { return 110, 30 })
	require.NoError(t, err)
	require.Equal(t, 9, code)
	require.True(t, bytes.Equal(data, out.Bytes()))
}

func TestShutdownDrainsSilentUpgradedRun(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	started, stopped := make(chan struct{}), make(chan struct{})
	h, c, _ := directServer(t, directApp{execute: func(ctx context.Context, _ sandbox.Session) (int, error) {
		close(started)
		<-ctx.Done()
		close(stopped)
		return 0, ctx.Err()
	}})
	result := make(chan error, 1)
	go func() {
		req := models.TerminalRequest{Sandbox: &models.SandboxOptions{Image: "local"}, Exec: models.ExecCommandRequest{Command: "sleep"}, TerminalControl: models.TerminalControl{Type: "start"}}
		_, err := c.Terminal(ctx, "", req, nil, io.Discard, io.Discard, nil)
		result <- err
	}()
	select {
	case <-started:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	h.ShutdownTerminals(ctx)
	require.NoError(t, ctx.Err())
	select {
	case <-stopped:
	default:
		t.Fatal("shutdown returned with an active session")
	}
	require.Error(t, <-result)
}

func TestTerminalEarlyExitUnblocksStdin(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, c, _ := directServer(t, directApp{execute: func(context.Context, sandbox.Session) (int, error) { return 13, nil }})
	r, w := io.Pipe()
	defer w.Close()
	req := models.TerminalRequest{Interactive: true, Exec: models.ExecCommandRequest{Command: "false"}, TerminalControl: models.TerminalControl{Type: "start"}}
	result := make(chan int, 1)
	go func() {
		code, _ := c.Terminal(ctx, "id", req, r, io.Discard, io.Discard, nil)
		result <- code
	}()
	select {
	case code := <-result:
		require.Equal(t, 13, code)
	case <-ctx.Done():
		t.Fatal("client still waiting for stdin after exit")
	}
}

func TestRunErrorAfterBinaryOutputIsNotAnExit(t *testing.T) {
	_, c, _ := directServer(t, directApp{execute: func(_ context.Context, s sandbox.Session) (int, error) {
		_, _ = s.Err.Write([]byte{0xff, 0})
		return 0, errors.New("cleanup pending")
	}})
	var out bytes.Buffer
	_, err := c.Run(t.Context(), models.RunRequest{Sandbox: models.SandboxOptions{Image: "local"}, Exec: models.ExecCommandRequest{Command: "demo"}}, io.Discard, &out)
	require.ErrorContains(t, err, "cleanup pending")
	require.Equal(t, []byte{0xff, 0}, out.Bytes())
}

func TestTransferRequiresCompleteArchiveAndSharedCapacity(t *testing.T) {
	_, c, _ := directServer(t, directApp{execute: func(_ context.Context, s sandbox.Session) (int, error) {
		if s.Input != nil {
			return 1, errors.New("unexpected upload")
		}
		_, _ = s.Out.Write([]byte("partial"))
		return 1, nil
	}})
	require.ErrorContains(t, c.DownloadTransfer(t.Context(), "id", "/tmp/data", io.Discard), "did not complete")
	err := c.UploadTransfer(t.Context(), "id", "/tmp/data", "application/x-tar", false, strings.NewReader("bad archive"))
	require.ErrorContains(t, err, "HTTP 400")
	const reserved = transfer.MaxTransferBytes - 512
	require.True(t, stageBytes.TryAcquire(reserved))
	defer stageBytes.Release(reserved)
	err = c.UploadTransfer(t.Context(), "id", "/tmp/data", "application/octet-stream", false, strings.NewReader(strings.Repeat("x", 513)))
	require.ErrorContains(t, err, "HTTP 503")

	// Allow the header through but exhaust capacity during file content.
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	require.NoError(t, tw.WriteHeader(&tar.Header{Name: "file", Size: 1}))
	_, err = tw.Write([]byte("x"))
	require.NoError(t, err)
	require.NoError(t, tw.Close())
	err = c.UploadTransfer(t.Context(), "id", "/tmp/data", "application/x-tar", false, &archive)
	require.ErrorContains(t, err, "HTTP 503")
}

func TestTransfersRequireAuthenticationBeforeReadingBody(t *testing.T) {
	_, _, addr := directServer(t, directApp{})
	for method, path := range map[string]string{"PUT": "x/files/transfer?path=/tmp/a", "POST": "workspace"} {
		req, err := http.NewRequestWithContext(t.Context(), method, "http://"+addr+"/v1/sandboxes/"+path, nil)
		require.NoError(t, err)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		res.Body.Close()
		require.Equal(t, 401, res.StatusCode)
	}
}

func TestMCPTransferLimitAppliesToStreamingCopies(t *testing.T) {
	var output limitedBuffer
	src := io.LimitReader(bytes.NewReader(make([]byte, maxMCPTransferBytes+1)), maxMCPTransferBytes+1)
	_, err := io.Copy(&output, src)
	require.ErrorContains(t, err, "MCP transfer exceeds")
	require.LessOrEqual(t, output.buf.Len(), maxMCPTransferBytes)
}
