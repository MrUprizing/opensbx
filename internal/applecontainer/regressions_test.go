package applecontainer

import (
	"context"
	"fmt"
	"io"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"opensbx/internal/database"
)

func TestStatsForOneSandboxDoesNotBlockUnrelatedLifecycleOperation(t *testing.T) {
	a := "opensbx-aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	b := "opensbx-bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	entered := make(chan struct{})
	release := make(chan struct{})
	stopCompleted := make(chan struct{})
	var releaseOnce sync.Once
	releaseStats := func() { releaseOnce.Do(func() { close(release) }) }
	var stateMu sync.Mutex
	state := map[string]string{a: "running", b: "running"}
	r := &synchronizedRunner{t: t}
	r.run = func(ctx context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			stateMu.Lock()
			sA, sB := state[a], state[b]
			stateMu.Unlock()
			_, _ = io.WriteString(out, "["+strings.TrimSuffix(strings.TrimPrefix(listJSON(a, sA, "[]"), "["), "]")+","+strings.TrimSuffix(strings.TrimPrefix(listJSON(b, sB, "[]"), "["), "]")+"]")
		case reflect.DeepEqual(args, []string{"stats", "--no-stream", "--format", "json", a}):
			select {
			case <-entered:
			default:
				close(entered)
			}
			select {
			case <-release:
			case <-ctx.Done():
				return ctx.Err()
			}
			_, _ = io.WriteString(out, `[{"id":"`+a+`","cpuUsageUsec":2,"memoryUsageBytes":1,"memoryLimitBytes":2,"numProcesses":1}]`)
		case reflect.DeepEqual(args, []string{"stats", "--no-stream", "--format", "json", b}):
			_, _ = io.WriteString(out, `[{"id":"`+b+`","cpuUsageUsec":2,"memoryUsageBytes":1,"memoryLimitBytes":2,"numProcesses":1}]`)
		case reflect.DeepEqual(args, []string{"stop", b}):
			stateMu.Lock()
			state[b] = "stopped"
			stateMu.Unlock()
			close(stopCompleted)
		default:
			return fmt.Errorf("unrecognized exact CLI argv: %#v", args)
		}
		return nil
	}
	c, repo := testClient(t, r)
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	statsDone := make(chan error, 1)
	stopDone := make(chan error, 1)
	var statsStarted, stopStarted bool
	var statsJoined, stopJoined bool
	t.Cleanup(func() {
		releaseStats()
		if statsStarted && !statsJoined {
			select {
			case <-statsDone:
			case <-time.After(time.Second):
				t.Errorf("Stats goroutine did not exit during cleanup")
			}
		}
		if stopStarted && !stopJoined {
			select {
			case <-stopDone:
			case <-time.After(time.Second):
				t.Errorf("Stop goroutine did not exit during cleanup")
			}
		}
	})
	for _, id := range []string{a, b} {
		if err := repo.Save(appleOwner(id)); err != nil {
			t.Fatal(err)
		}
	}
	base := time.Now()
	tick := 0
	clockMu := sync.Mutex{}
	c.now = func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		tick++
		return base.Add(time.Duration(tick) * time.Second)
	}
	statsStarted = true
	go func() { _, err := c.Stats(ctx, a); statsDone <- err }()
	select {
	case <-entered:
	case <-ctx.Done():
		t.Fatal("Stats did not reach its blocked first sample")
	}
	stopStarted = true
	go func() { stopDone <- c.Stop(ctx, b) }()
	var stopErr error
	completedBeforeRelease := false
	select {
	case stopErr = <-stopDone:
		completedBeforeRelease = true
		stopJoined = true
	case <-ctx.Done():
	}
	releaseStats()
	var statsErr error
	select {
	case statsErr = <-statsDone:
		statsJoined = true
	case <-ctx.Done():
		t.Fatal("Stats did not finish after releasing sample")
	}
	if !completedBeforeRelease {
		select {
		case stopErr = <-stopDone:
			stopJoined = true
		case <-ctx.Done():
			t.Fatal("unrelated Stop remained blocked after stats release")
		}
		t.Fatalf("Stats held the global lifecycle lock while waiting for CLI samples; unrelated Stop completed only after release (Stop error: %v)", stopErr)
	}
	if statsErr != nil {
		t.Errorf("Stats() = %v", statsErr)
	}
	if stopErr != nil {
		t.Errorf("Stop(unrelated sandbox) = %v", stopErr)
	}
	select {
	case <-stopCompleted:
	default:
		t.Fatal("Stop did not reach the exact sandbox B CLI endpoint")
	}
}

func TestListUsesOneOwnedInventorySnapshotAndPreservesMissingRows(t *testing.T) {
	existing := "opensbx-cccccccccccccccccccccccccccccccc"
	missing := "opensbx-dddddddddddddddddddddddddddddddd"
	r := &synchronizedRunner{t: t, run: func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		if !reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}) {
			return fmt.Errorf("unexpected list argv %#v", args)
		}
		_, _ = io.WriteString(out, listJSON(existing, "running", `[{"HostPort":23456,"ContainerPort":3000,"Proto":"tcp","Count":1}]`))
		return nil
	}}
	c, repo := testClient(t, r)
	present, absent := appleOwner(existing), appleOwner(missing)
	present.Name, present.Ports = "present", database.JSONMap{"3000/tcp": "23456"}
	absent.Name, absent.ImageRoot, absent.Ports = "absent", "sha256:missing", database.JSONMap{"8080/tcp": "28080"}
	for _, row := range []database.Sandbox{present, absent} {
		if err := repo.Save(row); err != nil {
			t.Fatal(err)
		}
	}
	got, err := c.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("List() returned %d entries, want both repository rows: %+v", len(got), got)
	}
	byID := map[string]struct {
		state, name string
		ports       []string
	}{}
	for _, item := range got {
		byID[item.ID] = struct {
			state, name string
			ports       []string
		}{item.State, item.Name, item.Ports}
	}
	if item := byID[existing]; item.state != "running" || item.name != "present" || !reflect.DeepEqual(item.ports, []string{"3000/tcp"}) {
		t.Errorf("owned live entry = %+v", item)
	}
	if item := byID[missing]; item.state != "removed" || item.name != "absent" || !reflect.DeepEqual(item.ports, []string{"8080/tcp"}) {
		t.Errorf("missing entry = %+v", item)
	}
	if got := r.count([]string{"list", "--all", "--format", "json"}); got != 1 {
		t.Errorf("full inventory CLI calls = %d, want one shared snapshot", got)
	}
	for _, id := range []string{existing, missing} {
		row, err := repo.FindByID(id)
		if err != nil || row == nil {
			t.Errorf("List mutated/deleted persisted row %s: row=%+v err=%v", id, row, err)
		}
	}
}

func TestListReturnsOwnershipErrorForRepositoryIDClaimedByDifferentContainer(t *testing.T) {
	id := "opensbx-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	r := &synchronizedRunner{t: t, run: func(_ context.Context, args []string, _ io.Reader, out, _ io.Writer) error {
		if !reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}) {
			return fmt.Errorf("unexpected argv %#v", args)
		}
		payload := listJSON(id, "running", "[]")
		payload = strings.Replace(payload, `"io.opensbx.managed":"`+id+`"`, `"io.opensbx.managed":"some-other-owner"`, 1)
		_, _ = io.WriteString(out, payload)
		return nil
	}}
	c, repo := testClient(t, r)
	if err := repo.Save(appleOwner(id)); err != nil {
		t.Fatal(err)
	}
	if _, err := c.List(context.Background()); err == nil || !strings.Contains(err.Error(), "ownership label") {
		t.Fatalf("List() ownership mismatch error = %v", err)
	}
	if r.count([]string{"list", "--all", "--format", "json"}) != 1 {
		t.Fatal("ownership check did not use one inventory snapshot")
	}
}
