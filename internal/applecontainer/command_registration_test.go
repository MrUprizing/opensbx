package applecontainer

import (
	"context"
	"errors"
	"io"
	"os"
	"sync"
	"testing"
	"testing/synctest"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

func TestCommandArgumentsAcrossObserverAndHistory(t *testing.T) {
	for name, args := range map[string][]string{"omitted": nil, "empty": {}} {
		t.Run(name, func(t *testing.T) {
			r, process := commandHandshakeRunner(t, fixtureID, "success")
			c := handshakeClient(t, r)
			ctx := t.Context()
			defer process.Kill()
			d, err := c.ExecCommand(ctx, fixtureID, runtimeio.ExecCommandRequest{Command: "true", Args: args})
			require.NoError(t, err)
			require.Equal(t, args, d.Args)
			check := func() {
				t.Helper()
				current, err := c.GetCommand(ctx, fixtureID, d.ID)
				require.NoError(t, err)
				require.Equal(t, args, current.Args)
				history, _, err := c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
				require.NoError(t, err)
				require.Len(t, history, 1)
				require.Equal(t, d.ID, history[0].ID)
				require.Equal(t, args, history[0].Args)
			}
			check()
			require.NoError(t, process.Kill())
			for range 2 {
				waited, err := c.WaitCommand(ctx, fixtureID, d.ID)
				require.NoError(t, err)
				require.Equal(t, args, waited.Args)
				check()
				c.mu.Lock()
				delete(c.commands, d.ID)
				c.mu.Unlock()
			}
		})
	}
}

func TestCommandSnapshotDoesNotShareArguments(t *testing.T) {
	r := runningCommand{detail: runtimeio.CommandDetail{Args: []string{"original", ""}}}
	d, err := r.snapshot()
	require.NoError(t, err)
	d.Args[0] = "modified"
	require.Equal(t, []string{"original", ""}, r.detail.Args)
}

func TestCommandPagesRequireCurrentOwnership(t *testing.T) {
	c, repo := testClient(t, expectCLI(t))
	owner := fixtureOwner()
	require.NoError(t, repo.CreateOwnership(owner))
	for _, id := range []string{"cmd_b", "cmd_a"} {
		require.NoError(t, repo.SaveCommand(database.Command{
			ID: id, SandboxID: owner.ID, Name: "true", StartedAt: 42, ExitCode: new(0),
		}))
	}
	page := sandbox.CommandPage{Limit: 1}
	first, next, err := c.ListCommands(t.Context(), owner.NativeID, page)
	require.NoError(t, err)
	require.Len(t, first, 1)
	require.Equal(t, "cmd_a", first[0].ID)
	require.Equal(t, &sandbox.CommandCursor{StartedAt: 42, ID: "cmd_a"}, next)

	page.After = next
	last, next, err := c.ListCommands(t.Context(), owner.NativeID, page)
	require.NoError(t, err)
	require.Len(t, last, 1)
	require.Equal(t, "cmd_b", last[0].ID)
	require.Nil(t, next)

	require.NoError(t, repo.Delete(owner.ID))
	_, _, err = c.ListCommands(t.Context(), owner.NativeID, page)
	require.ErrorIs(t, err, sandbox.ErrNotFound)
}

func TestCommandListOverlappingRemoval(t *testing.T) {
	r, _ := commandHandshakeRunner(t, fixtureID, "success")
	c, repo, db := lifecycleFixture(t, r)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	require.NoError(t, repo.SaveCommand(database.Command{ID: "removed", SandboxID: fixtureOwner().ID, Name: "sleep"}))
	require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:remove-after-list", func(tx *gorm.DB) {
		if _, ok := tx.Statement.Dest.(*[]database.Command); ok {
			require.NoError(t, db.Delete(&database.Command{}, "id = ?", "removed").Error)
		}
	}))
	_, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
}

func TestCommandListOverlappingStartFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, _ := commandHandshakeRunner(t, fixtureID, "start")
		c, repo, db := lifecycleFixture(t, r)
		require.NoError(t, repo.CreateOwnership(fixtureOwner()))
		starting, fail := make(chan struct{}), make(chan struct{})
		r.start = func([]string, io.Reader, io.Writer, io.Writer) (Process, error) {
			close(starting)
			<-fail
			return nil, errors.New("start failed")
		}
		done := make(chan error, 1)
		go func() {
			_, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "sleep"})
			done <- err
		}()
		<-starting
		// Finish registration after the SELECT returned an unfinished row,
		// before ListCommands can check the in-memory observer.
		require.NoError(t, db.Callback().Query().After("gorm:query").Register("test:fail-after-list", func(tx *gorm.DB) {
			if _, ok := tx.Statement.Dest.(*[]database.Command); ok {
				close(fail)
				require.Error(t, <-done)
			}
		}))
		history, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
		require.NoError(t, err)
		require.Len(t, history, 1)
		assert.False(t, history[0].Unobserved)
		assert.Equal(t, new(125), history[0].ExitCode)
	})
}

type waitResult struct {
	exit *int
	err  error
}

func queryRegistration(ctx context.Context, c *Client, id string) (<-chan error, <-chan waitResult) {
	logs := make(chan error, 2)
	wait := make(chan waitResult, 1)
	go func() {
		_, err := c.GetCommandLogs(ctx, fixtureID, id)
		logs <- err
	}()
	go func() {
		out, stderr, err := c.StreamCommandLogs(ctx, fixtureID, id)
		if err == nil {
			out.Close()
			stderr.Close()
		}
		logs <- err
	}()
	go func() {
		d, err := c.WaitCommand(ctx, fixtureID, id)
		wait <- waitResult{d.ExitCode, err}
	}()
	return logs, wait
}

func TestCommandQueriesDuringRegistration(t *testing.T) {
	for _, mode := range []string{"success", "pipe", "start", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, process := commandHandshakeRunner(t, fixtureID, mode)
				c := handshakeClient(t, r)
				ctx := t.Context()
				require.NoError(t, c.repo.SaveCommand(database.Command{ID: "lost", SandboxID: fixtureID, Name: "old"}))

				// Pause after the history insert, before the outcome is known.
				entered, release := make(chan struct{}), make(chan struct{})
				unblock := sync.OnceFunc(func() { close(release) })
				defer process.Kill()
				defer unblock()
				pause := func() { close(entered); <-release }
				switch mode {
				case "pipe":
					c.openPipe = func() (*os.File, *os.File, error) {
						pause()
						return nil, nil, errors.New("pipe failed")
					}
				case "start":
					r.start = func([]string, io.Reader, io.Writer, io.Writer) (Process, error) {
						pause()
						return nil, errors.New("start failed")
					}
				default:
					run := r.run
					r.run = func(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
						if args[0] == "exec" {
							pause()
						}
						return run(ctx, args, in, out, stderr)
					}
				}
				execResult := make(chan error, 1)
				go func() {
					_, err := c.ExecCommand(ctx, fixtureID, runtimeio.ExecCommandRequest{Command: "sleep"})
					execResult <- err
				}()
				<-entered
				history, _, err := c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
				require.NoError(t, err)
				require.Len(t, history, 2)
				require.Equal(t, "lost", history[0].ID)
				assert.True(t, history[0].Unobserved)
				assert.False(t, history[1].Unobserved)
				id := history[1].ID
				detail, err := c.GetCommand(ctx, fixtureID, id)
				require.NoError(t, err)
				assert.False(t, detail.Unobserved)
				assert.Nil(t, detail.ExitCode)

				cancelCtx, cancel := context.WithCancel(ctx)
				defer cancel()
				cancelLogs, cancelWait := queryRegistration(cancelCtx, c, id)
				logs, wait := queryRegistration(ctx, c, id)
				synctest.Wait()
				assert.Empty(t, logs)
				assert.Empty(t, wait)
				cancel()
				for range 2 {
					assert.ErrorIs(t, <-cancelLogs, context.Canceled)
				}
				assert.ErrorIs(t, (<-cancelWait).err, context.Canceled)
				_, err = c.GetCommandLogs(ctx, fixtureID, "lost")
				require.ErrorContains(t, err, "no longer retained")
				require.False(t, process.isKilled())

				unblock()
				err = <-execResult
				if mode == "success" {
					require.NoError(t, err)
					waitCtx, cancelWait := context.WithCancel(ctx)
					interrupted := make(chan error, 1)
					go func() {
						_, err := c.WaitCommand(waitCtx, fixtureID, id)
						interrupted <- err
					}()
					synctest.Wait()
					cancelWait()
					require.ErrorIs(t, <-interrupted, context.Canceled)
					require.False(t, process.isKilled())
				} else {
					require.Error(t, err)
				}
				wantExit := 0
				if mode != "success" {
					wantExit = 125
				}
				if mode == "pipe" || mode == "start" {
					for range 2 {
						assert.ErrorContains(t, <-logs, "no longer retained")
					}
				} else {
					for range 2 {
						assert.NoError(t, <-logs)
					}
					assert.Empty(t, wait)
					require.NoError(t, process.Kill())
				}
				res := <-wait
				require.NoError(t, res.err)
				require.Equal(t, new(wantExit), res.exit)
				row, err := c.repo.FindCommandByID(id)
				require.NoError(t, err)
				require.Equal(t, new(wantExit), row.ExitCode)
				detail, err = c.GetCommand(ctx, fixtureID, id)
				require.NoError(t, err)
				require.Equal(t, row.ExitCode, detail.ExitCode)
				history, _, err = c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
				require.NoError(t, err)
				require.Equal(t, detail, history[1])
				require.Empty(t, c.pendingCommands)
			})
		})
	}
}
