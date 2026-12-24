package applecontainer

import (
	"context"
	"errors"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"gorm.io/gorm"
)

func TestCommandTrackingRejects129thActiveCommand(t *testing.T) {
	id := "opensbx-12121212121212121212121212121212"
	r := &synchronizedRunner{t: t, run: func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		if !reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}) {
			return fmt.Errorf("unexpected argv %#v", args)
		}
		_, _ = io.WriteString(out, listJSON(id, "running", "[]"))
		return nil
	}}
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	for n := 0; n < maxTrackedCommands; n++ {
		commandID := fmt.Sprintf("cmd_%03d", n)
		c.commands[commandID] = &runningCommand{sandboxID: id, done: make(chan struct{}), detail: runtimeio.CommandDetail{ID: commandID, StartedAt: int64(n)}}
	}
	if _, err := c.ExecCommand(context.Background(), id, runtimeio.ExecCommandRequest{Command: "echo"}); err == nil || !strings.Contains(err.Error(), "maximum 128") {
		t.Fatalf("129th active command error = %v", err)
	}
	if len(c.commands) != maxTrackedCommands {
		t.Fatalf("active tracked command count changed to %d", len(c.commands))
	}
	delete(c.commands, "cmd_000")
	if err := c.reserveCommand("pending", &commandRegistration{ready: make(chan struct{})}); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ExecCommand(t.Context(), id, runtimeio.ExecCommandRequest{Command: "echo"}); err == nil || !strings.Contains(err.Error(), "maximum 128") {
		t.Fatalf("129th command with one pending registration error = %v", err)
	}
}

func TestCommandLogAPIReturnsNewest256KiBPerStream(t *testing.T) {
	id := "opensbx-13131313131313131313131313131313"
	commandID := "cmd_bounded"
	c, repo := testClient(t, &synchronizedRunner{t: t})
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCommand(database.Command{ID: commandID, SandboxID: id, Name: "writer", Args: "[]"}); err != nil {
		t.Fatal(err)
	}
	stdout := &boundedBuffer{limit: commandLogLimit, tail: true}
	stderr := &boundedBuffer{limit: commandLogLimit, tail: true}
	_, _ = io.WriteString(stdout, "discarded"+strings.Repeat("o", commandLogLimit-4)+"TAIL")
	_, _ = io.WriteString(stderr, "discarded"+strings.Repeat("e", commandLogLimit-4)+"LAST")
	done := make(chan struct{})
	close(done)
	c.commands[commandID] = &runningCommand{sandboxID: id, detail: runtimeio.CommandDetail{ID: commandID}, stdout: stdout, stderr: stderr, done: done}
	logs, err := c.GetCommandLogs(context.Background(), id, commandID)
	wantOut := strings.Repeat("o", commandLogLimit-4) + "TAIL"
	wantErr := strings.Repeat("e", commandLogLimit-4) + "LAST"
	if err != nil || logs.Stdout != wantOut || logs.Stderr != wantErr {
		t.Fatalf("bounded command logs lengths=%d/%d err=%v", len(logs.Stdout), len(logs.Stderr), err)
	}
	outReader, errReader, err := c.StreamCommandLogs(context.Background(), id, commandID)
	if err != nil {
		t.Fatal(err)
	}
	defer outReader.Close()
	defer errReader.Close()
	frame := make([]byte, commandLogLimit+1)
	n, err := outReader.Read(frame)
	if n != 0 || !errors.Is(err, sandbox.ErrLogTruncated) {
		t.Fatalf("stdout stream after retention loss returned bytes=%d err=%v; want truncation", n, err)
	}
	n, err = errReader.Read(frame)
	if n != 0 || !errors.Is(err, sandbox.ErrLogTruncated) {
		t.Fatalf("stderr stream after retention loss returned bytes=%d err=%v; want truncation", n, err)
	}
}

func TestRemoveKillsAttachedCLIWaitAndDoesNotRunGuestCleanupAfterSandboxDeletion(t *testing.T) {
	const sandbox = "opensbx-14141414141414141414141414141414"
	r, process, cleanup := activeCommandRunner(t, sandbox)
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: sandbox, Name: sandbox}); err != nil {
		t.Fatal(err)
	}
	command, err := c.ExecCommand(context.Background(), sandbox, runtimeio.ExecCommandRequest{Command: "sleep"})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tracked := c.commands[command.ID]
	c.mu.Unlock()
	if err := c.Remove(context.Background(), sandbox); err != nil {
		t.Fatal(err)
	}
	if !process.isKilled() {
		t.Fatal("Remove did not kill the attached CLI process after deleting its guest")
	}
	select {
	case <-tracked.done:
	case <-time.After(2 * time.Second):
		t.Fatal("attached process Wait did not complete after Remove")
	}
	select {
	case <-cleanup:
		t.Fatal("guest cleanup exec ran after the sandbox had already been deleted")
	default:
	}
	row, err := repo.FindByID(sandbox)
	if err != nil || row != nil {
		t.Fatalf("sandbox row after Remove = %+v, %v", row, err)
	}
}

func TestRemoveDoesNotLeaveCommandHistoryWhenSandboxDeletionFails(t *testing.T) {
	const id = "opensbx-19191919191919191919191919191919"
	r := &synchronizedRunner{t: t, run: func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, listJSON(id, "running", "[]"))
		case reflect.DeepEqual(args, []string{"delete", "--force", id}):
		default:
			return fmt.Errorf("unexpected removal argv %#v", args)
		}
		return nil
	}}
	db := database.New(":memory:")
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	repo := database.NewRepository(db)
	c := New(repo, r, time.Now)
	if err := repo.Save(database.Sandbox{ID: id, Name: id}); err != nil {
		t.Fatal(err)
	}
	if err := repo.SaveCommand(database.Command{ID: "cmd-1", SandboxID: id, Name: "echo"}); err != nil {
		t.Fatal(err)
	}
	failure := errors.New("injected sandbox deletion failure")
	if err := db.Callback().Delete().Before("gorm:delete").Register("test:sandbox-delete-failure", func(tx *gorm.DB) {
		if tx.Statement.Table == "sandboxes" {
			tx.AddError(failure)
		}
	}); err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(context.Background(), id); !errors.Is(err, failure) {
		t.Fatalf("Remove() error = %v; want sandbox deletion failure", err)
	}
	row, err := repo.FindByID(id)
	if err != nil || row == nil {
		t.Fatalf("sandbox ownership after failed metadata deletion = %+v, %v; want row retained", row, err)
	}
	commands, err := repo.FindCommandsBySandbox(id)
	if err != nil {
		t.Fatal(err)
	}
	if len(commands) != 1 || commands[0].ID != "cmd-1" {
		t.Fatalf("command history after failed metadata deletion = %+v; want original command retained", commands)
	}
	ops, err := repo.Operations("container")
	if err != nil || len(ops) != 1 || ops[0].Kind != "delete" {
		t.Fatalf("delete intent after failed metadata transaction=%+v err=%v", ops, err)
	}
	if err := db.Callback().Delete().Remove("test:sandbox-delete-failure"); err != nil {
		t.Fatal(err)
	}
	if err := c.recovery.Run(context.Background(), ops[0].ID); err != nil {
		t.Fatalf("same-process retry worker = %v", err)
	}
	if row, err := repo.FindByID(id); err != nil || row != nil {
		t.Fatalf("successful retry left ownership row=%+v err=%v", row, err)
	}
	ops, err = repo.Operations("container")
	if err != nil || len(ops) != 0 {
		t.Fatalf("successful retry retained delete intent=%+v err=%v", ops, err)
	}
}

func TestShutdownStopsSandboxAndKillsAttachedCLIWithoutGuestCleanup(t *testing.T) {
	const sandbox = "opensbx-15151515151515151515151515151515"
	r, process, cleanup := activeCommandRunner(t, sandbox)
	c, repo := testClient(t, r)
	if err := repo.Save(database.Sandbox{ID: sandbox, Name: sandbox}); err != nil {
		t.Fatal(err)
	}
	command, err := c.ExecCommand(context.Background(), sandbox, runtimeio.ExecCommandRequest{Command: "sleep"})
	if err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	tracked := c.commands[command.ID]
	c.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	c.Shutdown(ctx)
	if !process.isKilled() {
		t.Fatal("Shutdown did not kill attached CLI process")
	}
	select {
	case <-tracked.done:
	case <-time.After(2 * time.Second):
		t.Fatal("attached command Wait did not finish on Shutdown")
	}
	select {
	case <-cleanup:
		t.Fatal("guest cleanup ran after shutdown")
	default:
	}
}

func activeCommandRunner(t *testing.T, sandbox string) (*synchronizedRunner, *controlledProcess, chan struct{}) {
	t.Helper()
	process := newControlledProcess()
	cleanup := make(chan struct{}, 1)
	tokenToPID := map[string]string{}
	var stateMu sync.Mutex
	state := "running"
	r := &synchronizedRunner{t: t}
	r.run = func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			stateMu.Lock()
			current := state
			stateMu.Unlock()
			_, _ = io.WriteString(out, listJSON(sandbox, current, "[]"))
		case len(args) == 7 && args[0] == "exec" && args[1] == sandbox && args[2] == "/bin/sh" && args[3] == "-c" && args[4] == `command -p cat "$1/identity"` && args[5] == "opensbx-identity":
			dir := args[6]
			for token, pid := range tokenToPID {
				if strings.HasSuffix(dir, token) {
					_, _ = fmt.Fprintf(out, "%s %s 12345\n", token, pid)
					return nil
				}
			}
			return fmt.Errorf("unknown command identity dir %q", dir)
		case len(args) == 3 && args[0] == "delete" && args[1] == "--force" && args[2] == sandbox:
		case reflect.DeepEqual(args, []string{"stop", sandbox}):
			stateMu.Lock()
			state = "stopped"
			stateMu.Unlock()
		case len(args) == 7 && args[0] == "exec" && args[1] == sandbox && args[2] == "/bin/sh" && args[3] == "-c" && args[4] == `rm -f "$1/identity" "$1/identity.tmp"; rmdir "$1"` && args[5] == "opensbx-cleanup":
			cleanup <- struct{}{}
		default:
			return fmt.Errorf("unknown command lifecycle argv %#v", args)
		}
		return nil
	}
	r.start = func(args []string, _ io.Reader, _ io.Writer, _ io.Writer) (Process, error) {
		if len(args) != 11 || args[0] != "exec" || args[1] != "--interactive" || args[2] != sandbox || args[5] != commandWrapper || args[6] != "opensbx-command" {
			return nil, fmt.Errorf("unexpected attached command argv %#v", args)
		}
		tokenToPID[args[8]] = "321"
		return process, nil
	}
	return r, process, cleanup
}
