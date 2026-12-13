//go:build linux

package guest

import (
	"bytes"
	"errors"
	"sync"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

// Readers carry absolute offsets. A slow observer must never hold up a
// process, or mistake an overwritten prefix for a complete stream.
type logBuffer struct {
	mu      sync.Mutex
	data    []byte
	total   uint64
	changed chan struct{}
}

func (b *logBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	n := len(p)
	if n >= gp.MaxLog {
		p = p[n-gp.MaxLog:]
		b.data = b.data[:0]
	}
	if remove := len(b.data) + len(p) - gp.MaxLog; remove > 0 {
		b.data = b.data[remove:]
	}
	b.data = append(b.data, p...)
	b.total += uint64(n)
	if b.changed != nil {
		close(b.changed)
		b.changed = nil
	}
	return n, nil
}

func (b *logBuffer) tail() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return bytes.Clone(b.data)
}

func (b *logBuffer) read(offset uint64) ([]byte, <-chan struct{}, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	first := b.total - uint64(len(b.data))
	if offset < first {
		return nil, nil, sandbox.ErrLogTruncated
	}
	if offset > b.total {
		return nil, nil, errors.New("invalid log offset")
	}
	if offset == b.total {
		if b.changed == nil {
			b.changed = make(chan struct{})
		}
		return nil, b.changed, nil
	}
	return bytes.Clone(b.data[offset-first : min(offset-first+gp.MaxChunk, uint64(len(b.data)))]), nil, nil
}
