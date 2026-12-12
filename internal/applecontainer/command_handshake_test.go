package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
)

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
		case len(args) == 7 && args[0] == "exec" && args[1] == sandbox && args[2] == "/bin/sh" && args[3] == "-c" && args[4] == `cat "$1/identity"` && args[5] == "opensbx-identity":
			if args[6] != identityDir {
				return fmt.Errorf("identity script used unexpected directory %q", args[6])
			}
			switch mode {
			case "invalid":
				_, _ = io.WriteString(out, "wrong-command-token 300 55\n")
				return nil
			case "early-exit", "timeout":
				return errors.New("identity file not yet visible")
			default:
				_, _ = fmt.Fprintf(out, "%s 300 55\n", token)
				return nil
			}
		case len(args) == 7 && args[0] == "exec" && args[1] == sandbox && args[2] == "/bin/sh" && args[3] == "-c" && args[4] == `rm -f "$1/identity" "$1/identity.tmp"; rmdir "$1"` && args[5] == "opensbx-cleanup":
			return nil
		default:
			return fmt.Errorf("unrecognized handshake argv %#v", args)
		}
	}
	r.start = func(args []string, _ io.Reader, _ io.Writer, _ io.Writer) (Process, error) {
		if len(args) != 10 || args[0] != "exec" || args[1] != "--interactive" || args[2] != sandbox || args[3] != "/bin/sh" || args[4] != "-c" || args[5] != commandWrapper || args[6] != "opensbx-command" {
			return nil, fmt.Errorf("unrecognized command start argv %#v", args)
		}
		identityDir, token = args[7], args[8]
		if mode == "timeout" {
			return process, nil
		}
		if mode == "early-exit" {
			return immediateProcess{err: exitStatusError(17)}, nil
		}
		return process, nil
	}
	return r, process
}

func TestExecCommandRejectsInvalidGuestIdentity(t *testing.T) {
	const sandbox = "opensbx-16161616161616161616161616161616"
	r, process := commandHandshakeRunner(t, sandbox, "invalid")
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: sandbox, Name: sandbox}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecCommand(context.Background(), sandbox, runtimeio.ExecCommandRequest{Command: "echo"}); err == nil || !strings.Contains(err.Error(), "invalid guest command identity") {
		t.Fatalf("invalid handshake identity error = %v", err)
	}
	_ = process.Kill()
}

func TestExecCommandReturnsEarlyGuestExitWithoutWaitingForHandshakeTimeout(t *testing.T) {
	const sandbox = "opensbx-17171717171717171717171717171717"
	r, _ := commandHandshakeRunner(t, sandbox, "early-exit")
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: sandbox, Name: sandbox}); err != nil {
		t.Fatal(err)
	}
	started := time.Now()
	detail, err := c.ExecCommand(context.Background(), sandbox, runtimeio.ExecCommandRequest{Command: "exit"})
	if err != nil || detail.ExitCode == nil || *detail.ExitCode != 17 {
		t.Fatalf("early exit result=%+v err=%v", detail, err)
	}
	if time.Since(started) > 2*time.Second {
		t.Fatal("completed guest process waited for the full command identity timeout")
	}
}

func TestExecCommandHandshakeTimeoutKillsAttachedCLIWithoutReleasingPayload(t *testing.T) {
	const sandbox = "opensbx-18181818181818181818181818181818"
	r, process := commandHandshakeRunner(t, sandbox, "timeout")
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: sandbox, Name: sandbox}); err != nil {
		t.Fatal(err)
	}
	errDone := make(chan error, 1)
	go func() {
		_, err := c.ExecCommand(context.Background(), sandbox, runtimeio.ExecCommandRequest{Command: "sleep"})
		errDone <- err
	}()
	select {
	case err := <-errDone:
		if err == nil || !strings.Contains(err.Error(), "handshake timed out") {
			t.Fatalf("handshake result = %v", err)
		}
		if !process.isKilled() {
			t.Fatal("handshake timeout did not kill attached CLI")
		}
	case <-time.After(12 * time.Second):
		t.Fatal("command identity handshake exceeded its bounded 10-second timeout")
	}
}
