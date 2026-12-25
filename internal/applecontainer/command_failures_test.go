package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"testing"
	"testing/synctest"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestCommandStartFailureRetainsHistoryAndEvictsOnlyOldestFinishedLogs(t *testing.T) {
	r := expectCLI(t, inventoryStep(listJSON(fixtureID, "running", "[]")))
	c, repo, _ := lifecycleFixture(t, r)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	for i := 0; i < maxTrackedCommands; i++ {
		id := fmt.Sprintf("cmd_%d", i)
		done := make(chan struct{})
		if i == 1 || i == 2 {
			close(done)
		}
		c.commands[id] = &runningCommand{sandboxID: fixtureID, done: done, detail: runtimeio.CommandDetail{ID: id, StartedAt: int64(i)}}
	}
	req := runtimeio.ExecCommandRequest{Command: "echo", Args: []string{"two words"}, Cwd: "/guest dir", Env: map[string]string{"Z": "a b", "A": "1"}}
	r.startFn = func(args []string, _ io.Reader, _, _ io.Writer) (Process, error) {
		require.Equal(t, []string{"exec", "--interactive", "--workdir=/guest dir", fixtureID}, args[:4])
		require.Equal(t, []string{"A=1", "Z=a b", "", "echo", "two words"}, args[len(args)-5:])
		return nil, errors.New("private transport path")
	}
	_, err := c.ExecCommand(t.Context(), fixtureID, req)
	require.EqualError(t, err, "CLI execution failed")
	require.Zero(t, c.pendingCommands)
	require.Contains(t, c.commands, "cmd_0")
	require.NotContains(t, c.commands, "cmd_1")
	require.Contains(t, c.commands, "cmd_2")
	history, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Len(t, history, 1)
	id := history[0].ID
	detail, err := c.WaitCommand(t.Context(), fixtureID, id)
	require.NoError(t, err)
	require.Equal(t, history[0], detail)
	require.Equal(t, req.Args, detail.Args)
	require.Equal(t, req.Cwd, detail.Cwd)
	require.Equal(t, new(125), detail.ExitCode)
	require.NotNil(t, detail.FinishedAt)
	_, err = c.KillCommand(t.Context(), fixtureID, id, 15)
	require.ErrorIs(t, err, sandbox.ErrCommandFinished)
	_, err = c.GetCommandLogs(t.Context(), fixtureID, id)
	require.ErrorContains(t, err, "no longer retained")
}

func TestCommandHistoryRequiresReadableOwnership(t *testing.T) {
	c, repo, db := lifecycleFixture(t, expectCLI(t))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	pool, err := db.DB()
	require.NoError(t, err)
	require.NoError(t, pool.Close())
	history, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
	require.ErrorContains(t, err, "database is closed")
	require.Nil(t, history)
}

func TestCommandLookupAndSignalRefuseUnconfirmedIdentity(t *testing.T) {
	r := expectCLI(t, inventoryStep(listJSON(fixtureID, "stopped", "[]")),
		inventoryStep(listJSON(fixtureID, "running", "[]")))
	c, repo, _ := lifecycleFixture(t, r)
	row := fixtureOwner()
	require.NoError(t, repo.CreateOwnership(row))
	require.NoError(t, repo.SaveCommand(database.Command{ID: "cmd", SandboxID: row.ID, Name: "sleep"}))
	ctx := t.Context()
	_, _, err := c.StreamCommandLogs(ctx, fixtureID, "missing")
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	_, err = c.GetCommand(ctx, fixtureID, "missing")
	require.ErrorIs(t, err, sandbox.ErrCommandNotFound)
	_, err = c.WaitCommand(ctx, fixtureID, "cmd")
	require.ErrorContains(t, err, "no longer retained")
	detail, err := c.GetCommand(ctx, fixtureID, "cmd")
	require.NoError(t, err)
	require.True(t, detail.Unobserved)
	history, _, err := c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Equal(t, []runtimeio.CommandDetail{detail}, history)
	kill := func(signal int) error {
		_, err := c.KillCommand(ctx, fixtureID, "cmd", signal)
		return err
	}
	require.ErrorContains(t, kill(0), "invalid Linux signal")
	require.ErrorContains(t, kill(65), "invalid Linux signal")
	require.ErrorContains(t, kill(15), "not tracked")
	cmd := &runningCommand{sandboxID: fixtureID, done: make(chan struct{}), detail: runtimeio.CommandDetail{ID: "cmd", Name: "sleep"}}
	c.commands["cmd"] = cmd
	history, _, err = c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
	require.NoError(t, err)
	require.Equal(t, []runtimeio.CommandDetail{cmd.detail}, history)
	require.ErrorContains(t, kill(15), "identity is not ready")
	cmd.pid, cmd.start = "77", "123"
	require.ErrorIs(t, kill(15), sandbox.ErrNotRunning)
	run := r.run
	r.run = func(args []string, in io.Reader, out, stderr io.Writer) error {
		if args[0] == "exec" {
			require.Equal(t, []string{"exec", fixtureID, "/bin/sh", "-c", signalWrapper, "opensbx-signal", "77", "123", "15"}, args)
			return exitStatusError(124)
		}
		return run(args, in, out, stderr)
	}
	require.ErrorContains(t, kill(15), "signal was not confirmed")
	close(cmd.done)
	cmd.persistErr = errors.New("completion write failed")
	require.ErrorIs(t, kill(15), sandbox.ErrCommandFinished)
	_, err = c.GetCommandLogs(ctx, fixtureID, "cmd")
	require.ErrorIs(t, err, cmd.persistErr)
	_, _, err = c.ListCommands(ctx, fixtureID, sandbox.CommandPage{Limit: 50})
	require.ErrorIs(t, err, cmd.persistErr)
}

func TestCommandHistoryUnavailablePreventsLaunchAndPropagatesReadErrors(t *testing.T) {
	c, repo, db := lifecycleFixture(t, expectCLI(t, inventoryStep(listJSON(fixtureID, "stopped", "[]")),
		inventoryStep(listJSON(fixtureID, "running", "[]"))))
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	req := runtimeio.ExecCommandRequest{Command: "true"}
	_, err := c.ExecCommand(t.Context(), fixtureID, req)
	require.ErrorIs(t, err, sandbox.ErrNotRunning)
	require.NoError(t, db.Migrator().DropTable(&database.Command{}))
	_, err = c.ExecCommand(t.Context(), fixtureID, req)
	require.ErrorContains(t, err, "no such table")
	require.Zero(t, c.pendingCommands)
	require.Empty(t, c.commands)
	_, err = c.GetCommand(t.Context(), fixtureID, "cmd")
	require.ErrorContains(t, err, "no such table")
	_, _, err = c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
	require.ErrorContains(t, err, "no such table")
}

func TestHandshakeFailsClosedOnReservedPIDOrBrokenInput(t *testing.T) {
	for _, tc := range []struct{ pid, message string }{
		{"1", "invalid guest PID identity"},
		{"42", "guest command handshake failed"},
	} {
		t.Run(tc.message, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, process, _ := activeCommandRunner(t, fixtureID)
				var input io.Reader
				start, run := r.start, r.run
				r.start = func(args []string, in io.Reader, out, stderr io.Writer) (Process, error) {
					input = in
					if tc.pid == "42" {
						require.NoError(t, in.(*os.File).Close())
					}
					return start(args, in, out, stderr)
				}
				r.run = func(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
					if len(args) == 7 && args[5] == "opensbx-identity" {
						_, err := fmt.Fprintf(out, "%s %s 12345\n", strings.TrimPrefix(args[6], "/tmp/opensbx-"), tc.pid)
						return err
					}
					return run(ctx, args, in, out, stderr)
				}
				c := handshakeClient(t, r)
				_, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "true"})
				require.NotNil(t, input)
				if tc.pid == "1" {
					// The wrapper must see EOF without a token before it exits.
					data, readErr := io.ReadAll(input)
					require.NoError(t, readErr)
					require.Empty(t, data)
				}
				require.NoError(t, process.Kill())
				require.ErrorContains(t, err, tc.message)
				// Wait for the process waiter and completion write.
				synctest.Wait()
				history, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
				require.NoError(t, err)
				require.Len(t, history, 1)
				require.NotNil(t, history[0].FinishedAt)
			})
		})
	}
}

func TestLogWriteWakesAllWaitingReadersEvenOnOverwrite(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &boundedBuffer{limit: 4, tail: true}
		done := make(chan struct{})
		defer close(done)
		type result struct {
			data string
			err  error
		}
		reads := make(chan result, 2)
		readers := []*logReader{
			{buffer: b, done: done, closed: make(chan struct{})},
			{buffer: b, done: done, closed: make(chan struct{})},
		}
		for _, chunk := range []string{"a", "bcde", "fghij"} {
			for _, r := range readers {
				go func() {
					buf := make([]byte, 8)
					n, err := r.Read(buf)
					reads <- result{string(buf[:n]), err}
				}()
			}
			synctest.Wait()
			require.Empty(t, reads)
			_, err := io.WriteString(b, chunk)
			require.NoError(t, err)
			// Both reads must finish without advancing time or closing done.
			synctest.Wait()
			require.Len(t, reads, len(readers))
			for range readers {
				got := <-reads
				if len(chunk) > b.limit {
					require.ErrorIs(t, got.err, sandbox.ErrLogTruncated)
				} else {
					require.NoError(t, got.err)
					require.Equal(t, chunk, got.data)
				}
			}
		}
	})
}

func TestLogReaderFollowsRollingTailAndCloseInterruptsBlockedRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := &boundedBuffer{limit: 5, tail: true}
		r := &logReader{buffer: b, done: make(chan struct{}), closed: make(chan struct{})}
		n, err := r.Read(nil)
		require.NoError(t, err)
		require.Zero(t, n)
		_, err = io.WriteString(b, "abcd")
		require.NoError(t, err)
		buf := make([]byte, 3)
		_, err = io.ReadFull(r, buf)
		require.NoError(t, err)
		require.Equal(t, "abc", string(buf))
		_, err = io.WriteString(b, "efg")
		require.NoError(t, err)
		buf = make([]byte, 4)
		_, err = io.ReadFull(r, buf)
		require.NoError(t, err)
		require.Equal(t, "defg", string(buf))
		result := make(chan error, 1)
		go func() { _, err := r.Read(buf); result <- err }()
		synctest.Wait()
		require.NoError(t, r.Close())
		require.ErrorIs(t, <-result, io.ErrClosedPipe)
	})
}
