package docker

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"path"
	"strings"

	"github.com/containerd/errdefs"
	moby "github.com/moby/moby/client"
	"opensbx/internal/sandbox"
)

// Check the explicit guest path without requiring a shell or running a payload.
// Keep WorkingDir on both native execs: the path can still change after stat.
func (c *Client) checkWorkingDir(ctx context.Context, id, cwd string) error {
	if cwd == "" {
		return nil
	}
	if !strings.HasPrefix(cwd, "/") || strings.ContainsRune(cwd, 0) {
		return fmt.Errorf("%w: working directory must be an absolute guest path without NUL", sandbox.ErrInvalidInput)
	}
	ctx, cancel := context.WithTimeout(ctx, identityHelperTimeout)
	defer cancel()
	// Docker's HEAD returns the final link itself. Appending "/." to a
	// link to a regular file produces HTTP 500, indistinguishable from a
	// daemon failure. Stat the target inside the same container instead.
	var result moby.ContainerStatPathResult
	var err error
	for links := 0; ; links++ {
		if trimmed := strings.TrimRight(cwd, "/"); trimmed != "" {
			cwd = trimmed
		}
		result, err = c.cli.ContainerStatPath(ctx, id, moby.ContainerStatPathOptions{Path: cwd})
		if err != nil || result.Stat.Mode&fs.ModeSymlink == 0 {
			break
		}
		target := result.Stat.LinkTarget
		if links >= 40 || target == "" || target == cwd {
			return fmt.Errorf("%w: cannot resolve guest working directory", sandbox.ErrInvalidInput)
		}
		if !path.IsAbs(target) {
			dir, _ := path.Split(cwd)
			target = dir + target
		}
		cwd = target
	}
	if errdefs.IsNotFound(err) {
		// A disappeared container also returns 404 from the archive endpoint.
		_, err = c.cli.ContainerInspect(ctx, id, moby.ContainerInspectOptions{})
		if errdefs.IsNotFound(err) {
			return sandbox.ErrNotFound
		}
	}
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		return errors.New("runtime: cannot inspect Docker working directory")
	}
	if !result.Stat.Mode.IsDir() {
		return fmt.Errorf("%w: guest working directory does not exist or is not a directory", sandbox.ErrInvalidInput)
	}
	return nil
}
