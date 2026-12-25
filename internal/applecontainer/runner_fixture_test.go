package applecontainer

import (
	"context"
	"errors"
	"io"
	"opensbx/internal/testsupport"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"

	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

const (
	fixtureID        = "opensbx-0123456789abcdef0123456789abcdef"
	fixturePublicID  = "sbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	fixtureImageRoot = "sha256:root"
)

func appleOwner(id string) database.Sandbox {
	return database.Sandbox{
		ID: id, Name: id, NativeID: id, RuntimeKind: "container", AttemptToken: id,
		ImageRoot: fixtureImageRoot, Security: testsupport.CompatiblePolicy(),
	}
}

// A public ID distinct from the native ID exercises both repository views.
func fixtureOwner() database.Sandbox {
	row := appleOwner(fixtureID)
	row.ID, row.Name = fixturePublicID, "fixture"
	return row
}

func appleCreateRequest(image string) runtimeio.CreateSandboxRequest {
	return runtimeio.CreateSandboxRequest{PublicID: fixturePublicID, ImageRoot: fixtureImageRoot, Image: image, Security: *testsupport.CompatiblePolicy()}
}

func adoptAppleCreation(t *testing.T, c *Client, nativeID string) *database.Sandbox {
	t.Helper()
	row, err := c.repo.FindByNativeID(nativeID)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, fixturePublicID, row.ID)
	require.Equal(t, fixtureImageRoot, row.ImageRoot)
	require.NoError(t, c.AdoptCreation(t.Context(), *row))
	return row
}

func lifecycleFixture(t *testing.T, runner Runner) (*Client, *database.Repository, *gorm.DB) {
	t.Helper()
	db := database.New(":memory:")
	repo := database.NewRepository(db)
	now := time.Date(2035, 3, 4, 5, 6, 7, 0, time.UTC)
	c := New(repo, runner, func() time.Time { return now })
	cleanupAppleTestClient(t, c, db)
	return c, repo, db
}

// For synchronous calls with fixed argv, check both order and completeness.
type cliStep struct {
	argv, output string
	err          error
}

func inventoryStep(payload string) cliStep {
	return cliStep{argv: "list --all --format json", output: payload}
}

func expectCLI(t *testing.T, steps ...cliStep) *scriptedRunner {
	t.Helper()
	t.Cleanup(func() {
		if len(steps) != 0 {
			t.Errorf("missing CLI call: %s", steps[0].argv)
		}
	})
	return &scriptedRunner{t: t, run: func(args []string, _ io.Reader, out, _ io.Writer) error {
		require.NotEmpty(t, steps, "unexpected CLI call: %v", args)
		step := steps[0]
		steps = steps[1:]
		require.Equal(t, strings.Fields(step.argv), args)
		_, err := io.WriteString(out, step.output)
		require.NoError(t, err)
		return step.err
	}}
}

// synchronizedRunner records argv safely across concurrent backend operations.
// It accepts only commands explicitly handled by the test callback.
type synchronizedRunner struct {
	t     *testing.T
	mu    sync.Mutex
	calls [][]string
	run   func(context.Context, []string, io.Reader, io.Writer, io.Writer) error
	start func([]string, io.Reader, io.Writer, io.Writer) (Process, error)
}

func (r *synchronizedRunner) Run(ctx context.Context, args []string, in io.Reader, out, stderr io.Writer) error {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	fn := r.run
	r.mu.Unlock()
	if fn == nil {
		r.t.Fatalf("unexpected CLI argv: %#v", args)
	}
	return fn(ctx, args, in, out, stderr)
}
func (r *synchronizedRunner) Start(args []string, in io.Reader, out, stderr io.Writer) (Process, error) {
	r.mu.Lock()
	r.calls = append(r.calls, append([]string(nil), args...))
	fn := r.start
	r.mu.Unlock()
	if fn == nil {
		r.t.Fatalf("unexpected asynchronous CLI start: %#v", args)
		return nil, errors.New("unexpected Start")
	}
	return fn(args, in, out, stderr)
}
func (r *synchronizedRunner) count(args []string) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, call := range r.calls {
		if reflect.DeepEqual(call, args) {
			n++
		}
	}
	return n
}
