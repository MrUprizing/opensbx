package firecracker

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"opensbx/internal/firecracker/fcnet"
	"opensbx/internal/firecracker/host"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestControlSocketNeverReplaysOrRedirectsMutation(t *testing.T) {
	path := t.TempDir() + "/api.sock"
	listener, err := net.Listen("unix", path)
	require.NoError(t, err)
	var requests atomic.Int32
	server := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.URL.Path {
		case "/vm":
			http.Redirect(w, r, "/unexpected", http.StatusTemporaryRedirect)
		case "/lost":
			conn, _, err := w.(http.Hijacker).Hijack()
			if err == nil {
				_ = conn.Close()
			}
		case "/":
			_, _ = io.WriteString(w, `{"state":"Paused"}`)
		default:
			t.Error("unexpected request", r.URL.Path)
		}
	})}
	go server.Serve(listener)
	defer server.Close()
	ctx := t.Context()
	require.ErrorContains(t, api(ctx, path, "PATCH", "/vm", `{"state":"Paused"}`, nil), "307")
	require.Error(t, api(ctx, path, "PATCH", "/lost", `{}`, nil))
	var info struct{ State string }
	require.NoError(t, api(ctx, path, "GET", "/", "", &info))
	require.Equal(t, "Paused", info.State)
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	require.ErrorIs(t, api(canceled, path, "GET", "/", "", nil), context.Canceled)
	require.EqualValues(t, 3, requests.Load())
	require.Error(t, api(ctx, path, "bad method", "/", "", nil))
}

func TestOpenClientChecksHostBeforeCreatingState(t *testing.T) {
	c, _ := testClient(t)
	ctx := t.Context()
	data := filepath.Join(c.dir, "data")
	v := nativeVMM()
	require.Equal(t, host.Jail("id"), v.jail("id"))
	v.probeHost = func(ctx context.Context) (string, error) { return "version", ctx.Err() }
	failure := errors.New("host unavailable")
	var checks int
	v.run = func(_ context.Context, action string, r host.Request, disk *os.File) (fcnet.Config, error) {
		checks++
		require.Equal(t, "check", action)
		require.Equal(t, host.Request{}, r)
		require.Nil(t, disk)
		if checks == 1 {
			return fcnet.Config{}, failure
		}
		return fcnet.Config{}, nil
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	_, err := openClient(canceled, c.repo, data, v)
	require.ErrorIs(t, err, context.Canceled)
	require.Zero(t, checks)
	_, err = openClient(ctx, c.repo, data, v)
	require.ErrorIs(t, err, failure)
	require.NoDirExists(t, data)
	_, err = openClient(ctx, c.repo, filepath.Join(c.dir, "test.db"), v)
	require.Error(t, err)
	client, err := openClient(ctx, c.repo, data, v)
	require.NoError(t, err)
	require.DirExists(t, filepath.Join(data, "runtimes", kind, "instances"))
	require.NoError(t, client.Ping(ctx))
	require.ErrorIs(t, client.Ping(canceled), context.Canceled)
	_, err = client.Materialize(ctx, sandbox.Image{})
	require.ErrorContains(t, err, "missing pinned OCI source")
	t.Run("lost working directory", func(t *testing.T) {
		dir := t.TempDir()
		t.Chdir(dir)
		require.NoError(t, os.Remove(dir))
		client, err := openClient(t.Context(), c.repo, "data", v)
		require.ErrorIs(t, err, os.ErrNotExist)
		require.Nil(t, client)
	})
}

func serveAPI(t *testing.T, jail string, h http.HandlerFunc) {
	t.Helper()
	ln, err := net.Listen("unix", jail+"/api.sock")
	require.NoError(t, err)
	server := &http.Server{Handler: h}
	go server.Serve(ln)
	t.Cleanup(func() { _ = server.Close() })
}

func TestVMMPrepareAndAttachVerifiedDisk(t *testing.T) {
	ctx := t.Context()
	jail := t.TempDir()
	disk, err := os.CreateTemp(jail, "disk")
	require.NoError(t, err)
	defer disk.Close()
	m := &instance{Request: host.Request{ID: randomID(), Token: randomID(), Network: true, CPUs: 1, Memory: 256}}
	network := fcnet.Config{Address: "10.0.2.100", Gateway: "10.0.2.2", DNS: "10.0.2.3", Ports: map[string]string{"80/tcp": "49152"}}
	var actions []string
	var phase atomic.Int32
	failure := errors.New("disk unavailable")
	v := vmm{
		jailPath: func(id string) string { require.Equal(t, m.Request.ID, id); return jail },
		run: func(ctx context.Context, action string, r host.Request, f *os.File) (fcnet.Config, error) {
			_, ok := ctx.Deadline()
			require.True(t, ok)
			require.Equal(t, m.Request, r)
			require.Same(t, disk, f)
			actions = append(actions, action)
			if action == "launch" {
				return fcnet.Config{}, failure
			}
			return network, nil
		},
		grantDisk: func(_ context.Context, r host.Request, f *os.File) error {
			require.Equal(t, m.Request, r)
			require.Same(t, disk, f)
			if !phase.CompareAndSwap(0, 1) {
				return failure
			}
			return nil
		},
	}
	require.ErrorIs(t, v.start(ctx, m, disk, false), failure)
	require.NoError(t, v.start(ctx, m, disk, true))
	require.Equal(t, []string{"launch", "prepare"}, actions)
	require.Equal(t, network.Ports, m.Ports)
	expected := gp.Config{Address: network.Address, Gateway: network.Gateway, DNS: network.DNS}
	serveAPI(t, jail, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "PATCH", r.Method)
		assert.Equal(t, "/drives/rootfs", r.URL.Path)
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		assert.JSONEq(t, `{"drive_id":"rootfs","path_on_host":"/disk"}`, string(body))
		assert.True(t, phase.CompareAndSwap(1, 2))
		w.WriteHeader(http.StatusNoContent)
	})
	serveGuest(t, jail, exchange{"configure", func(conn net.Conn, f gp.Frame) error {
		assert.True(t, phase.CompareAndSwap(2, 3))
		assert.Equal(t, &expected, f.Config)
		return gp.Write(conn, gp.Frame{Kind: "ok"})
	}}, reply("configure", gp.Failure(sandbox.ErrUnsupported)))
	require.NoError(t, v.configure(ctx, m, disk))
	require.ErrorIs(t, v.configure(ctx, m, disk), failure)
	require.ErrorIs(t, v.configure(ctx, m, nil), sandbox.ErrUnsupported)
	require.EqualValues(t, 3, phase.Load())
}

func TestVMMStopWaitHonorsExpiredGraceBeforeProbing(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	v := vmm{jailPath: func(string) string {
		t.Fatal("queried the VMM after the grace period ended")
		return ""
	}}
	v.waitForStop(ctx, randomID(), randomID())
}

func TestVMMShutdownRetriesOnlyTheStalledStateRead(t *testing.T) {
	id, token := randomID(), randomID()
	dir := t.TempDir()
	jail := filepath.Join(dir, "root")
	require.NoError(t, os.Mkdir(jail, 0700))
	require.NoError(t, os.WriteFile(dir+"/owner", []byte(host.Marker(os.Geteuid(), id, token)), 0600))
	var requests atomic.Int32
	serveAPI(t, jail, func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "GET", r.Method)
		switch requests.Add(1) {
		case 1:
			fmt.Fprintf(w, `{"id":%q,"state":"Running"}`, id)
		case 2:
			// The exiting VMM accepts the first read but never responds.
			<-r.Context().Done()
		case 3:
			assert.NoError(t, os.Remove(jail+"/api.sock"))
			fmt.Fprintf(w, `{"id":%q,"state":"Running"}`, id)
		default:
			t.Errorf("unexpected request %d", requests.Load())
		}
	})
	serveGuest(t, jail, exchange{"shutdown", func(net.Conn, gp.Frame) error {
		// The vsock stream closes before the guest can acknowledge shutdown.
		return nil
	}})
	v := vmm{
		jailPath: func(string) string { return jail },
		run: func(ctx context.Context, action string, r host.Request, _ *os.File) (fcnet.Config, error) {
			require.NoError(t, ctx.Err())
			require.Equal(t, "remove", action)
			require.EqualValues(t, 3, requests.Load())
			return fcnet.Config{}, nil
		},
	}
	require.NoError(t, v.remove(t.Context(), id, token))
}

func TestVMMStateAndGracefulCleanup(t *testing.T) {
	ctx := t.Context()
	id, token := randomID(), randomID()
	dir := filepath.Join(t.TempDir(), "vm")
	jail := filepath.Join(dir, "root")
	var requests atomic.Int32
	var stopped atomic.Bool
	failure := errors.New("cleanup failed")
	v := vmm{
		jailPath: func(got string) string { require.Equal(t, id, got); return jail },
		run: func(_ context.Context, action string, r host.Request, f *os.File) (fcnet.Config, error) {
			require.Equal(t, "remove", action)
			require.Equal(t, host.Request{ID: id, Token: token}, r)
			require.Nil(t, f)
			require.True(t, stopped.Load())
			return fcnet.Config{}, failure
		},
	}
	state, err := v.state(ctx, id, token)
	require.NoError(t, err)
	require.Equal(t, "stopped", state)
	require.NoError(t, os.MkdirAll(jail, 0700))
	_, err = v.state(ctx, id, token)
	require.ErrorContains(t, err, "ownership")
	require.NoError(t, os.WriteFile(dir+"/owner", []byte(host.Marker(os.Geteuid(), id, token)), 0600))
	state, err = v.state(ctx, id, token)
	require.NoError(t, err)
	require.Equal(t, "stopped", state)
	serveAPI(t, jail, func(w http.ResponseWriter, r *http.Request) {
		n := requests.Add(1)
		if n == 5 {
			assert.Equal(t, "PATCH", r.Method)
			assert.Equal(t, "/vm", r.URL.Path)
			body, err := io.ReadAll(r.Body)
			assert.NoError(t, err)
			assert.JSONEq(t, `{"state":"Resumed"}`, string(body))
			w.WriteHeader(http.StatusNoContent)
			return
		}
		assert.Equal(t, "GET", r.Method)
		assert.Equal(t, "/", r.URL.Path)
		switch n {
		case 1:
			w.WriteHeader(http.StatusServiceUnavailable)
		case 2:
			fmt.Fprint(w, `{"id":"other","state":"Running"}`)
		case 3:
			fmt.Fprintf(w, `{"id":%q,"state":"Starting"}`, id)
		case 4:
			fmt.Fprintf(w, `{"id":%q,"state":"Paused"}`, id)
		case 6:
			assert.True(t, stopped.Load())
			fmt.Fprintf(w, `{"id":%q,"state":"Running"}`, id)
		case 7:
			// The VMM exits between observations.
			assert.NoError(t, os.Remove(jail+"/api.sock"))
			fmt.Fprintf(w, `{"id":%q,"state":"Running"}`, id)
		default:
			t.Errorf("unexpected request %d", n)
		}
	})
	_, err = v.state(ctx, id, randomID())
	require.ErrorContains(t, err, "ownership")
	require.Zero(t, requests.Load())
	_, err = v.state(ctx, id, token)
	require.ErrorContains(t, err, "503")
	for range 2 {
		_, err = v.state(ctx, id, token)
		require.ErrorContains(t, err, "identity or state")
	}
	serveGuest(t, jail, exchange{"shutdown", func(conn net.Conn, _ gp.Frame) error {
		assert.EqualValues(t, 5, requests.Load())
		stopped.Store(true)
		return gp.Write(conn, gp.Frame{Kind: "ok"})
	}})
	require.ErrorIs(t, v.remove(ctx, id, token), failure)
	require.EqualValues(t, 7, requests.Load())
}
