package egress

import (
	"context"
	_ "embed"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"strings"
	"sync"
	"time"

	"opensbx/internal/sandbox"
)

//go:embed relay.js
var nodeRelay string

//go:embed relay.py
var pythonRelay string

const rootFile = "/tmp/opensbx-egress-ca.pem"
const bootstrap = `set -eu
file=$(mktemp /tmp/opensbx-egress.XXXXXXXX)
printf '%s' "${1#cert=}" > "$file"
chmod 644 "$file"
mv -f "$file" "$2"
if command -v node >/dev/null; then exec node -e "$3"; fi
exec python3 -I -c "$4"`

func Environment(env []string) []string {
	const proxy = "http://127.0.0.1:18080"
	settings := []string{"http_proxy=" + proxy, "HTTP_PROXY=" + proxy, "HTTPS_PROXY=" + proxy, "https_proxy=" + proxy,
		"NO_PROXY=localhost,127.0.0.1,::1", "no_proxy=localhost,127.0.0.1,::1",
		"NODE_USE_ENV_PROXY=1", "NODE_EXTRA_CA_CERTS=" + rootFile, "SSL_CERT_FILE=" + rootFile, "REQUESTS_CA_BUNDLE=" + rootFile,
		"CURL_CA_BUNDLE=" + rootFile, "GIT_SSL_CAINFO=" + rootFile, "PIP_CERT=" + rootFile}
	reservedSettings := settings
	for _, entry := range env {
		name, _, _ := strings.Cut(entry, "=")
		reserved := false
		for _, s := range reservedSettings {
			if strings.HasPrefix(s, name+"=") {
				reserved = true
				break
			}
		}
		if !reserved {
			settings = append(settings, entry)
		}
	}
	return settings
}

// Manager owns one attached session per native ID. Launch and stop run under
// the native lifecycle lock; startup recovery runs before public admission.
type Manager struct{ active sync.Map }
type attachment struct {
	cancel context.CancelFunc
	mu     sync.Mutex
	timer  *time.Timer
	closed bool
}

// The proxy must expire even when the native stop or recovery queue stalls.
// A callback already queued for a superseded deadline must not revoke a renewal.
func (a *attachment) deadline(at time.Time) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.closed {
		return
	}
	if a.timer != nil {
		a.timer.Stop()
	}
	var timer *time.Timer
	timer = time.AfterFunc(time.Until(at), func() {
		a.mu.Lock()
		defer a.mu.Unlock()
		if a.timer == timer {
			a.cancel()
		}
	})
	a.timer = timer
}

func (m *Manager) RenewEgress(id string, at time.Time) {
	if v, ok := m.active.Load(id); ok {
		v.(*attachment).deadline(at)
	}
}

type Run func(context.Context, string, sandbox.ProcessRequest, sandbox.Session) (int, error)

func (m *Manager) EgressActive(id string) bool {
	_, ok := m.active.Load(id)
	return ok
}

func (m *Manager) StopEgress(id string) {
	if v, ok := m.active.LoadAndDelete(id); ok {
		v.(*attachment).cancel()
	}
}

func (m *Manager) CloseEgress() {
	m.active.Range(func(k, v any) bool { m.StopEgress(k.(string)); return true })
}

func (m *Manager) OpenEgress(ctx context.Context, id string, sec sandbox.SecurityPolicy, deadline *time.Time, run Run) error {
	if sec.Network != "allowlist" {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if deadline == nil || !time.Now().Before(*deadline) {
		return context.DeadlineExceeded
	}
	r, err := Normalize(sec.Network, sec.Egress.Rules())
	if err != nil || r != sec.Egress || sec.Profile != "compatible" {
		return sandbox.ErrInvalidInput
	}
	p, err := newProxy(newPolicy(r))
	if err != nil {
		return err
	}
	m.StopEgress(id)
	live, cancel := context.WithCancel(context.Background())
	a := &attachment{cancel: cancel}
	a.deadline(*deadline)
	m.active.Store(id, a)
	host, guest := net.Pipe()
	context.AfterFunc(live, func() {
		a.mu.Lock()
		a.closed = true
		a.timer.Stop()
		a.mu.Unlock()
		m.active.CompareAndDelete(id, a)
		host.Close()
		guest.Close()
	})
	// Apple Container parses an argument starting with the PEM dashes as
	// an option even after the guest command. Pass the public PEM as data.
	req := sandbox.ProcessRequest{Command: "/bin/sh", Args: []string{"-c", bootstrap, "opensbx-egress", "cert=" + string(p.root), rootFile, nodeRelay, pythonRelay}}
	go func() {
		defer cancel()
		_, _ = run(live, id, req, sandbox.Session{Input: guest, Out: guest, Err: io.Discard})
	}()
	ready := make(chan struct{})
	go func() {
		defer cancel()
		p.multiplex(live, host, ready)
	}()
	select {
	case <-ready:
		if live.Err() == nil && ctx.Err() == nil {
			return nil
		}
	case <-ctx.Done():
	case <-time.After(15 * time.Second):
	case <-live.Done():
	}
	cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if !time.Now().Before(*deadline) {
		return context.DeadlineExceeded
	}
	return fmt.Errorf("%w: egress relay failed; image requires /bin/sh, writable /tmp and Node.js or Python 3", sandbox.ErrUnsupported)
}

// The frame header is (stream ID, byte count), unsigned big endian. Stream
// zero is reserved for readiness. A zero byte count closes a data stream.
func (p *proxy) multiplex(ctx context.Context, link net.Conn, ready chan<- struct{}) {
	var header [8]byte
	if _, err := io.ReadFull(link, header[:]); err != nil || header != [8]byte{} {
		return
	}
	close(ready)
	var writes sync.Mutex
	send := func(id uint32, data []byte) error {
		writes.Lock()
		defer writes.Unlock()
		_ = link.SetWriteDeadline(time.Now().Add(30 * time.Second))
		frame := binary.BigEndian.AppendUint32(nil, id)
		frame = binary.BigEndian.AppendUint32(frame, uint32(len(data)))
		_, err := link.Write(append(frame, data...))
		if err != nil {
			link.Close()
		}
		return err
	}
	streams := map[uint32]net.Conn{}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slots := make(chan struct{}, 32)
	buf := make([]byte, 65536)
	for {
		if _, err := io.ReadFull(link, header[:]); err != nil {
			return
		}
		id, n := binary.BigEndian.Uint32(header[:]), binary.BigEndian.Uint32(header[4:])
		if id == 0 || n > 65536 {
			return
		}
		stream := streams[id]
		if n == 0 {
			if stream != nil {
				stream.Close()
				delete(streams, id)
			}
			continue
		}
		if _, err := io.ReadFull(link, buf[:n]); err != nil {
			return
		}
		if stream == nil {
			if len(streams) >= cap(slots) {
				return
			}
			// A guest can close IDs faster than their upstreams terminate.
			// Bound workers independently of the number of open IDs.
			select {
			case slots <- struct{}{}:
			default:
				return
			}
			server, client := net.Pipe()
			streams[id], stream = client, client
			go func() {
				defer func() { <-slots }()
				c, stop := context.WithCancel(ctx)
				context.AfterFunc(c, func() { server.Close(); client.Close() })
				done := make(chan struct{})
				go func() { defer close(done); p.serve(c, server) }()
				defer func() { stop(); <-done }()
				out := make([]byte, 32<<10)
				for {
					n, err := client.Read(out)
					if n > 0 && send(id, out[:n]) != nil {
						return
					}
					if err != nil {
						stop()
						_ = send(id, nil)
						return
					}
				}
			}()
		}
		_ = stream.SetWriteDeadline(time.Now().Add(15 * time.Second))
		if _, err := stream.Write(buf[:n]); err != nil {
			stream.Close()
		}
	}
}
