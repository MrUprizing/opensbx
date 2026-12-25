package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestCommandWrapperPreservesEnvironmentAndIdentity(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires a POSIX shell")
	}
	root := t.TempDir()
	dir := filepath.Join(root, "state")
	// Supply a Linux-style stat record on hosts without procfs.
	require.NoError(t, os.WriteFile(filepath.Join(root, "stat"), []byte("123 (sh) S "+strings.Repeat("0 ", 18)+"456\n"), 0600))
	wrapper := strings.Replace(commandWrapper, "/proc/$$/stat", "./stat", 1)
	cmd := exec.CommandContext(t.Context(), "/bin/sh", "-c", "umask 022\n"+wrapper, "wrapper", dir, "nonce", "",
		"/bin/sh", "-c", `test ! -e state || exit 1; : > payload; printf '%s\n' "$$" "$dir" "$token" "$stat" "$rest" "$start" "$gate" "$1"`, "guest", "a b")
	cmd.Dir = root
	cmd.Env = append(os.Environ(), "dir=d", "token=t", "stat=s", "rest=r", "start=u", "gate=g", "PATH=/missing")
	gate, err := cmd.StdinPipe()
	require.NoError(t, err)
	defer gate.Close()
	var out strings.Builder
	cmd.Stdout, cmd.Stderr = &out, &out
	require.NoError(t, cmd.Start())
	require.Eventually(t, func() bool {
		identity, err := os.ReadFile(filepath.Join(dir, "identity"))
		return err == nil && string(identity) == fmt.Sprintf("nonce %d 456\n", cmd.Process.Pid)
	}, 3*time.Second, 10*time.Millisecond)
	_, err = io.WriteString(gate, "nonce\n")
	require.NoError(t, err)
	require.NoError(t, cmd.Wait(), out.String())
	require.Equal(t, fmt.Sprintf("%d\nd\nt\ns\nr\nu\ng\na b\n", cmd.Process.Pid), out.String())
	info, err := os.Stat(filepath.Join(root, "payload"))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0644), info.Mode().Perm())

	failed := exec.CommandContext(t.Context(), "/bin/sh", "-c", wrapper, "wrapper", dir, "nonce", "", "false")
	failed.Dir = root
	require.Error(t, failed.Run())
	require.Equal(t, 125, failed.ProcessState.ExitCode())
	require.NoDirExists(t, dir)
}

func TestWrappedPayloadRestoresOverridesAndInheritedValues(t *testing.T) {
	var info containerInfo
	info.Configuration.InitProcess.Environment = []string{"PWD=/original", "SHLVL=19"}
	req := runtimeio.ExecCommandRequest{Command: "a=b", Args: []string{"", "SHLVL=1"}, Env: map[string]string{"PWD": "/a b", "IFS": ""}}
	require.Equal(t, []string{"SHLVL=19", "IFS=", "PWD=/a b", "", "a=b", "", "SHLVL=1"}, wrappedPayload(nil, info, req))
}

type exitStatusError int

func (e exitStatusError) Error() string { return fmt.Sprintf("exit status %d", int(e)) }
func (e exitStatusError) ExitCode() int { return int(e) }

type immediateProcess struct{ err error }

func (p immediateProcess) Wait() error { return p.err }
func (immediateProcess) Kill() error   { return nil }

func commandHandshakeRunner(t *testing.T, sandbox, mode string) (*synchronizedRunner, *controlledProcess) {
	t.Helper()
	process := newControlledProcess()
	identityDir := ""
	token := ""
	r := &synchronizedRunner{t: t}
	r.run = func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, listJSON(sandbox, "running", "[]"))
			return nil
		case len(args) == 7 && args[0] == "exec" && args[1] == sandbox && args[2] == "/bin/sh" && args[3] == "-c" && args[4] == `command -p cat "$1/identity"` && args[5] == "opensbx-identity":
			if args[6] != identityDir {
				return fmt.Errorf("identity script used unexpected directory %q", args[6])
			}
			switch mode {
			case "invalid":
				_, _ = io.WriteString(out, "wrong-command-token 300 55\n")
				return nil
			case "timeout":
				return errors.New("identity file not yet visible")
			default:
				_, _ = fmt.Fprintf(out, "%s 300 55\n", token)
				return nil
			}
		default:
			return fmt.Errorf("unrecognized handshake argv %#v", args)
		}
	}
	r.start = func(args []string, _ io.Reader, _ io.Writer, _ io.Writer) (Process, error) {
		if len(args) != 11 || args[0] != "exec" || args[1] != "--interactive" || args[2] != sandbox || args[3] != "/bin/sh" || args[4] != "-c" || args[5] != commandWrapper || args[6] != "opensbx-command" {
			return nil, fmt.Errorf("unrecognized command start argv %#v", args)
		}
		identityDir, token = args[7], args[8]
		return process, nil
	}
	return r, process
}

// Keep the database and process waiter in the same synctest bubble. The tests
// exercise command persistence without tying the handshake to disk latency.
func handshakeClient(t *testing.T, r Runner) *Client {
	t.Helper()
	db := database.New(":memory:")
	pool, err := db.DB()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pool.Close()) })
	repo := database.NewRepository(db)
	require.NoError(t, repo.CreateOwnership(fixtureOwner()))
	return New(repo, r, time.Now)
}

func TestExecCommandAllowsIdentityPublicationAndRetriesSlowGuests(t *testing.T) {
	for _, tc := range []struct {
		publishAfter time.Duration
		wantProbes   int
	}{
		{2 * time.Millisecond, 1},
		{20 * time.Millisecond, 2},
	} {
		t.Run(tc.publishAfter.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, process := commandHandshakeRunner(t, fixtureID, "success")
				defer process.Kill()
				c := handshakeClient(t, r)
				run := r.run
				start := time.Now()
				probes := 0
				r.run = func(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
					if args[0] == "exec" {
						probes++
						if time.Since(start) < tc.publishAfter {
							return errors.New("identity not yet published")
						}
					}
					return run(ctx, args, in, out, stderr)
				}
				detail, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "true"})
				require.NoError(t, err)
				require.Nil(t, detail.ExitCode)
				require.Equal(t, tc.wantProbes, probes)
				require.Less(t, time.Since(start), tc.publishAfter+25*time.Millisecond)
				require.NoError(t, process.Kill())
				synctest.Wait()
			})
		})
	}
}

func TestExecCommandRejectsInvalidGuestIdentity(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, process := commandHandshakeRunner(t, fixtureID, "invalid")
		c := handshakeClient(t, r)
		_, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "echo"})
		require.NoError(t, process.Kill())
		require.ErrorContains(t, err, "invalid guest command identity")
		synctest.Wait()
	})
}

func TestExecCommandRejectsCLIExitBeforeTokenRelease(t *testing.T) {
	for _, exit := range []error{nil, exitStatusError(17)} {
		t.Run(fmt.Sprint(exit), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r, _ := commandHandshakeRunner(t, fixtureID, "early-exit")
				r.start = func(_ []string, _ io.Reader, _, stderr io.Writer) (Process, error) {
					_, _ = io.WriteString(stderr, "sensitive CLI diagnostic")
					return immediateProcess{err: exit}, nil
				}
				c := handshakeClient(t, r)
				started := time.Now()
				detail, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "exit"})
				require.ErrorContains(t, err, "payload was not released")
				require.Zero(t, detail)
				require.Less(t, time.Since(started), 2*time.Second)
				history, _, err := c.ListCommands(t.Context(), fixtureID, sandbox.CommandPage{Limit: 50})
				require.NoError(t, err)
				require.Len(t, history, 1)
				require.Equal(t, new(125), history[0].ExitCode)
				require.NotNil(t, history[0].FinishedAt)
				_, err = c.GetCommandLogs(t.Context(), fixtureID, history[0].ID)
				require.ErrorIs(t, err, errCommandNotRetained)
			})
		})
	}
}

func TestCLIExitInterruptsPendingIdentityProbe(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, process := commandHandshakeRunner(t, fixtureID, "success")
		c := handshakeClient(t, r)
		run := r.run
		r.run = func(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
			if args[0] == "exec" {
				require.NoError(t, process.Kill())
				<-ctx.Done()
				return ctx.Err()
			}
			return run(ctx, args, in, out, stderr)
		}
		started := time.Now()
		detail, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "true"})
		require.ErrorContains(t, err, "payload was not released")
		require.Zero(t, detail)
		require.Less(t, time.Since(started), time.Second)
	})
}

type guestExitProcess struct{ *controlledProcess }

func (p guestExitProcess) Wait() error {
	<-p.finished
	return exitStatusError(17)
}

func TestCommandExitAfterTokenReleaseKeepsGuestStatus(t *testing.T) {
	r, process := commandHandshakeRunner(t, fixtureID, "success")
	start := r.start
	r.start = func(args []string, in io.Reader, out, stderr io.Writer) (Process, error) {
		_, err := start(args, in, out, stderr)
		return guestExitProcess{process}, err
	}
	c := handshakeClient(t, r)
	defer process.Kill()
	detail, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "exit"})
	require.NoError(t, err)
	require.NoError(t, process.Kill())
	waited, err := c.WaitCommand(t.Context(), fixtureID, detail.ID)
	require.NoError(t, err)
	require.Equal(t, new(17), waited.ExitCode)
}

func TestExecCommandHandshakeTimeoutKillsAttachedCLIWithoutReleasingPayload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r, process := commandHandshakeRunner(t, fixtureID, "timeout")
		c := handshakeClient(t, r)
		started := time.Now()
		_, err := c.ExecCommand(t.Context(), fixtureID, runtimeio.ExecCommandRequest{Command: "sleep"})
		require.ErrorContains(t, err, "handshake timed out")
		require.True(t, process.isKilled())
		require.Equal(t, 10*time.Second, time.Since(started))
		synctest.Wait()
	})
}
