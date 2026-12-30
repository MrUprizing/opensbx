// Package snapshots manages private, per-execution-database filesystem images.
package snapshots

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
)

type Store struct {
	dir      string
	repo     *database.Repository
	images   *images.Store
	caps     sandbox.Capabilities
	exporter sandbox.RootFSExporter
	slots    chan struct{}
	budget   int64

	// Synchronize lookup+pin with unpublication, never with runtime I/O.
	mu   sync.Mutex
	pins map[string]int
}

var (
	idPattern   = regexp.MustCompile(`^snap-[0-9a-f]{32}$`)
	namePattern = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._-]{0,63}$`)
)

// Open runs once under the execution database lock, before serving requests.
func Open(ctx context.Context, dir string, repo *database.Repository, catalog *images.Store, caps sandbox.Capabilities, exporter sandbox.RootFSExporter, budget int64) (*Store, error) {
	if budget < 1 {
		return nil, sandbox.ErrInvalidInput
	}
	s := &Store{dir: dir, repo: repo, images: catalog, caps: caps, exporter: exporter, slots: make(chan struct{}, 2), pins: make(map[string]int), budget: budget}
	rows, err := repo.WithContext(ctx).Snapshots(false)
	if err != nil {
		return nil, err
	}
	for _, row := range rows {
		if err := s.discard(row.ID); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func (s *Store) discard(id string) error {
	if !idPattern.MatchString(id) {
		return errors.New("invalid pending snapshot identity")
	}
	if err := os.RemoveAll(filepath.Join(s.dir, id)); err != nil {
		return err
	}
	return s.repo.ForgetSnapshot(id)
}

func (s *Store) Delete(ctx context.Context, ref string) error {
	s.mu.Lock()
	row, err := s.repo.WithContext(ctx).FindSnapshot(ref)
	if err == nil {
		if s.pins[row.ID] != 0 {
			err = fmt.Errorf("%w: snapshot is in use", sandbox.ErrSnapshotConflict)
		} else {
			err = s.repo.WithContext(ctx).UnpublishSnapshot(row.ID)
		}
	}
	s.mu.Unlock()
	if err != nil {
		return err
	}
	return s.discard(row.ID)
}

func metadata(row database.Snapshot) sandbox.Snapshot {
	return sandbox.Snapshot{ID: sandbox.SnapshotID(row.ID), Name: row.Name, SandboxID: sandbox.SandboxID(row.SandboxID),
		Trigger: row.Trigger, ParentSnapshotID: row.ParentSnapshotID, ClonedFrom: row.ClonedFrom, SourceGeneration: row.SourceGeneration, ExpiresAt: row.ExpiresAt, KeepLast: row.KeepLast,
		Runtime: row.Runtime, Platform: row.Platform, Digest: row.Digest, Size: row.Size, CreatedAt: row.CreatedAt,
		Security: row.Security, Resources: row.Resources}
}

func (s *Store) List(ctx context.Context) ([]sandbox.Snapshot, error) {
	rows, err := s.repo.WithContext(ctx).Snapshots(true)
	out := make([]sandbox.Snapshot, 0, len(rows))
	for _, row := range rows {
		out = append(out, metadata(row))
	}
	return out, err
}

func (s *Store) Get(ctx context.Context, ref string) (sandbox.Snapshot, error) {
	row, err := s.repo.WithContext(ctx).FindSnapshot(ref)
	return metadata(row), err
}

type Restore func(sandbox.Snapshot, sandbox.Image, string) (sandbox.Created, error)

func (s *Store) Restore(ctx context.Context, ref string, create Restore) (sandbox.Created, error) {
	s.mu.Lock()
	row, err := s.repo.WithContext(ctx).FindSnapshot(ref)
	if err == nil {
		s.pins[row.ID]++
	}
	s.mu.Unlock()
	if err != nil {
		return sandbox.Created{}, err
	}
	defer func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.pins[row.ID]--
		if s.pins[row.ID] == 0 {
			delete(s.pins, row.ID)
		}
	}()
	if !idPattern.MatchString(row.ID) || row.Version != 1 || row.Runtime != s.caps.Runtime || row.Platform != s.caps.Platform {
		return sandbox.Created{}, fmt.Errorf("%w: incompatible snapshot", sandbox.ErrUnsupported)
	}
	img, size, err := images.SnapshotImage(ctx, filepath.Join(s.dir, row.ID), row.Digest, row.Platform)
	if err != nil || size != row.Size {
		return sandbox.Created{}, errors.Join(ctx.Err(), errors.New("snapshot content verification failed"))
	}
	return create(metadata(row), img, row.BaseManifest)
}

// Capture publishes a persistent snapshot or, for a clone, keeps the staging
// image private for just the duration of create. Both paths are crash recoverable.
func (s *Store) Capture(ctx context.Context, source sandbox.SandboxID, name string, clone Restore) (snap sandbox.Snapshot, created sandbox.Created, err error) {
	return s.capture(ctx, source, name, clone, nil)
}

func (s *Store) capture(ctx context.Context, source sandbox.SandboxID, name string, clone Restore, job *database.Sandbox) (snap sandbox.Snapshot, created sandbox.Created, err error) {
	if name != "" && (!namePattern.MatchString(name) || idPattern.MatchString(name)) {
		return snap, created, fmt.Errorf("%w: invalid or reserved snapshot name", sandbox.ErrInvalidInput)
	}
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	default:
		return snap, created, sandbox.ErrSnapshotBusy
	}
	repo := s.repo.WithContext(ctx)
	owner, err := repo.FindByID(string(source))
	if err != nil {
		return snap, created, err
	}
	if owner == nil || owner.Warm {
		return snap, created, sandbox.ErrNotFound
	}
	if owner.RuntimeKind != s.caps.Runtime || owner.Ephemeral || owner.Security == nil || owner.ImageManifest == "" {
		return snap, created, fmt.Errorf("%w: snapshot requires a managed, persistent sandbox", sandbox.ErrSnapshotConflict)
	}
	if job != nil && (owner.SnapshotStatus != "pending" || owner.Generation != job.Generation || owner.AttemptToken != job.AttemptToken ||
		owner.NativeID != job.NativeID || !owner.SnapshotPolicy.OnStop || owner.ExpiresAt != nil ||
		(owner.SnapshotTrigger != "stop" && owner.SnapshotTrigger != "ttl")) {
		return snap, created, sandbox.ErrSnapshotConflict
	}
	var token [16]byte
	rand.Read(token[:])
	id := "snap-" + hex.EncodeToString(token[:])
	if name == "" {
		name = id
	}
	base := owner.BaseManifest
	if base == "" {
		base = owner.ImageManifest
	}
	cfg, err := s.images.SnapshotConfig(base, s.caps.Platform)
	if err != nil {
		return snap, created, fmt.Errorf("%w: expected a verified base image without volumes", sandbox.ErrUnsupported)
	}
	row := database.Snapshot{ID: id, Name: name, Version: 1, SandboxID: owner.ID, BaseManifest: base,
		Trigger: "manual", ParentSnapshotID: owner.ParentSnapshotID, ClonedFrom: owner.ClonedFrom, SourceGeneration: owner.Generation,
		Runtime: s.caps.Runtime, Platform: s.caps.Platform, Security: *owner.Security, CreatedAt: time.Now().UTC()}
	if job != nil {
		expires := row.CreatedAt.Add(owner.SnapshotPolicy.Expiration)
		row.Trigger, row.KeepLast, row.ExpiresAt = owner.SnapshotTrigger, owner.SnapshotPolicy.KeepLast, &expires
	}
	if err := repo.ReserveSnapshot(&row); err != nil {
		return snap, created, err
	}
	defer func() {
		if row.Ready {
			return
		}
		if cleanupErr := s.discard(id); cleanupErr != nil {
			if clone != nil && err == nil {
				// The clone is committed. Open retries the pending staging row.
				log.Printf("warning: clone %s created; cleanup of %s deferred until restart: %q", created.ID, id, cleanupErr)
				return
			}
			err = errors.Join(err, cleanupErr)
		}
	}()
	dir := filepath.Join(s.dir, id)
	reader, writer := io.Pipe()
	done := make(chan error, 1)
	exportCtx, cancel := context.WithCancel(ctx)
	go func() {
		limits, exportErr := s.exporter.ExportRootFS(exportCtx, source, writer)
		row.Resources = limits
		_ = writer.CloseWithError(exportErr)
		done <- exportErr
	}()
	row.Digest, err = images.WriteSnapshot(ctx, dir, cfg, reader)
	_ = reader.CloseWithError(err)
	cancel()
	exportErr := <-done
	if err != nil {
		return snap, created, err
	}
	if exportErr != nil {
		return snap, created, exportErr
	}
	if row.Resources.CPUs <= 0 || row.Resources.MemoryMB <= 0 {
		return snap, created, errors.New("incomplete snapshot resource limits")
	}
	img, size, err := images.SnapshotImage(ctx, dir, row.Digest, row.Platform)
	if err != nil {
		return snap, created, err
	}
	row.Size = size
	snap = metadata(row)
	if clone != nil {
		created, err = clone(snap, img, base)
		return snap, created, err
	}
	if job == nil {
		err = repo.PublishSnapshot(row)
	} else {
		_, err = s.retain(ctx, false, job, row)
	}
	if err != nil {
		return snap, created, err
	}
	row.Ready = true
	return snap, created, nil
}
