package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

// Only the read-only containerStats route is needed. Both supported releases
// use the same request and JSON reply (apple/container, ContainerClient.stats).
// Resolve libSystem symbols lazily to keep the distribution CGO-free.
type statsXPC struct {
	connect func(string, uintptr, uint64, uintptr) uintptr
	cancel  func(uintptr)
	message func() uintptr
	set     func(uintptr, string, string)
	send    func(uintptr, uintptr, uintptr) uintptr
	data    func(uintptr, string, *uintptr) *byte
	release func(uintptr)
}

var loadStatsXPC = sync.OnceValues(func() (*statsXPC, error) {
	x := new(statsXPC)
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
	x, err := loadStatsXPC()
	if err != nil {
		return statsSample{}, err
	}
	return x.read(ctx, id)
}

func (x *statsXPC) read(ctx context.Context, id string) (statsSample, error) {
	var s statsSample
	if err := ctx.Err(); err != nil {
		return s, err
	}
	session := x.connect("com.apple.container.apiserver", 0, 0, 0)
	if session == 0 {
		return s, errors.New("runtime: Apple stats service unavailable")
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
	x.set(request, "com.apple.container.xpc.route", "containerStats")
	x.set(request, "id", id)
	reply := x.send(session, request, 0)
	if reply == 0 {
		return s, errors.New("runtime: Apple stats request failed")
	}
	defer x.release(reply)
	var n uintptr
	data := x.data(reply, "statistics", &n)
	// The data belongs to reply and must be decoded before xpc_release.
	if data == nil || n == 0 || n > outputLimit || json.Unmarshal(unsafe.Slice(data, n), &s) != nil {
		return statsSample{}, errors.New("runtime: invalid Apple stats reply")
	}
	return s, ctx.Err()
}
