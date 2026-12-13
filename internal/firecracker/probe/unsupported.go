//go:build !linux

package probe

import (
	"context"
	"runtime"

	"opensbx/internal/runtimechoice"
)

func Check(context.Context) (string, error) {
	return "", runtimechoice.CheckFirecrackerHost(runtime.GOOS + "/" + runtime.GOARCH)
}
