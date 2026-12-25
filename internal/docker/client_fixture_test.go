package docker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"opensbx/internal/testsupport"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	moby "github.com/moby/moby/client"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
)

type dockerAPIFixture struct {
	mu                sync.Mutex
	t                 *testing.T
	db                *gorm.DB
	handlers          map[string]http.HandlerFunc
	fail              map[string]int
	failAfterMutation map[string]int
	// Sequential responses allow a preflight inspect to succeed and the
	// post-mutation inspect to fail without changing state from a test goroutine.
	responses              map[string][]int
	requests               []string
	execOptions            []string
	execCreates            []dockerExecCreate
	execRecords            map[string]dockerExecRecord
	execCount              int
	containerEnv           []string
	guestProcesses         map[int]fakeGuestProcess
	signalTargets          []int
	signalHelperStdout     string
	signalHelperStderr     string
	probeExitCode          int
	probeStdout            string
	probeStderr            string
	probeCreateStatus      int
	probeCreateError       string
	probeStartStatus       int
	probeBlock             bool
	probeAttachEntered     chan struct{}
	payloadPreamble        string
	signalNoAck            bool
	createBody             container.Config
	createHost             container.HostConfig
	runscRegistered        bool
	xfsQuota               bool
	defaultRuntime         string
	inspectRuntimes        []string
	containerID            string
	containerLabels        map[string]string
	containerHostPort      string
	running                bool
	paused                 bool
	stdin                  []byte
	execStdin              bool
	statsBody              string
	pullBody               string
	attachBody             string
	directExecStdout       []byte
	directExecStderr       []byte
	directExecExitCode     int
	directExecExitCodes    []int
	directExecInspectCount int
	directExecBlockEntered chan struct{}
	directExecBlockRelease chan struct{}
	stopDone               chan struct{}
	blockStopRequests      bool
	stopEntered            chan struct{}
	cacheDigest            string
	cacheTag               string
	cacheNativeID          string
	cacheLoaded            bool
	loadedArchive          []byte
	cacheSavedArchive      []byte
	cacheLoadBody          string
	cacheInspectID         string
	cacheSaveMode          string
	cacheSaveEntered       chan struct{}
	cacheSaveRelease       chan struct{}
	execStartup            *execStartupFixture
	execCreateEntered      chan struct{}
	releaseExecCreate      chan struct{}
	execCreateBarrierUsed  bool
}

type dockerExecCreate struct {
	ID         string
	Kind       string
	Cmd        []string
	Env        []string
	WorkingDir string
}

type dockerExecRecord struct {
	Kind     string
	Nonce    string
	ExitCode int
	Cmd      []string
}

type fakeGuestProcess struct {
	Start   uint64
	Running bool
}

type execStartupFixture struct {
	payloadStartEntered          chan struct{}
	releasePayloadStart          chan struct{}
	payloadStarted               chan struct{}
	payloadStartFailed           chan struct{}
	finishPayload                chan struct{}
	startEnteredOnce             sync.Once
	startedOnce                  sync.Once
	startFailedOnce              sync.Once
	finishOnce                   sync.Once
	identityEnteredOnce          sync.Once
	releaseIdentityOnce          sync.Once
	signalAttachOnce             sync.Once
	releaseStartOnce             sync.Once
	runningReleaseOnce           sync.Once
	pidReleaseOnce               sync.Once
	releaseSignalOnce            sync.Once
	payloadStartFailure          bool
	payloadWaitForRunningRelease bool
	payloadFinishOnStart         bool
	blockSignalAttach            bool
	payloadWaitForPIDRelease     bool
	payloadRunning               bool
	payloadWasStarted            bool
	payloadPID                   int
	payloadExitCode              int
	payloadInspectCalls          int
	signalExecExitCode           int
	signalExecCreates            int
	prematureSignals             int
	signalAttachEntered          chan struct{}
	releaseSignalAttach          chan struct{}
	payloadRunningReady          chan struct{}
	releasePayloadRunning        chan struct{}
	payloadPIDReady              chan struct{}
	releasePayloadPID            chan struct{}
	payloadPreamble              string
	payloadPreambleChunks        [][]byte
	payloadStderrTail            []byte
	guestPID                     int
	guestStart                   uint64
	blockPayloadIdentity         bool
	identityEntered              chan struct{}
	releaseIdentity              chan struct{}
}

func newDockerFixture(t *testing.T) (*Client, *dockerAPIFixture) {
	return newDockerFixtureWithRoundTripper(t, nil)
}

func fixtureOwner(publicID, nativeID, name string) database.Sandbox {
	return database.Sandbox{
		ID: publicID, NativeID: nativeID, Name: name, RuntimeKind: "docker",
		Isolation: "default", AttemptToken: "attempt-" + nativeID, ImageRoot: "sha256:root",
		Security: testsupport.CompatiblePolicy(),
	}
}

func fixtureCreateRequest(t *testing.T, image string) runtimeio.CreateSandboxRequest {
	t.Helper()
	id, err := sandbox.NewID()
	require.NoError(t, err)
	return runtimeio.CreateSandboxRequest{
		PublicID: string(id), Image: image, ImageRoot: "sha256:root",
		Security: *testsupport.CompatiblePolicy(),
	}
}

func adoptFixtureCreation(t *testing.T, ctx context.Context, c *Client, id string) *database.Sandbox {
	t.Helper()
	row, err := c.repo.FindByNativeID(id)
	require.NoError(t, err)
	require.NotNil(t, row)
	require.NoError(t, c.AdoptCreation(ctx, *row))
	return row
}

func newOwnedFixture(t *testing.T) (*Client, *dockerAPIFixture) {
	t.Helper()
	c, f := newDockerFixture(t)
	seedDockerLifecycleOwner(t, c, f.containerID)
	return c, f
}

func seedDockerLifecycleOwner(t *testing.T, c *Client, id string) {
	t.Helper()
	require.NoError(t, c.repo.CreateOwnership(fixtureOwner("public", id, "demo")))
}

func dockerJSON(body string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, body) }
}

var errFixtureQuery = errors.New("fixture owner lookup failed")

func (f *dockerAPIFixture) failSandboxQuery(n int32) {
	f.t.Helper()
	var reads atomic.Int32
	require.NoError(f.t, f.db.Callback().Query().Before("gorm:query").Register("fixture:owner", func(tx *gorm.DB) {
		if tx.Statement.Table == "sandboxes" && reads.Add(1) == n {
			tx.AddError(errFixtureQuery)
		}
	}))
}

func newDockerFixtureWithRoundTripper(t *testing.T, roundTripper http.RoundTripper) (*Client, *dockerAPIFixture) {
	t.Helper()
	fixture := &dockerAPIFixture{t: t, fail: map[string]int{}, containerID: "container-1", running: true, stopDone: make(chan struct{}, 8), execRecords: make(map[string]dockerExecRecord), guestProcesses: make(map[int]fakeGuestProcess)}
	fixture.containerLabels = map[string]string{ownerLabel: "attempt-" + fixture.containerID}
	server := httptest.NewServer(http.HandlerFunc(fixture.serveHTTP))
	t.Cleanup(server.Close)
	dockerHost := strings.TrimPrefix(server.URL, "http://")
	options := []moby.Opt{
		moby.WithHost("tcp://" + dockerHost),
		moby.WithScheme("http"),
		moby.WithAPIVersion("1.53"),
	}
	if roundTripper != nil {
		options = append(options, moby.WithHTTPClient(&http.Client{Transport: roundTripper}))
	}
	cli, err := moby.New(options...)
	if err != nil {
		t.Fatalf("create Docker SDK client: %v", err)
	}
	db := database.New(":memory:")
	fixture.db = db
	fixture.handlers = make(map[string]http.HandlerFunc)
	sqlDB, err := db.DB()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sqlDB.Close() })
	dc := &Client{cli: cli, repo: database.NewRepository(db).NativeView()}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		dc.Shutdown(ctx)
		_ = cli.Close()
	})
	return dc, fixture
}

func writeTruncatedImageSave(t *testing.T, w http.ResponseWriter, body []byte, declared int64) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Error("Docker fixture response writer does not support hijacking")
		return
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack Docker image-save response: %v", err)
		return
	}
	_, _ = fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Type: application/x-tar\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", declared)
	_, _ = buffered.Write(body)
	_ = buffered.Flush()
	_ = connection.Close()
}

func writeBlockedImageSave(t *testing.T, w http.ResponseWriter, body []byte, entered, release chan struct{}) {
	t.Helper()
	hijacker, ok := w.(http.Hijacker)
	if !ok {
		t.Error("Docker fixture response writer does not support hijacking")
		return
	}
	connection, buffered, err := hijacker.Hijack()
	if err != nil {
		t.Errorf("hijack blocked Docker image-save response: %v", err)
		return
	}
	_, _ = fmt.Fprintf(buffered, "HTTP/1.1 200 OK\r\nContent-Type: application/x-tar\r\nContent-Length: %d\r\nConnection: close\r\n\r\n", len(body))
	cut := len(body) / 2
	_, _ = buffered.Write(body[:cut])
	_ = buffered.Flush()
	if entered != nil {
		close(entered)
	}
	if release != nil {
		<-release
	}
	_, _ = buffered.Write(body[cut:])
	_ = buffered.Flush()
	_ = connection.Close()
}

func classifyDockerFixtureExec(cmd []string) string {
	if len(cmd) >= 4 && cmd[0] == "/bin/sh" && cmd[1] == "-c" {
		switch cmd[3] {
		case "opensbx-probe":
			return "probe"
		case "opensbx-command":
			return "payload"
		case "opensbx-signal":
			return "signal"
		}
	}
	return "direct"
}

func dockerOutputFrame(stream byte, payload []byte) []byte {
	frame := make([]byte, 8+len(payload))
	frame[0] = stream
	binary.BigEndian.PutUint32(frame[4:8], uint32(len(payload)))
	copy(frame[8:], payload)
	return frame
}
