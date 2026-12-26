package egress

import (
	"context"
	"net"
	"sync"
	"time"
)

// Both guest relays use the same byte window. A stalled reader can consume
// at most four blocks of queue space, independently of frame fragmentation.
const (
	blockSize    = 64 << 10
	outputChunk  = 32 << 10
	windowBlocks = 4
	creditFrame  = 1 << 31
)

type sendFrame func(id, size uint32, data []byte) error

type relayStream struct {
	stop        context.CancelFunc
	outstanding chan struct{}
	wake        chan struct{}
	mu          sync.Mutex
	input       []byte
	uncredited  int
}

// Never wait for DNS, a TLS handshake or a slow upload on the link reader.
func (s *relayStream) enqueue(data []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.uncredited+len(data) > windowBlocks*blockSize {
		s.stop()
		return
	}
	s.uncredited += len(data)
	s.input = append(s.input, data...)
	select {
	case s.wake <- struct{}{}:
	default:
	}
}

func (s *relayStream) upload(ctx context.Context, conn net.Conn, id uint32, send sendFrame) {
	var chunk []byte
	consumed := 0
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.wake:
		}
		for {
			s.mu.Lock()
			// Hand off the pending slice without copying. The reader can
			// fill the previous slice while this write waits on the guest.
			chunk, s.input = s.input, chunk[:0]
			s.mu.Unlock()
			if len(chunk) == 0 {
				break
			}
			_ = conn.SetWriteDeadline(time.Now().Add(15 * time.Second))
			if _, err := conn.Write(chunk); err != nil {
				return
			}
			consumed += len(chunk)
			for consumed >= blockSize {
				s.mu.Lock()
				s.uncredited -= blockSize
				s.mu.Unlock()
				if send(id, creditFrame, nil) != nil {
					return
				}
				consumed -= blockSize
			}
		}
	}
}

func (s *relayStream) run(ctx context.Context, p *proxy, id uint32, send sendFrame) {
	server, client := net.Pipe()
	context.AfterFunc(ctx, func() { server.Close(); client.Close() })
	var workers sync.WaitGroup
	workers.Go(func() { p.serve(ctx, server) })
	workers.Go(func() {
		s.upload(ctx, client, id, send)
		client.Close()
	})
	defer func() {
		s.stop()
		workers.Wait()
		_ = send(id, 0, nil)
	}()
	out := make([]byte, outputChunk)
	remaining := 0
	for {
		if remaining == 0 {
			select {
			case s.outstanding <- struct{}{}:
			default:
				select {
				case s.outstanding <- struct{}{}:
				case <-ctx.Done():
					return
				case <-time.After(30 * time.Second):
					return
				}
			}
			remaining = blockSize
		}
		n, err := client.Read(out[:min(len(out), remaining)])
		if n > 0 && send(id, uint32(n), out[:n]) != nil {
			return
		}
		remaining -= n
		if err != nil {
			return
		}
	}
}
