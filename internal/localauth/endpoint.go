package localauth

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gofrs/flock"
)

func endpointPath(dir string, addr netip.AddrPort) string {
	return filepath.Join(dir, "api-"+strings.ReplaceAll(addr.String(), ":", "_")+".lock")
}

// Bind runs under the server lock and advertises the generated key only while
// this specific listener is live. A crash releases the lock even if the file survives.
func Bind(dir string, addr netip.AddrPort) (func(), error) {
	path := endpointPath(dir, addr)
	if err := publishPrivate(dir, path, ""); err != nil {
		return nil, err
	}
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	// A concurrent read-only probe may briefly hold a shared lock.
	ctx, cancel := context.WithTimeout(context.Background(), 150*time.Millisecond)
	defer cancel()
	ok, err := lock.TryLockContext(ctx, 5*time.Millisecond)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errors.New("management endpoint lock is busy")
	}
	return func() {
		_ = lock.Unlock()
		_ = os.Remove(path)
	}, nil
}

// Active is a read-only probe: completion and doctor must not create state.
func Active(dir string, addr netip.AddrPort) (bool, error) {
	path := endpointPath(dir, addr)
	if _, err := privateFile(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	lock := flock.New(path, flock.SetFlag(os.O_RDONLY))
	free, err := lock.TryRLock()
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if free {
		_ = lock.Unlock()
	}
	return !free, nil
}
