//go:build linux

package firecracker

import (
	"context"
	"errors"
	"fmt"
	"log"
	"os"
	"time"

	"golang.org/x/sys/unix"
	"opensbx/internal/database"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func validateIntent(op database.Operation) error {
	if op.RuntimeKind != kind || !host.ValidID(op.NativeID) || !host.ValidID(op.Token) {
		return errors.New("invalid Firecracker intent identity")
	}
	switch op.Kind {
	case "create", "stop", "delete":
	case "start", "restart":
		if op.Deadline == nil {
			return errors.New("missing absolute start deadline")
		}
	default:
		return fmt.Errorf("unknown Firecracker intent %q", op.Kind)
	}
	return nil
}

func (c *Client) Recover(ctx context.Context) error {
	s := runtimeio.StartupRecovery{Runtime: kind, Now: time.Now, Validate: validateIntent, Retry: c.retry,
		Schedule: c.schedule, Reconcile: c.reconcile, Stop: func(ctx context.Context, id string) error {
			return c.stopLocked(ctx, id, "ttl")
		}}
	return s.Run(ctx, &c.lifecycle, c.repo)
}

func (c *Client) retry(op database.Operation) {
	c.recovery.ScheduleOperation(op, &c.lifecycle, c.repo, c.reconcile, &c.attempts)
}

func (c *Client) reconcile(ctx context.Context, op database.Operation) error {
	if err := validateIntent(op); err != nil {
		return err
	}
	repo := c.repo.WithContext(ctx)
	if err := repo.ValidateOperation(op); err != nil {
		return err
	}
	id := op.NativeID
	var m *instance
	deleting := op.Kind == "delete" || op.Kind == "create"
	if !deleting {
		row, err := c.owned(id)
		if err != nil {
			return err
		}
		m, err = c.load(row)
		if err != nil {
			return err
		}
		if op.Kind == "stop" && !op.StopObserved {
			state, err := c.backend.state(ctx, id, op.Token)
			if err != nil {
				return runtimeio.DeferRecovery(err)
			}
			// Both running and paused VMMs still own a live guest disk.
			if state == "running" || state == "paused" {
				if err := repo.ObserveRunning(&op); err != nil {
					return err
				}
				if state == "running" {
					runtimeio.SampleFinal(ctx, repo, &op, c.usage)
				}
			}
		}
		if op.Kind == "start" || op.Kind == "restart" {
			// A response lost after guest readiness can be completed without
			// replaying the start. Otherwise roll the partial boot back to stopped.
			state, err := c.backend.state(ctx, id, op.Token)
			if err != nil {
				return runtimeio.DeferRecovery(err)
			}
			if state == "running" && m.BootOperation == op.ID {
				if err := repo.CompleteOperation(op, m.Ports, op.Deadline); err != nil {
					return err
				}
				c.schedule(id, *op.Deadline, time.Until(*op.Deadline))
				return nil
			}
		}
	}
	if err := c.removeNative(ctx, op); err != nil {
		return runtimeio.DeferRecovery(err)
	}
	if deleting {
		if err := os.RemoveAll(c.path(id)); err != nil {
			return runtimeio.DeferRecovery(err)
		}
		if err := repo.DeleteOperation(op); err != nil {
			return err
		}
		c.attempts.Delete(id)
	} else {
		if m.Finished == "" {
			m.Finished = time.Now().UTC().Format(time.RFC3339Nano)
		}
		if err := c.save(m); err != nil {
			return err
		}
		// A stopped VMM has no jail. Its private disk is the resource that
		// must still exist for an observed stop to produce a capture.
		var err error
		if op.StopObserved {
			_, err = os.Lstat(c.disk(id))
		}
		if errors.Is(err, os.ErrNotExist) {
			err = repo.CompleteMissingStop(op)
		} else if err == nil {
			err = repo.CompleteOperation(op, nil, nil)
		}
		if err != nil {
			return err
		}
	}
	c.clearTimer(id)
	return nil
}

func (c *Client) removeNative(ctx context.Context, op database.Operation) error {
	c.closeReserveChannel(op.NativeID)
	// The VMM already has its disk open. Revoke the ACL before the helper
	// releases the UID, including on recovery of a partially launched jail.
	// A failed clone or an interrupted delete may have no disk at all.
	if err := revokeDiskAccess(c.disk(op.NativeID)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	mounts, err := c.repo.WithContext(ctx).VolumeMounts(op.PublicID)
	if err != nil {
		return err
	}
	for _, m := range mounts {
		if err := c.revokeVolume(op.NativeID, m); err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
	}
	if err := c.backend.remove(ctx, op.NativeID, op.Token); err != nil {
		return err
	}
	for _, m := range mounts {
		if m.ReadOnly {
			if err := os.Remove(c.readerDisk(op.NativeID, m.Ref)); err != nil && !errors.Is(err, os.ErrNotExist) {
				return err
			}
		}
	}
	return nil
}

func revokeDiskAccess(path string) error {
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return revokeFileAccess(f)
}

func revokeFileAccess(f *os.File) error {
	var st unix.Stat_t
	if err := unix.Fstat(int(f.Fd()), &st); err != nil {
		return err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFREG || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
		return errors.New("expected private Firecracker disk")
	}
	// Removing the ACL alone would leave its mask as the group mode bits.
	if err := f.Chmod(0600); err != nil {
		return err
	}
	err := unix.Fremovexattr(int(f.Fd()), "system.posix_acl_access")
	if errors.Is(err, unix.ENODATA) || errors.Is(err, unix.ENOTSUP) {
		return nil
	}
	return err
}

func (c *Client) clearTimer(id string) {
	c.closeReserveChannel(id)
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.timers[id]; t != nil {
		t.Stop()
		delete(c.timers, id)
	}
}

func (c *Client) schedule(id string, deadline time.Time, delay time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if t := c.timers[id]; t != nil {
		t.Stop()
	}
	if c.lifecycle.Closing() {
		return
	}
	key := "firecracker:ttl:" + id + ":" + randomID()
	c.timers[id] = time.AfterFunc(delay, func() {
		c.recovery.Schedule(key, func(ctx context.Context) error {
			return c.expire(ctx, id, deadline)
		})
		_ = c.recovery.Run(context.Background(), key)
	})
}

// A queued expiration may have been superseded by a renewal or warm claim.
func (c *Client) expire(ctx context.Context, id string, deadline time.Time) error {
	unlock, err := c.lifecycle.Lock(ctx, id)
	if err != nil {
		return err
	}
	defer unlock()
	row, err := c.repo.WithContext(ctx).FindByNativeID(id)
	if err != nil || row == nil || row.ExpiresAt == nil || !row.ExpiresAt.Equal(deadline) {
		return err
	}
	if time.Now().Before(deadline) {
		c.schedule(id, deadline, time.Until(deadline))
		return nil
	}
	if err := c.repo.RequireIdle(kind, id); err != nil {
		return err
	}
	if row.Ephemeral {
		return c.finish(ctx, id, "delete")
	}
	return c.stopLocked(ctx, id, "ttl")
}

func (c *Client) Shutdown(ctx context.Context) {
	c.recovery.Stop()
	leave, err := c.lifecycle.Shutdown(ctx)
	if err != nil {
		log.Printf("Firecracker shutdown: %v", err)
		return
	}
	defer leave()
	for id := range c.timers {
		c.clearTimer(id)
	}
	rows, err := c.repo.FindAll()
	if err != nil {
		log.Printf("Firecracker shutdown inventory: %v", err)
		return
	}
	for _, row := range rows {
		if ctx.Err() != nil {
			return
		}
		if row.RuntimeKind != kind {
			continue
		}
		id := row.NativeID
		op, err := c.repo.Pending(kind, id)
		if err == nil && op != nil {
			err = c.reconcile(ctx, *op)
			if err == nil && (op.Kind == "delete" || op.Kind == "create" || op.Kind == "stop") {
				continue
			}
		}
		if err == nil {
			if row.Ephemeral {
				err = c.finish(ctx, id, "delete")
			} else {
				err = c.stopLocked(ctx, id, "")
				if errors.Is(err, sandbox.ErrSnapshotConflict) {
					continue
				}
			}
		}
		if err != nil {
			log.Printf("Firecracker shutdown %s: %v", id, err)
		}
	}
}
