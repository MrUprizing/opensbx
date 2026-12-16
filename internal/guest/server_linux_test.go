//go:build linux

package guest

import (
	"io"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestInitDispatch(t *testing.T) {
	require.EqualError(t, Run(), "guest agent requires PID 1")
	s := serverOps{
		launch: func() error { return unix.ENOEXEC },
		reap:   func() error { return unix.ECHILD },
	}
	require.ErrorIs(t, s.run([]string{"/init", "launch"}, 42), unix.ENOEXEC)
	require.ErrorIs(t, s.run([]string{"/init", "reap"}, 1), unix.ECHILD)
	require.EqualError(t, s.run([]string{"/init", "launch", "extra"}, 42), "guest agent requires PID 1")
}

func TestInitListenerLifecycle(t *testing.T) {
	for _, failure := range []string{"socket", "bind", "listen", "accept"} {
		t.Run(failure, func(t *testing.T) {
			var listener *os.File
			s := serverOps{
				socket: func(domain, typ, protocol int) (int, error) {
					require.Equal(t, unix.AF_VSOCK, domain)
					require.Equal(t, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, typ)
					require.Zero(t, protocol)
					if failure == "socket" {
						return -1, unix.EAFNOSUPPORT
					}
					var fd int
					fd, listener = acceptedPair(t)
					return fd, nil
				},
				bind: func(_ int, addr unix.Sockaddr) error {
					require.Equal(t, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: gp.Port}, addr)
					if failure == "bind" {
						return unix.EADDRINUSE
					}
					return nil
				},
				listen: func(_ int, backlog int) error {
					require.Equal(t, 64, backlog)
					if failure == "listen" {
						return unix.EINVAL
					}
					return nil
				},
				accept: func(_ int, flags int) (int, unix.Sockaddr, error) {
					require.Equal(t, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, flags)
					return -1, nil, unix.EMFILE
				},
			}
			want := map[string]error{"socket": unix.EAFNOSUPPORT, "bind": unix.EADDRINUSE, "listen": unix.EINVAL, "accept": unix.EMFILE}
			require.ErrorIs(t, s.run([]string{"/init"}, 1), want[failure])
			if listener != nil {
				require.NoError(t, listener.SetReadDeadline(time.Now().Add(time.Second)))
				_, err := listener.Read(make([]byte, 1))
				require.ErrorIs(t, err, io.EOF)
			}
		})
	}
}

func readFrame(t *testing.T, f *os.File, kind string) gp.Frame {
	t.Helper()
	frame, err := gp.Read(f)
	require.NoError(t, err)
	require.Equal(t, kind, frame.Kind, frame.Message)
	return frame
}

// Transfer ownership of the server descriptor to the accept loop.
func acceptedPair(t *testing.T) (int, *os.File) {
	t.Helper()
	pair := testSocketPair(t)
	fd, err := unix.FcntlInt(pair[0].Fd(), unix.F_DUPFD_CLOEXEC, 0)
	require.NoError(t, err)
	require.NoError(t, pair[0].Close())
	return fd, pair[1]
}

func TestServeFiltersPeersAndBoundsConnections(t *testing.T) {
	a := newAgent()
	a.system.configure = func(a *agent, cfg gp.Config) error {
		a.config = cfg
		return nil
	}
	otherFD, other := acceptedPair(t)
	hostFD, host := acceptedPair(t)
	excessFD, excess := acceptedPair(t)
	slots := make(chan struct{}, 1)
	hostAddr := &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST}
	step := 0
	s := serverOps{accept: func(int, int) (int, unix.Sockaddr, error) {
		step++
		switch step {
		case 1:
			return -1, nil, unix.EINTR
		case 2:
			return -1, nil, unix.ECONNABORTED
		case 3:
			return otherFD, &unix.SockaddrVM{CID: 9}, nil
		case 4:
			return hostFD, hostAddr, nil
		case 5:
			return excessFD, hostAddr, nil
		default:
			return -1, nil, unix.EBADF
		}
	}}
	require.ErrorIs(t, s.serve(-1, a, slots), unix.EBADF)
	for _, peer := range []*os.File{other, excess} {
		_, err := gp.Read(peer)
		require.ErrorIs(t, err, io.EOF)
	}
	cfg := &gp.Config{User: "42"}
	require.NoError(t, gp.Write(host, gp.Frame{Kind: "configure", Config: cfg}))
	readFrame(t, host, "ok")
	select {
	case slots <- struct{}{}:
		<-slots
	case <-time.After(time.Second):
		t.Fatal("completed request retained its slot")
	}
	require.True(t, a.ready)
	require.Equal(t, *cfg, a.config)
	require.ErrorIs(t, a.handle(nil, gp.Frame{Kind: "configure", Config: cfg}), sandbox.ErrInvalidInput)
}

func TestServeReportsReadAndHandlerErrors(t *testing.T) {
	for _, malformed := range []bool{false, true} {
		fd, peer := acceptedPair(t)
		if malformed {
			_, err := peer.Write(make([]byte, 12))
			require.NoError(t, err)
		} else {
			require.NoError(t, gp.Write(peer, gp.Frame{Kind: "status"}))
		}
		s := serverOps{accept: func(int, int) (int, unix.Sockaddr, error) {
			if fd < 0 {
				return -1, nil, unix.EBADF
			}
			n := fd
			fd = -1
			return n, &unix.SockaddrVM{CID: unix.VMADDR_CID_HOST}, nil
		}}
		require.ErrorIs(t, s.serve(-1, newAgent(), make(chan struct{}, 1)), unix.EBADF)
		got := readFrame(t, peer, "error")
		if malformed {
			require.Equal(t, "invalid guest frame header", got.Message)
		} else {
			require.Equal(t, "guest not configured", got.Message)
		}
	}
}

func TestShutdownAcknowledgesBeforeRestart(t *testing.T) {
	pair := testSocketPair(t)
	a := newAgent()
	a.ready = true
	a.init = &identity{fd: -1}
	a.system.stats = func() (gp.Stats, error) { return gp.Stats{}, unix.EIO }
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "stats"}), unix.EIO)
	synced := false
	a.system.sync = func() { synced = true }
	a.system.reboot = func(cmd int) error {
		require.True(t, synced)
		require.True(t, a.closing)
		require.Equal(t, unix.LINUX_REBOOT_CMD_RESTART, cmd)
		readFrame(t, pair[1], "ok")
		_, err := gp.Read(pair[1])
		require.ErrorIs(t, err, io.EOF)
		return unix.EPERM
	}
	require.ErrorIs(t, a.handle(pair[0], gp.Frame{Kind: "shutdown"}), unix.EPERM)
	require.EqualError(t, a.handle(nil, gp.Frame{Kind: "stats"}), "guest shutting down")
}
