package applecontainer

import (
	"context"
	"errors"
	"io"
	"reflect"
	"strings"
	"testing"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestCreatePinsLocalImageUsesWholeCPUAndRollsBackNothingOnValidation(t *testing.T) {
	r := &scriptedRunner{t: t}
	var id string
	state := "stopped"
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}):
			_, _ = io.WriteString(out, `[{"ID":"sha256:img","Configuration":{"Name":"node:24","Descriptor":{"Digest":"sha256:img"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"},"Size":55}]}]`)
		case len(args) >= 1 && args[0] == "create":
			id = args[4]
			if !reflect.DeepEqual(args[len(args)-4:], []string{"--tty", "node:24", "-c", `trap 'exit 0' TERM INT; sleep infinity & wait "$!"`}) {
				t.Errorf("create argv tail = %#v", args)
			}
			if args[0] != "create" || !reflect.DeepEqual(args[1:4], []string{"--max-concurrent-downloads", "0", "--name"}) || !validID(args[4]) {
				t.Errorf("unowned create ID in argv %#v", args)
			}
			for i := 0; i < len(args); i++ {
				if args[i] == "--cpus" && args[i+1] != "2" {
					t.Errorf("cpus argv = %#v", args)
				}
			}
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, strings.NewReplacer(`"CPUs":1`, `"CPUs":2`, "1073741824", "536870912").Replace(listJSON(id, state, "[]")))
		case reflect.DeepEqual(args, []string{"start", id}):
			state = "running"
		default:
			t.Fatalf("unrecognized CLI argv: %#v", args)
		}
		return nil
	}
	c, _ := testClient(t, r)
	req := appleCreateRequest("node:24")
	req.Resources = &runtimeio.ResourceLimits{CPUs: 2, Memory: 512}
	created, err := c.Create(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	defer c.clearTimer(created.ID)
	adoptAppleCreation(t, c, created.ID)
	if len(r.calls) != 5 {
		t.Fatalf("CLI calls = %d, want image lookup/create/list/start/list", len(r.calls))
	}
	before := len(r.calls)
	for _, cpu := range []float64{1.5, 0.5, 5, -1} {
		req.Resources = &runtimeio.ResourceLimits{CPUs: cpu}
		_, err := c.Create(context.Background(), req)
		if err == nil {
			t.Errorf("fractional/out-of-range CPU %v accepted", cpu)
		}
	}
	if len(r.calls) != before {
		t.Fatal("invalid CPU request reached Apple CLI")
	}
}

func TestCreateRejectsImageMissAndHostileInputBeforeMutation(t *testing.T) {
	r := &scriptedRunner{t: t}
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		if !reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}) {
			t.Fatalf("unexpected CLI call for invalid input: %#v", args)
		}
		_, _ = io.WriteString(out, `[]`)
		return nil
	}
	c, _ := testClient(t, r)
	for _, req := range []runtimeio.CreateSandboxRequest{
		{Image: "-danger"}, {Image: "missing:latest"}, {Image: "node:24", Env: []string{"SECRET"}},
		{Image: "node:24", Env: []string{"BAD KEY=value"}}, {Image: "node:24", Ports: []string{"1/tcp"}},
	} {
		req.PublicID, req.ImageRoot = fixturePublicID, fixtureImageRoot
		_, err := c.Create(context.Background(), req)
		if err == nil {
			t.Errorf("invalid or absent local image accepted: %+v", req)
		}
	}
	if len(r.calls) != 1 {
		t.Fatalf("invalid requests ran mutation commands: %#v", r.calls)
	}
}

func TestCreateStopsWhenLocalIndexDisappearsBeforeRetry(t *testing.T) {
	const ref = "opensbx.invalid/cache@sha256:9a96afedb91d48be2b089c97664045acd8832fbe6ccac336876fa93ff58cd7fe"
	// Trimmed 1.7.1 image list: the native index ID is not the manifest digest.
	const local = `[{"configuration":{"descriptor":{"digest":"sha256:ab76bf71fbedcbf67a54dc5f37b0acefd68b1ba090d93f752f8e27c9961a685c"},"name":"` + ref + `"},
		"id":"ab76bf71fbedcbf67a54dc5f37b0acefd68b1ba090d93f752f8e27c9961a685c",
		"variants":[{"digest":"sha256:9a96afedb91d48be2b089c97664045acd8832fbe6ccac336876fa93ff58cd7fe","platform":{"architecture":"arm64","os":"linux","variant":"v8"}}]}]`
	attempts := 0
	r := &scriptedRunner{t: t}
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch args[0] {
		case "image":
			if !reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}) {
				t.Fatalf("unexpected image operation %v", args)
			}
			if attempts == 0 {
				_, _ = io.WriteString(out, local)
				return nil
			}
			_, _ = io.WriteString(out, `[]`)
		case "create":
			attempts++
			return exitStatusError(1)
		case "list":
			_, _ = io.WriteString(out, `[]`)
		default:
			t.Fatalf("unexpected CLI command %v", args)
		}
		return nil
	}
	c, _ := testClient(t, r)
	_, err := c.Create(t.Context(), appleCreateRequest(ref))
	if !errors.Is(err, sandbox.ErrImageNotFound) || attempts != 1 {
		t.Fatalf("create after local index removal: attempts=%d error=%v", attempts, err)
	}
}

func TestCreateFailureDeletesOnlyTheNewOwnedContainer(t *testing.T) {
	r := &scriptedRunner{t: t}
	created := make([]string, 0, 3)
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}):
			_, _ = io.WriteString(out, `[{"ID":"sha256:img","Configuration":{"Name":"node:24","Descriptor":{"Digest":"sha256:img"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"},"Size":55}]}]`)
		case len(args) == 19 && args[0] == "create":
			id := args[4]
			if !validID(id) || !reflect.DeepEqual(args[1:4], []string{"--max-concurrent-downloads", "0", "--name"}) {
				t.Fatalf("create did not use a generated ID: %#v", args)
			}
			created = append(created, id)
		case len(args) == 2 && args[0] == "start":
			if len(created) == 0 || args[1] != created[len(created)-1] {
				t.Fatalf("start targeted unrelated resource: %#v", args)
			}
			return errors.New("simulated start failure")
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			id := created[len(created)-1]
			_, _ = io.WriteString(out, listJSON(id, "stopped", "[]"))
		case len(args) == 3 && reflect.DeepEqual(args[:2], []string{"delete", "--force"}):
			if args[2] != created[len(created)-1] {
				t.Fatalf("rollback targeted unrelated container: %#v", args)
			}
		default:
			t.Fatalf("unexpected create/rollback argv: %#v", args)
		}
		return nil
	}
	c, _ := testClient(t, r)
	if _, err := c.Create(context.Background(), appleCreateRequest("node:24")); err == nil {
		t.Fatal("create unexpectedly succeeded after start failures")
	}
	if len(created) != 3 {
		t.Fatalf("create retries = %d, want exactly 3", len(created))
	}
	for _, id := range created {
		if !validID(id) {
			t.Errorf("invalid generated ID %q", id)
		}
	}
}

func TestCreatePinsCanonicalOpenSBXCacheReferenceWithoutNativePull(t *testing.T) {
	const ref = "opensbx.invalid/cache@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	runner := &scriptedRunner{t: t}
	var nativeID string
	state := "stopped"
	runner.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}):
			_, _ = io.WriteString(out, `[{"ID":"sha256:native-index","Configuration":{"Name":"`+ref+`","Descriptor":{"Digest":"sha256:native-index"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"},"Size":1}]}]`)
		case len(args) == 19 && args[0] == "create":
			if !reflect.DeepEqual(args[1:4], []string{"--max-concurrent-downloads", "0", "--name"}) {
				t.Fatalf("create download guard/identity args=%v", args)
			}
			nativeID = args[4]
			if !validID(nativeID) || args[len(args)-3] != ref {
				t.Fatalf("create did not pin exact cache reference: %#v", args)
			}
		case len(args) == 2 && args[0] == "start" && args[1] == nativeID:
			state = "running"
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, strings.Replace(listJSON(nativeID, state, "[]"), "node:24", ref, 1))
		default:
			t.Fatalf("unexpected native command; image pull must not be invoked: %#v", args)
		}
		return nil
	}
	client, _ := testClient(t, runner)
	created, err := client.Create(context.Background(), appleCreateRequest(ref))
	if err != nil {
		t.Fatal(err)
	}
	if nativeID == "" || created.ID != nativeID {
		t.Fatalf("Create response=%+v native ID=%q", created, nativeID)
	}
	defer client.clearTimer(created.ID)
	adoptAppleCreation(t, client, created.ID)
	if len(runner.calls) != 5 {
		t.Fatalf("native calls=%v, want image lookup/create/list/start/list", runner.calls)
	}
}

func TestCreateClassifiesMissingVminitOfflineAndDoesNotRetry(t *testing.T) {
	const imageRef = "opensbx.invalid/cache@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
	const diagnostic = "Error: maximum number of concurrent downloads must be greater than 0, got 0"
	runner := &scriptedRunner{t: t}
	createAttempts := 0
	runner.run = func(args []string, _ io.Reader, out, stderr io.Writer) error {
		switch {
		case reflect.DeepEqual(args, []string{"image", "list", "--format", "json"}):
			_, _ = io.WriteString(out, `[{"ID":"sha256:native","Configuration":{"Name":"`+imageRef+`","Descriptor":{"Digest":"sha256:native"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"},"Size":1}]}]`)
		case len(args) == 19 && args[0] == "create":
			createAttempts++
			_, _ = io.WriteString(stderr, diagnostic)
			return exitStatusError(1)
		case reflect.DeepEqual(args, []string{"list", "--all", "--format", "json"}):
			_, _ = io.WriteString(out, `[]`)
		default:
			t.Fatalf("unexpected CLI command after offline classification: %#v", args)
		}
		return nil
	}
	client, _ := testClient(t, runner)
	_, err := client.Create(context.Background(), appleCreateRequest(imageRef))
	if !errors.Is(err, errOfflineImageUnavailable) {
		t.Fatalf("offline sentinel=%v want %v", err, errOfflineImageUnavailable)
	}
	if strings.Contains(err.Error(), diagnostic) {
		t.Fatalf("native diagnostic leaked through safe offline error: %v", err)
	}
	if createAttempts != 1 {
		t.Fatalf("offline create attempts=%d want single attempt", createAttempts)
	}
}
