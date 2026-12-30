package applecontainer

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

type call struct {
	args  []string
	input string
}

// scriptedRunner rejects every command unless the test explicitly handles its exact argv.
type scriptedRunner struct {
	t       *testing.T
	calls   []call
	run     func([]string, io.Reader, io.Writer, io.Writer) error
	startFn func([]string, io.Reader, io.Writer, io.Writer) (Process, error)
}

func (r *scriptedRunner) Run(_ context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
	var b []byte
	if in != nil {
		b, _ = io.ReadAll(in)
	}
	r.calls = append(r.calls, call{append([]string(nil), args...), string(b)})
	if r.run == nil {
		r.t.Fatalf("unexpected CLI argv: %#v", args)
	}
	return r.run(args, strings.NewReader(string(b)), out, stderr)
}
func (r *scriptedRunner) Start(args []string, in io.Reader, out, stderr io.Writer) (Process, error) {
	r.calls = append(r.calls, call{append([]string(nil), args...), ""})
	if r.startFn == nil {
		r.t.Fatalf("unexpected CLI Start argv: %#v", args)
	}
	return r.startFn(args, in, out, stderr)
}

func testClient(t *testing.T, runner Runner) (*Client, *database.Repository) {
	t.Helper()
	db := database.New(":memory:")
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	repo := database.NewRepository(db)
	return New(repo, runner, time.Now), repo
}

func listJSON(id, state string, ports string) string {
	return `[{"Configuration":{"ID":"` + id + `","Labels":{"io.opensbx.managed":"` + id + `"},"Image":{"Reference":"node:24"},"Resources":{"CPUs":1,"MemoryInBytes":1073741824},"PublishedPorts":` + ports + `},"Status":{"State":"` + state + `","StartedDate":"2026-09-26T00:00:00Z"}}]`
}

func TestDateStringAcceptsNativeTextAndFoundationEpochValues(t *testing.T) {
	var textual json.RawMessage = []byte(`"2026-09-26T12:00:00Z"`)
	if got := dateString(textual); got != "2026-09-26T12:00:00Z" {
		t.Fatalf("text date = %q", got)
	}
	var numeric json.RawMessage = []byte(`0`)
	if got := dateString(numeric); got != "2001-01-01T00:00:00Z" {
		t.Fatalf("Foundation epoch date = %q", got)
	}
	var invalid json.RawMessage = []byte(`null`)
	if got := dateString(invalid); got != "" {
		t.Fatalf("invalid date = %q, want empty", got)
	}
}

func TestFileOperationsUseLiteralGuestArgumentsAndPropagateFailures(t *testing.T) {
	id := "opensbx-0123456789abcdef0123456789abcdef"
	r := &scriptedRunner{t: t}
	var listed = listJSON(id, "running", "[]")
	r.run = func(args []string, in io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, listed)
		case len(args) == 8 && args[0] == "exec" && args[1] == "--interactive" && args[2] == id && args[3] == "/bin/sh" && args[4] == "-c" && args[6] == "opensbx-file" && strings.HasSuffix(args[5], `cat > "$1"`):
			if args[7] != "-strange;$(touch nope)" {
				t.Errorf("path was not passed as a positional argument: %#v", args)
			}
			if args[5] != runtimeio.FilePath+runtimeio.MakeParentsScript+` && cat > "$1"` {
				t.Errorf("unexpected fixed guest script %q", args[5])
			}
			b, _ := io.ReadAll(in)
			if string(b) != "" {
				t.Errorf("empty write sent %q", b)
			}
		case len(args) == 8 && args[0] == "exec" && args[1] == "--interactive" && args[2] == id && args[3] == "/bin/sh" && args[4] == "-c" && args[6] == "opensbx-file" && args[5] == runtimeio.FilePath+runtimeio.ReadFileScript:
			_, _ = io.WriteString(out, "file data")
		default:
			t.Fatalf("unexpected CLI argv: %#v", args)
		}
		return nil
	}
	c, repo := testClient(t, r)
	if err := repo.Save(appleOwner(id)); err != nil {
		t.Fatal(err)
	}
	if err := c.WriteFile(context.Background(), id, "-strange;$(touch nope)", ""); err != nil {
		t.Fatal(err)
	}
	got, err := c.ReadFile(context.Background(), id, "-strange;$(touch nope)")
	if err != nil || got != "file data" {
		t.Fatalf("ReadFile() = %q, %v", got, err)
	}
	if err := c.WriteFile(context.Background(), id, "x", strings.Repeat("x", outputLimit+1)); err == nil {
		t.Fatal("oversize file accepted")
	}
}

type fallbackInventoryRunner struct {
	*scriptedRunner
	err error
}

func (r fallbackInventoryRunner) snapshots(context.Context) ([]containerInfo, error) {
	return nil, r.err
}

func TestInventoryOnlyFallsBackForUnavailableTransport(t *testing.T) {
	r := &fallbackInventoryRunner{scriptedRunner: &scriptedRunner{t: t, run: func(_ []string, _ io.Reader, out, _ io.Writer) error {
		_, err := io.WriteString(out, listJSON(fixtureID, "running", "[]"))
		return err
	}}}
	c, _ := testClient(t, r)
	r.err = io.ErrUnexpectedEOF
	if _, err := c.inventory(t.Context()); !errors.Is(err, r.err) || len(r.calls) != 0 {
		t.Fatalf("unexpected retry of malformed reply: %v", err)
	}
	r.err = errInventoryUnavailable
	if all, err := c.inventory(t.Context()); err != nil || all[fixtureID].Status.State != "running" || len(r.calls) != 1 {
		t.Fatalf("inventory fallback: %v", err)
	}
}

func TestLookupEnforcesRepositoryOwnershipAndExactCLIID(t *testing.T) {
	id := "opensbx-0123456789abcdef0123456789abcdef"
	r := &scriptedRunner{t: t}
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		if !reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}) {
			t.Fatalf("unexpected lookup argv %#v", args)
		}
		_, _ = io.WriteString(out, `[ {"Configuration":{"ID":"other","Labels":{"io.opensbx.managed":"other"},"Resources":{"CPUs":1,"MemoryInBytes":100}},"Status":{"State":"running"}} ]`)
		return nil
	}
	c, repo := testClient(t, r)
	if err := repo.Save(appleOwner(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Inspect(context.Background(), id); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("unlisted owned ID error = %v, want not found", err)
	}
	if _, err := c.Inspect(context.Background(), "../../etc/passwd"); !errors.Is(err, sandbox.ErrNotFound) {
		t.Fatalf("invalid ID error = %v", err)
	}
}

func TestAppleHealthRequiresExactServiceAndVersionSchema(t *testing.T) {
	for _, tc := range []struct {
		name, payload string
		wantErr       bool
	}{
		{"valid", `{"status":"running","client":{"version":"1.4.1"},"server":{"version":"1.4.1"}}`, false},
		{"current", `{"client":{"appName":"container","version":"1.7.1"},"host":{"architecture":"arm64"},"server":{"appName":"container-apiserver","version":"1.7.1"},"status":"running"}`, false},
		{"mixed pair", `{"status":"running","client":{"version":"1.7.1"},"server":{"version":"1.4.1"}}`, true},
		{"unvalidated pair", `{"status":"running","client":{"version":"1.7.2"},"server":{"version":"1.7.2"}}`, true},
		{"missing server", `{"status":"running","client":{"version":"1.7.1"}}`, true},
		{"stopped", `{"status":"stopped","client":{"version":"1.4.1"},"server":{"version":"1.4.1"}}`, true},
		{"wrong version", `{"status":"running","client":{"version":"1.4.0"},"server":{"version":"1.4.1"}}`, true},
		{"malformed", `{`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &scriptedRunner{t: t, run: func(args []string, _ io.Reader, out, _ io.Writer) error {
				if !reflect.DeepEqual(args, []string{"system", "status", "--format", "json"}) {
					t.Fatalf("unexpected health argv %#v", args)
				}
				_, _ = io.WriteString(out, tc.payload)
				return nil
			}}
			c, _ := testClient(t, r)
			err := c.Ping(context.Background())
			if (err != nil) != tc.wantErr {
				t.Fatalf("Ping() error = %v, wantErr %v", err, tc.wantErr)
			}
			if tc.name == "stopped" && (err == nil || !strings.Contains(err.Error(), "container system start")) {
				t.Fatalf("stopped-service error = %v, want a container system start instruction", err)
			}
			if tc.name == "wrong version" && (err == nil || !strings.Contains(err.Error(), "https://github.com/apple/container/releases")) {
				t.Fatalf("wrong-version error = %v, want official upgrade guidance", err)
			}
		})
	}
}

func TestClientUsesInjectedClockForDeterministicLifecycleTiming(t *testing.T) {
	clock := time.Date(2026, time.September, 26, 12, 30, 0, 0, time.UTC)
	_, repo := testClient(t, &scriptedRunner{t: t})
	client := New(repo, &scriptedRunner{t: t}, func() time.Time { return clock })
	if got := client.now(); !got.Equal(clock) {
		t.Fatalf("injected clock=%s want %s", got, clock)
	}
}
