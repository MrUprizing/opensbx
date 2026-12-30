package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"time"
	"unicode/utf8"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Only use read-only routes shared by both supported Apple releases.
// Resolve libSystem symbols lazily to keep the distribution CGO-free.
type containerXPC struct {
	connect func(string, uintptr, uint64, uintptr) uintptr
	cancel  func(uintptr)
	message func() uintptr
	set     func(uintptr, string, string)
	send    func(uintptr, uintptr, uintptr) uintptr
	data    func(uintptr, string, *uintptr) *byte
	release func(uintptr)
}

var loadXPC = sync.OnceValues(func() (*containerXPC, error) {
	x := new(containerXPC)
	for name, fn := range map[string]any{
		"xpc_session_create_mach_service":          &x.connect,
		"xpc_session_cancel":                       &x.cancel,
		"xpc_dictionary_create_empty":              &x.message,
		"xpc_dictionary_set_string":                &x.set,
		"xpc_session_send_message_with_reply_sync": &x.send,
		"xpc_dictionary_get_data":                  &x.data,
		"xpc_release":                              &x.release,
	} {
		symbol, err := purego.Dlsym(purego.RTLD_DEFAULT, name)
		if err != nil {
			return nil, err
		}
		purego.RegisterFunc(fn, symbol)
	}
	return x, nil
})

func (cliRunner) counters(ctx context.Context, id string) (statsSample, error) {
	x, err := loadXPC()
	if err != nil {
		return statsSample{}, err
	}
	return x.read(ctx, id)
}

func (x *containerXPC) read(ctx context.Context, id string) (statsSample, error) {
	var s statsSample
	err := x.request(ctx, "containerStats", id, "statistics", &s)
	return s, err
}

// Without listFilters the server returns all snapshots. The CLI nests the
// status and boot date; the underlying XPC snapshot keeps them at top level.
func (r cliRunner) snapshots(ctx context.Context) ([]containerInfo, error) {
	if !r.systemInventory {
		return nil, errInventoryUnavailable
	}
	x, err := loadXPC()
	if err != nil {
		return nil, errInventoryUnavailable
	}
	return x.list(ctx)
}

func (x *containerXPC) list(ctx context.Context) ([]containerInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var snapshots []struct {
		Configuration containerConfiguration
		Status        string
		StartedDate   json.RawMessage
	}
	if err := x.request(ctx, "containerList", "", "containers", &snapshots); err != nil {
		return nil, err
	}
	if snapshots == nil {
		return nil, errors.New("invalid Apple inventory reply")
	}
	all := make([]containerInfo, len(snapshots))
	for i, s := range snapshots {
		all[i].Configuration = s.Configuration
		all[i].Status.State = s.Status
		all[i].Status.StartedDate = s.StartedDate
	}
	return all, nil
}

func (x *containerXPC) request(ctx context.Context, route, id, field string, dst any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	session := x.connect("com.apple.container.apiserver", 0, 0, 0)
	if session == 0 {
		return errInventoryUnavailable
	}
	defer x.release(session)
	// Cancellation unwinds the pending reply. Join the callback before
	// releasing its session, including when a reply races the deadline.
	done := make(chan struct{})
	stop := context.AfterFunc(ctx, func() {
		x.cancel(session)
		close(done)
	})
	defer func() {
		if stop() {
			x.cancel(session)
		} else {
			<-done
		}
	}()
	request := x.message()
	defer x.release(request)
	x.set(request, "com.apple.container.xpc.route", route)
	if id != "" {
		x.set(request, "id", id)
	}
	reply := x.send(session, request, 0)
	if reply == 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		return errInventoryUnavailable
	}
	defer x.release(reply)
	var n uintptr
	data := x.data(reply, field, &n)
	// The data belongs to reply and must be decoded before xpc_release.
	if data == nil || n == 0 || n > outputLimit {
		return errors.New("runtime: invalid Apple XPC reply")
	}
	b := unsafe.Slice(data, n)
	if !utf8.Valid(b) || json.Unmarshal(b, dst) != nil {
		return errors.New("runtime: invalid Apple XPC reply")
	}
	return ctx.Err()
}
