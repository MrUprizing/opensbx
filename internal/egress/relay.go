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
	proxy  *proxy
	policy sandbox.SecurityPolicy
	ctx    context.Context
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
	return m.OpenCreationEgress(ctx, id, sec, deadline, false, run)
}

// OpenCreationEgress starts the guest relay during preparation, but a reserve
// cannot resolve or reach any destination before ownership is committed.
func (m *Manager) OpenCreationEgress(ctx context.Context, id string, sec sandbox.SecurityPolicy, deadline *time.Time, warm bool, run Run) error {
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
	p.reserved.Store(warm)
	a := &attachment{proxy: p, policy: sec, ctx: live, cancel: cancel}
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

// ReservedEgress is called under the native lifecycle lock. The returned
// activation is bound to this exact attachment, never a later replacement.
func (m *Manager) ReservedEgress(id string, policy sandbox.SecurityPolicy) (func(time.Time), error) {
	v, ok := m.active.Load(id)
	if !ok {
		return nil, sandbox.ErrNotRunning
	}
	a := v.(*attachment)
	if a.policy != policy || a.ctx.Err() != nil || !a.proxy.reserved.Load() {
		return nil, sandbox.ErrNotRunning
	}
	return func(deadline time.Time) {
		a.deadline(deadline)
		a.proxy.reserved.Store(false)
	}, nil
}

// The frame header is (stream ID, byte count), unsigned big endian. Stream
// zero is reserved for readiness. A zero byte count closes a data stream;
// a credit frame acknowledges another 64 KiB consumed in the other direction.
func (p *proxy) multiplex(ctx context.Context, link net.Conn, ready chan<- struct{}) {
	defer p.closeIdle()
	var header [8]byte
	if _, err := io.ReadFull(link, header[:]); err != nil || header != [8]byte{} {
		return
	}
	close(ready)
	var writes sync.Mutex
	// The link serializes writes. Reuse the frame after Write returns
	// instead of allocating a second copy of every response chunk.
	frame := make([]byte, 8+outputChunk)
	send := func(id, size uint32, data []byte) error {
		writes.Lock()
		defer writes.Unlock()
		_ = link.SetWriteDeadline(time.Now().Add(30 * time.Second))
		binary.BigEndian.PutUint32(frame, id)
		binary.BigEndian.PutUint32(frame[4:], size)
		copy(frame[8:], data)
		_, err := link.Write(frame[:8+len(data)])
		if err != nil {
			link.Close()
		}
		return err
	}
	streams := map[uint32]*relayStream{}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	slots := make(chan struct{}, 32)
	buf := make([]byte, blockSize)
	for {
		if _, err := io.ReadFull(link, header[:]); err != nil {
			return
		}
		id, n := binary.BigEndian.Uint32(header[:]), binary.BigEndian.Uint32(header[4:])
		if id == 0 || n > blockSize && n != creditFrame {
			return
		}
		stream := streams[id]
		if n == creditFrame {
			if stream != nil {
				select {
				case <-stream.outstanding:
				default:
				}
			}
			continue
		}
		if n == 0 {
			if stream != nil {
				stream.stop()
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
			c, stop := context.WithCancel(ctx)
			stream = &relayStream{stop: stop, wake: make(chan struct{}, 1), outstanding: make(chan struct{}, windowBlocks)}
			streams[id] = stream
			reserved := p.reserved.Load()
			go func(s *relayStream) {
				defer func() { <-slots }()
				if reserved {
					stop()
					_ = send(id, 0, nil)
					return
				}
				s.run(c, p, id, send)
			}(stream)
		}
		stream.enqueue(buf[:n])
	}
}
