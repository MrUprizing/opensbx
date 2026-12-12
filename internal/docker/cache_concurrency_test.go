package docker

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"opensbx/internal/runtimeio"
)

func TestDockerMaterializeDoesNotSerializeDifferentImageCacheExports(t *testing.T) {
	imageA := dockerCacheTestImage(t)
	imageB := dockerCacheTestImage(t)
	if imageA.ManifestDigest == imageB.ManifestDigest {
		t.Fatal("independent cache-lock fixture images unexpectedly share a manifest")
	}
	clientA, fixtureA, archiveA := seedDockerCacheFixture(t, imageA)
	clientB, _, _ := seedDockerCacheFixture(t, imageB)

	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	fixtureA.mu.Lock()
	fixtureA.cacheSaveMode = "block-reader"
	fixtureA.cacheSaveEntered = entered
	fixtureA.cacheSaveRelease = release
	fixtureA.cacheSavedArchive = archiveA
	fixtureA.mu.Unlock()

	ctxA, cancelA := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelA()
	doneA := make(chan error, 1)
	go func() {
		_, err := clientA.Materialize(ctxA, imageA)
		doneA <- err
	}()
	ownerFinished := false
	defer func() {
		unblock()
		if !ownerFinished {
			select {
			case err := <-doneA:
				if err != nil {
					t.Errorf("blocked image A cleanup: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("blocked image A materialization did not exit during cleanup")
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("image A did not reach the deterministic blocked archive export")
	}

	ctxB, cancelB := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelB()
	doneB := make(chan error, 1)
	go func() {
		_, err := clientB.Materialize(ctxB, imageB)
		doneB <- err
	}()
	var imageBErr error
	imageBFinishedWhileAWasBlocked := false
	select {
	case imageBErr = <-doneB:
		imageBFinishedWhileAWasBlocked = true
	case <-time.After(2 * time.Second):
	}
	unblock()
	imageAErr := <-doneA
	ownerFinished = true
	if !imageBFinishedWhileAWasBlocked {
		select {
		case imageBErr = <-doneB:
		case <-time.After(5 * time.Second):
			t.Fatal("independent image B did not exit after releasing image A")
		}
	}
	if imageAErr != nil {
		t.Fatalf("image A materialization failed after release: %v", imageAErr)
	}
	if imageBErr != nil {
		t.Fatalf("independent image B materialization failed: %v", imageBErr)
	}
	if !imageBFinishedWhileAWasBlocked {
		t.Fatal("image B cache materialization serialized behind the unrelated blocked image A export")
	}
}

func TestDockerMaterializeCancelsSameImageWaiterWithoutNativeRequests(t *testing.T) {
	image := dockerCacheTestImage(t)
	client, fixture, archive := seedDockerCacheFixture(t, image)
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	fixture.mu.Lock()
	fixture.cacheSaveMode = "block-reader"
	fixture.cacheSaveEntered = entered
	fixture.cacheSaveRelease = release
	fixture.cacheSavedArchive = archive
	fixture.mu.Unlock()

	ownerCtx, cancelOwner := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOwner()
	ownerDone := make(chan error, 1)
	go func() {
		_, err := client.Materialize(ownerCtx, image)
		ownerDone <- err
	}()
	ownerFinished := false
	defer func() {
		unblock()
		if !ownerFinished {
			select {
			case err := <-ownerDone:
				if err != nil {
					t.Errorf("blocked owner cleanup: %v", err)
				}
			case <-time.After(5 * time.Second):
				t.Error("blocked same-image owner did not exit during cleanup")
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("owner did not reach the deterministic blocked archive export")
	}

	fixture.mu.Lock()
	requestsBeforeWaiter := len(fixture.requests)
	fixture.mu.Unlock()
	waiterCtx, cancelWaiter := context.WithCancel(context.Background())
	waiterStarted := make(chan struct{})
	waiterDone := make(chan error, 1)
	go func() {
		close(waiterStarted)
		_, err := client.Materialize(waiterCtx, image)
		waiterDone <- err
	}()
	<-waiterStarted
	cancelWaiter()

	var waiterErr error
	waiterReturnedPromptly := false
	select {
	case waiterErr = <-waiterDone:
		waiterReturnedPromptly = true
	case <-time.After(time.Second):
	}
	fixture.mu.Lock()
	requestsWhileOwnerHeld := len(fixture.requests)
	fixture.mu.Unlock()

	unblock()
	ownerErr := <-ownerDone
	ownerFinished = true
	if !waiterReturnedPromptly {
		select {
		case waiterErr = <-waiterDone:
		case <-time.After(5 * time.Second):
			t.Fatal("canceled same-image waiter remained stuck after releasing the owner")
		}
	}
	if ownerErr != nil {
		t.Fatalf("owner materialization failed after release: %v", ownerErr)
	}
	if requestsWhileOwnerHeld != requestsBeforeWaiter {
		t.Fatalf("same-image waiter issued native requests while the owner held its cache lock: before=%d while-held=%d", requestsBeforeWaiter, requestsWhileOwnerHeld)
	}
	if !waiterReturnedPromptly || !errors.Is(waiterErr, context.Canceled) {
		t.Fatalf("same-image canceled waiter returned promptly=%t error=%v; want prompt context.Canceled while owner stays blocked", waiterReturnedPromptly, waiterErr)
	}
}

func TestDockerMaterializeSerializesSameCacheAcrossClientCalls(t *testing.T) {
	image := dockerCacheTestImage(t)
	clientA, fixture, archive := seedDockerCacheFixture(t, image)
	clientB := &Client{cli: clientA.cli, repo: clientA.repo}
	entered, release := make(chan struct{}), make(chan struct{})
	var releaseOnce sync.Once
	unblock := func() { releaseOnce.Do(func() { close(release) }) }
	fixture.mu.Lock()
	fixture.cacheSaveMode = "block-reader"
	fixture.cacheSaveEntered = entered
	fixture.cacheSaveRelease = release
	fixture.cacheSavedArchive = archive
	fixture.mu.Unlock()

	ownerCtx, cancelOwner := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelOwner()
	ownerDone := make(chan struct {
		handle string
		err    error
	}, 1)
	go func() {
		handle, err := clientA.Materialize(ownerCtx, image)
		ownerDone <- struct {
			handle string
			err    error
		}{handle, err}
	}()
	ownerFinished := false
	defer func() {
		unblock()
		if !ownerFinished {
			select {
			case result := <-ownerDone:
				if result.err != nil {
					t.Errorf("same-cache owner cleanup: %v", result.err)
				}
			case <-time.After(5 * time.Second):
				t.Error("same-cache owner did not exit during cleanup")
			}
		}
	}()
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("same-cache owner did not reach the deterministic blocked export")
	}
	fixture.mu.Lock()
	fixture.cacheSaveMode = ""
	fixture.mu.Unlock()

	fixture.mu.Lock()
	requestsBeforeWaiter := len(fixture.requests)
	fixture.mu.Unlock()
	waiterCtx, cancelWaiter := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelWaiter()
	waiterDone := make(chan struct {
		handle string
		err    error
	}, 1)
	go func() {
		handle, err := clientB.Materialize(waiterCtx, image)
		waiterDone <- struct {
			handle string
			err    error
		}{handle, err}
	}()
	waitCacheLockRefs(t, &materializeLocks, "localhost/opensbx-cache:"+strings.TrimPrefix(image.ManifestDigest, "sha256:"), 2)
	fixture.mu.Lock()
	requestsWhileOwnerBlocked := len(fixture.requests)
	fixture.mu.Unlock()
	if requestsWhileOwnerBlocked != requestsBeforeWaiter {
		t.Fatalf("same-key client waiter issued native calls before owner release: before=%d while-blocked=%d", requestsBeforeWaiter, requestsWhileOwnerBlocked)
	}

	unblock()
	owner := <-ownerDone
	ownerFinished = true
	waiter := <-waiterDone
	if owner.err != nil || waiter.err != nil {
		t.Fatalf("same-key materializations owner=%q/%v waiter=%q/%v", owner.handle, owner.err, waiter.handle, waiter.err)
	}
	if owner.handle != fixture.cacheNativeID || waiter.handle != owner.handle {
		t.Fatalf("same-key materializations returned different handles: owner=%q waiter=%q want=%q", owner.handle, waiter.handle, fixture.cacheNativeID)
	}
	fixture.mu.Lock()
	loads := 0
	for _, request := range fixture.requests {
		if request == "POST /images/load" {
			loads++
		}
	}
	fixture.mu.Unlock()
	if loads != 1 {
		t.Fatalf("same-key cache hits unexpectedly reimported image: image-load count=%d want only the initial seed import", loads)
	}
}

func waitCacheLockRefs(t *testing.T, locks *runtimeio.KeyLocks, ref string, want int) {
	t.Helper()
	deadline := time.NewTimer(2 * time.Second)
	defer deadline.Stop()
	for {
		refs := locks.References(ref)
		if refs == want {
			return
		}
		select {
		case <-deadline.C:
			t.Fatalf("cache lock %q refs=%d want %d", ref, refs, want)
		default:
			runtime.Gosched()
		}
	}
}
