package egress

import (
	"context"
	"encoding/binary"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func TestRelayEnvironment(t *testing.T) {
	env := Environment([]string{"HTTP_PROXY=direct", "PIP_CERT=other", "HOME=/home/dev", "X=1", "X=2"})
	require.NotContains(t, env, "HTTP_PROXY=direct")
	require.NotContains(t, env, "PIP_CERT=other")
	require.Contains(t, env, "HTTP_PROXY=http://127.0.0.1:18080")
	require.Contains(t, env, "PIP_CERT="+rootFile)
	require.Equal(t, []string{"HOME=/home/dev", "X=1", "X=2"}, env[len(env)-3:])
}

var selective = sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "allowlist", Egress: sandbox.RuleSet{AllowDomains: "ok.example"}}

func TestRelayLifetime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m Manager
		defer m.CloseEgress()
		open := func(id string) <-chan struct{} {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			end := time.Now().Add(time.Minute)
			done := make(chan struct{})
			err := m.OpenEgress(ctx, id, selective, &end, func(ctx context.Context, _ string, _ sandbox.ProcessRequest, s sandbox.Session) (int, error) {
				defer close(done)
				if _, err := s.Out.Write(make([]byte, 8)); err != nil {
					return 1, err
				}
				_, err := io.Copy(io.Discard, s.Input)
				return 0, err
			})
			require.NoError(t, err)
			return done
		}
		old := open("one")
		fresh := open("one")
		other := open("two")
		pending, ok := m.active.Load("two")
		require.True(t, ok)
		<-old
		synctest.Wait()
		require.True(t, m.EgressActive("one"))
		m.RenewEgress("one", time.Now().Add(2*time.Minute))
		time.Sleep(time.Minute)
		synctest.Wait()
		<-other
		require.False(t, m.EgressActive("two"))
		// A renewal can have loaded the attachment just before the timer
		// fired. It must not schedule more work on the expired attachment.
		expired := pending.(*attachment)
		original := expired.timer
		expired.deadline(time.Now().Add(time.Hour))
		require.Same(t, original, expired.timer)
		require.True(t, m.EgressActive("one"))
		m.CloseEgress()
		<-fresh
		require.False(t, m.EgressActive("one"))
	})
}

func TestRelayFailure(t *testing.T) {
	var m Manager
	defer m.CloseEgress()
	end := time.Now().Add(time.Minute)
	require.NoError(t, m.OpenEgress(t.Context(), "id", sandbox.SecurityPolicy{Network: "none"}, nil, nil))
	require.ErrorIs(t, m.OpenEgress(t.Context(), "id", selective, nil, nil), context.DeadlineExceeded)
	bad := selective
	bad.Egress.AllowDomains = "BAD.EXAMPLE"
	require.ErrorIs(t, m.OpenEgress(t.Context(), "id", bad, &end, nil), sandbox.ErrInvalidInput)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, m.OpenEgress(ctx, "id", selective, &end, nil), context.Canceled)
	for _, payload := range [][]byte{nil, []byte("badframe")} {
		err := m.OpenEgress(t.Context(), "id", selective, &end, func(_ context.Context, _ string, _ sandbox.ProcessRequest, s sandbox.Session) (int, error) {
			_, err := s.Out.Write(payload)
			return 1, err
		})
		require.ErrorIs(t, err, sandbox.ErrUnsupported)
	}
}

func TestRelayStartupBoundedByCallerAndExpiry(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		for _, tc := range []struct {
			caller, expiry time.Duration
			want           error
		}{
			{time.Second, time.Minute, context.DeadlineExceeded},
			{time.Minute, time.Second, context.DeadlineExceeded},
			{time.Minute, time.Minute, sandbox.ErrUnsupported},
		} {
			var m Manager
			ctx, cancel := context.WithTimeout(t.Context(), tc.caller)
			expiry := time.Now().Add(tc.expiry)
			err := m.OpenEgress(ctx, "slow", selective, &expiry, func(ctx context.Context, _ string, _ sandbox.ProcessRequest, _ sandbox.Session) (int, error) {
				<-ctx.Done()
				return 0, ctx.Err()
			})
			cancel()
			require.ErrorIs(t, err, tc.want)
			synctest.Wait()
			require.False(t, m.EgressActive("slow"))
		}
	})
}

func TestRelayStreamLimitAndBlockedPeer(t *testing.T) {
	for _, limit := range []bool{true, false} {
		synctest.Test(t, func(t *testing.T) {
			p := testProxy(t)
			host, guest := net.Pipe()
			defer guest.Close()
			ready, done := make(chan struct{}), make(chan struct{})
			go func() { defer close(done); defer host.Close(); p.multiplex(t.Context(), host, ready) }()
			_, err := guest.Write(make([]byte, 8))
			require.NoError(t, err)
			<-ready
			if limit {
				for id := uint32(1); id <= 33; id++ {
					frame := binary.BigEndian.AppendUint32(nil, id)
					_, err = guest.Write(append(frame, 0, 0, 0, 1, 'G'))
					require.NoError(t, err)
				}
			} else {
				// The guest does not read the denial and keeps writing to a
				// stream that has already been closed by the proxy.
				raw := "GET http://denied.example/ HTTP/1.1\r\n\r\n"
				frame := append([]byte{0, 0, 0, 1, 0, 0, 0, byte(len(raw))}, raw...)
				_, err = guest.Write(frame)
				require.NoError(t, err)
				synctest.Wait()
				_, err = guest.Write(frame)
				require.NoError(t, err)
			}
			<-done
		})
	}
}

func TestRelayCapsClosingStreams(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testProxy(t)
		host, guest := net.Pipe()
		defer guest.Close()
		ready, done := make(chan struct{}), make(chan struct{})
		go func() { defer close(done); defer host.Close(); p.multiplex(t.Context(), host, ready) }()
		_, err := guest.Write(make([]byte, 8))
		require.NoError(t, err)
		<-ready
		// Never read close acknowledgements. The 33rd frame must abort
		// the session even though the peer already retired each ID.
		for id := byte(1); id <= 33; id++ {
			_, err = guest.Write([]byte{0, 0, 0, id, 0, 0, 0, 1, 'G'})
			require.NoError(t, err)
			if id < 33 {
				_, err = guest.Write([]byte{0, 0, 0, id, 0, 0, 0, 0})
				require.NoError(t, err)
			}
		}
		<-done
	})
}

func TestFramedRequests(t *testing.T) {
	p := testProxy(t)
	for _, invalid := range [][2]uint32{{0, 0}, {1, 65537}, {2, 1}} {
		host, guest := net.Pipe()
		ready, done := make(chan struct{}), make(chan struct{})
		go func() { defer close(done); defer host.Close(); p.multiplex(t.Context(), host, ready) }()
		require.NoError(t, guest.SetDeadline(time.Now().Add(3*time.Second)))
		send := func(id uint32, data string) {
			header := binary.BigEndian.AppendUint32(nil, id)
			header = binary.BigEndian.AppendUint32(header, uint32(len(data)))
			_, err := guest.Write(append(header, data...))
			require.NoError(t, err)
		}
		send(0, "")
		<-ready
		for id := uint32(1); id <= 3; id++ {
			send(id, "GET http://unlisted.example/ HTTP/1.1\r\n")
			send(id, "Host: unlisted.example\r\n\r\n")
		}
		replies := map[uint32]string{}
		for range 6 {
			var header [2]uint32
			require.NoError(t, binary.Read(guest, binary.BigEndian, &header))
			body := make([]byte, header[1])
			_, err := io.ReadFull(guest, body)
			require.NoError(t, err)
			if len(body) == 0 {
				require.Equal(t, forbidden, replies[header[0]])
				send(header[0], "")
			} else {
				replies[header[0]] = string(body)
			}
		}
		require.Len(t, replies, 3)
		require.NoError(t, binary.Write(guest, binary.BigEndian, invalid))
		guest.Close()
		<-done
	}
}

func TestSlowUploadDoesNotDelayIndependentRefusal(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		p := testProxy(t)
		dialing := make(chan struct{})
		p.dial = func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()
			return nil, ctx.Err()
		}
		host, guest := net.Pipe()
		defer guest.Close()
		ready := make(chan struct{})
		go func() { defer host.Close(); p.multiplex(t.Context(), host, ready) }()
		send := func(id uint32, data []byte) {
			require.NoError(t, binary.Write(guest, binary.BigEndian, [2]uint32{id, uint32(len(data))}))
			if len(data) != 0 {
				_, err := guest.Write(data)
				require.NoError(t, err)
			}
		}
		send(0, nil)
		<-ready
		send(1, []byte("POST http://ok.example/file HTTP/1.1\r\nHost: ok.example\r\nContent-Length: 65536\r\n\r\n"))
		<-dialing
		require.NoError(t, guest.SetDeadline(time.Now().Add(time.Second)))
		send(1, make([]byte, blockSize))
		send(2, []byte("GET http://denied.example/ HTTP/1.1\r\nHost: denied.example\r\n\r\n"))
		var header [2]uint32
		require.NoError(t, binary.Read(guest, binary.BigEndian, &header))
		require.Equal(t, [2]uint32{2, uint32(len(forbidden))}, header)
		body := make([]byte, len(forbidden))
		_, err := io.ReadFull(guest, body)
		require.NoError(t, err)
		require.Equal(t, forbidden, string(body))
	})
}

func TestReservedRelayNeedsMatchingClaimAndExpiresWithClaim(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var m Manager
		defer m.CloseEgress()
		end := time.Now().Add(time.Hour)
		sessions := make(chan sandbox.Session, 1)
		require.NoError(t, m.OpenCreationEgress(t.Context(), "id", selective, &end, true, func(ctx context.Context, _ string, _ sandbox.ProcessRequest, s sandbox.Session) (int, error) {
			sessions <- s
			_, err := s.Out.Write(make([]byte, 8))
			<-ctx.Done()
			return 0, err
		}))
		session := <-sessions
		attempt := func(id uint32, want string) {
			raw := "GET http://denied.example/ HTTP/1.1\r\nHost: denied.example\r\n\r\n"
			require.NoError(t, binary.Write(session.Out, binary.BigEndian, [2]uint32{id, uint32(len(raw))}))
			_, err := io.WriteString(session.Out, raw)
			require.NoError(t, err)
			var header [2]uint32
			require.NoError(t, binary.Read(session.Input, binary.BigEndian, &header))
			require.Equal(t, [2]uint32{id, uint32(len(want))}, header)
			if want != "" {
				body := make([]byte, len(want))
				_, err = io.ReadFull(session.Input, body)
				require.NoError(t, err)
				require.Equal(t, want, string(body))
				require.NoError(t, binary.Read(session.Input, binary.BigEndian, &header))
				require.Equal(t, [2]uint32{id, 0}, header)
			}
		}
		attempt(1, "")
		_, err := m.ReservedEgress("missing", selective)
		require.ErrorIs(t, err, sandbox.ErrNotRunning)
		other := selective
		other.Egress.AllowDomains = "other.example"
		_, err = m.ReservedEgress("id", other)
		require.ErrorIs(t, err, sandbox.ErrNotRunning)
		activate, err := m.ReservedEgress("id", selective)
		require.NoError(t, err)
		activate(time.Now().Add(time.Minute))
		_, err = m.ReservedEgress("id", selective)
		require.ErrorIs(t, err, sandbox.ErrNotRunning)
		attempt(2, forbidden)
		time.Sleep(59 * time.Second)
		synctest.Wait()
		require.True(t, m.EgressActive("id"))
		time.Sleep(time.Second)
		synctest.Wait()
		require.False(t, m.EgressActive("id"))
	})
}
