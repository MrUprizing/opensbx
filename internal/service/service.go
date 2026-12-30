// Package service orchestrates domain operations; HTTP DTOs and native handles
// are confined to transport and runtime adapters respectively.
package service

import (
	"context"
	"errors"
	"fmt"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"golang.org/x/sync/singleflight"
	"log"
	"math"
	"net"
	"opensbx/internal/database"
	"opensbx/internal/images"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/snapshots"
	"opensbx/internal/transfer"
	"strconv"
	"strings"
	"time"
)

type Service struct {
	sandbox.Runtime
	cache   sandbox.Cache
	images  *images.Store
	snaps   *snapshots.Store
	volumes sandbox.VolumeDriver
	repo    *database.Repository
	caps    sandbox.Capabilities
	minimum string
	port    string
	routes  singleflight.Group
	names   runtimeio.KeyLocks
	warm    *warmManager
}

func New(ctx context.Context, r sandbox.Runtime, cache sandbox.Cache, store *images.Store, repo *database.Repository) (*Service, error) {
	caps, err := cache.Capabilities(ctx)
	if err != nil {
		return nil, err
	}
	if caps.Platform.OS != "linux" {
		return nil, fmt.Errorf("%w: only native Linux images are supported", sandbox.ErrUnsupported)
	}
	return &Service{Runtime: r, cache: cache, images: store, repo: repo.PublicView(), caps: caps}, nil
}
func (s *Service) platform() v1.Platform {
	return v1.Platform{OS: s.caps.Platform.OS, Architecture: s.caps.Platform.Architecture, Variant: s.caps.Platform.Variant}
}
func (s *Service) Create(ctx context.Context, opts sandbox.CreateOptions) (sandbox.Created, error) {
	return s.provision(ctx, opts, provisionRequest{})
}

func (s *Service) CreateWorkspace(ctx context.Context, opts sandbox.CreateOptions, w sandbox.Workspace) (sandbox.Created, error) {
	if !s.caps.Workspace {
		return sandbox.Created{}, sandbox.ErrUnsupported
	}
	if !transfer.ValidDestination(w.Destination) || w.Archive == nil || w.Size <= 0 || w.Size > transfer.MaxTransferBytes {
		return sandbox.Created{}, fmt.Errorf("%w: invalid workspace archive or destination", sandbox.ErrInvalidInput)
	}
	// Native loopback bindings are reachable independently of Route, from
	// the moment a guest starts. The backends cannot defer them to adoption.
	if len(opts.Ports) != 0 {
		return sandbox.Created{}, fmt.Errorf("%w: workspace creation cannot publish ports during preparation", sandbox.ErrUnsupported)
	}
	return s.provision(ctx, opts, provisionRequest{workspace: &w})
}

type provisionRequest struct {
	mounts             []sandbox.ResolvedMount
	workspace          *sandbox.Workspace
	pinned             *sandbox.Image
	base               string
	parent             sandbox.SnapshotID
	clonedFrom         sandbox.SandboxID
	ephemeral, reserve bool
	ensure, start      bool
}

func (s *Service) provision(ctx context.Context, opts sandbox.CreateOptions, req provisionRequest) (result sandbox.Created, err error) {
	opts.ProvisioningStarted = time.Now()
	if err := s.resolveSnapshotPolicy(&opts.SnapshotPolicy, req); err != nil {
		return result, err
	}
	if req.ephemeral && (opts.Name != "" || opts.Tags != nil) {
		return sandbox.Created{}, fmt.Errorf("%w: ephemeral runs cannot have a name or tags", sandbox.ErrInvalidInput)
	}
	if opts.Name != "" || req.ensure {
		if err := sandbox.ValidateName(opts.Name); err != nil {
			return sandbox.Created{}, err
		}
	}
	if err := sandbox.ValidateTags(opts.Tags); err != nil {
		return sandbox.Created{}, err
	}
	policy, err := resolveSecurity(opts.Security, s.minimum, len(opts.Ports), s.caps.Security)
	if err != nil {
		return sandbox.Created{}, err
	}
	if req.workspace != nil && policy.ReadOnly {
		return sandbox.Created{}, fmt.Errorf("%w: persistent workspace requires a writable root filesystem", sandbox.ErrUnsupported)
	}
	req.mounts, err = s.resolveMounts(ctx, opts.Mounts, policy, req)
	if err != nil {
		return sandbox.Created{}, err
	}
	if math.IsNaN(opts.Resources.CPUs) || math.IsInf(opts.Resources.CPUs, 0) || opts.Resources.CPUs < 0 || opts.Resources.CPUs > 4 || opts.Resources.MemoryMB < 0 || opts.Resources.MemoryMB > 8192 || opts.Timeout < 0 {
		return sandbox.Created{}, fmt.Errorf("%w: invalid sandbox limits", sandbox.ErrInvalidInput)
	}
	if opts.Timeout%time.Second != 0 {
		return sandbox.Created{}, fmt.Errorf("%w: timeout must use whole seconds", sandbox.ErrInvalidInput)
	}
	for _, port := range opts.Ports {
		if _, err := sandbox.ParsePort(port.String()); err != nil {
			return sandbox.Created{}, fmt.Errorf("%w: %v", sandbox.ErrInvalidInput, err)
		}
	}
	if s.caps.Runtime == "docker" {
		if _, err := opts.Resources.DockerLimits(); err != nil {
			return sandbox.Created{}, err
		}
	}
	if !s.caps.FractionalCPU && math.Trunc(opts.Resources.CPUs) != opts.Resources.CPUs {
		return sandbox.Created{}, fmt.Errorf("%w: fractional CPUs", sandbox.ErrUnsupported)
	}
	if s.caps.Runtime == "firecracker" && opts.Resources.WithDefaults().MemoryMB < 128 {
		return sandbox.Created{}, fmt.Errorf("%w: Firecracker requires at least 128 MiB of memory", sandbox.ErrInvalidInput)
	}
	if opts.Name != "" {
		// One service owns one runtime. Resolve the caller's OCI reference
		// after waiting: the tag may have changed while a creator was busy.
		unlock, err := s.names.Acquire(ctx, opts.Name)
		if err != nil {
			return sandbox.Created{}, err
		}
		defer unlock()
	}
	var image sandbox.Image
	if req.pinned != nil {
		image = *req.pinned
	} else {
		image, err = s.images.ResolveImage(ctx, opts.Image, s.caps.Platform)
		if err != nil {
			return sandbox.Created{}, err
		}
	}
	if opts.Name != "" {
		owner, err := s.repo.WithContext(ctx).NamedOwner(s.caps.Runtime, opts.Name)
		if err != nil {
			return sandbox.Created{}, err
		}
		if owner != nil {
			if !req.ensure {
				return sandbox.Created{}, fmt.Errorf("%w: name already in use", sandbox.ErrConflict)
			}
			if owner.SnapshotPolicy != opts.SnapshotPolicy {
				return sandbox.Created{}, fmt.Errorf("%w: snapshot policy differs", sandbox.ErrConflict)
			}
			return s.reuse(ctx, owner, image, policy, req)
		}
	}
	if !req.reserve && s.warm != nil {
		s.warm.beginRequest()
		defer s.warm.endRequest()
	}
	result, err = s.launch(ctx, opts, req, image, policy)
	if err == nil {
		result.Action = "created"
		result.State = "running"
		result.Image = image.RootDigest
		result.Tags = opts.Tags
	}
	return result, err
}

func (s *Service) launch(ctx context.Context, opts sandbox.CreateOptions, req provisionRequest, image sandbox.Image, policy sandbox.SecurityPolicy) (result sandbox.Created, err error) {
	// Only ordinary creations participate. A fill uses the same verified
	// provisioning path, but cannot recursively consume or train the reserve.
	eligible := len(req.mounts) == 0 && req.pinned == nil && req.workspace == nil && s.warm != nil && s.warm.eligible(opts, policy)
	checkFilesystem := policy.ReadOnly || policy.StorageMiB > 0 || len(req.mounts) > 0 || opts.SnapshotPolicy.OnStop
	// Docker creates anonymous volumes at startup. Never allocate those for
	// speculative work: removing the container alone can leave volumes behind.
	if checkFilesystem || s.caps.Runtime == "docker" && (req.reserve || eligible && s.warm.auto) {
		cfg, err := image.Content.ConfigFile()
		if err != nil {
			return sandbox.Created{}, err
		}
		if len(cfg.Config.Volumes) > 0 {
			if checkFilesystem {
				return sandbox.Created{}, fmt.Errorf("%w: image volumes conflict with root filesystem policy", sandbox.ErrInvalidInput)
			}
			if req.reserve {
				return sandbox.Created{}, fmt.Errorf("%w: cannot prewarm Docker images declaring volumes", sandbox.ErrInvalidInput)
			}
			eligible = false
		}
	}
	var key sandbox.WarmImage
	var attempted, hit bool
	if eligible {
		key = s.warm.key(opts.Image, image, opts.Resources, policy)
		if s.warm.auto {
			s.warm.beginDemand(key)
			defer func() { s.warm.endDemand(key, err == nil, hit, time.Since(opts.ProvisioningStarted)) }()
		}
		result, hit, attempted = s.warm.take(ctx, key, opts, req.ephemeral)
		if hit {
			return result, nil
		}
		if err := ctx.Err(); err != nil {
			return sandbox.Created{}, err
		}
	}
	prepared, err := s.cache.Materialize(ctx, image)
	if err != nil {
		return sandbox.Created{}, err
	}
	if prepared == nil {
		return sandbox.Created{}, errors.New("runtime returned no prepared image")
	}
	identity := sandbox.Provenance{Root: image.RootDigest, Manifest: image.ManifestDigest, BaseManifest: req.base, CacheVersion: s.caps.Runtime + ":" + s.caps.Version,
		SnapshotPolicy: opts.SnapshotPolicy, ParentSnapshotID: req.parent, ClonedFrom: req.clonedFrom}
	identity.Publication = sandbox.Publication{Started: opts.ProvisioningStarted, Resources: opts.Resources.WithDefaults(), TTL: opts.Timeout, WarmAttempted: attempted}
	if opts.Timeout == 0 {
		identity.Publication.TTL = runtimeio.DefaultTTL
	}
	if w := req.workspace; w != nil {
		identity.Publication.Workspace = sandbox.WorkspaceMetadata{Commit: w.Commit, Digest: w.Digest, Destination: w.Destination, SizeBytes: w.Size}
	}
	if prepared.Identity().Root != identity.Root || prepared.Identity().Manifest != identity.Manifest {
		return sandbox.Created{}, errors.New("prepared image identity mismatch")
	}
	id, err := sandbox.NewID()
	if err != nil {
		return sandbox.Created{}, err
	}
	created, err := s.Runtime.Create(ctx, sandbox.RunOptions{
		Mounts: req.mounts,
		Warm:   req.reserve, Ephemeral: req.ephemeral, ImageRef: opts.Image,
		Name: opts.Name, Tags: opts.Tags,
		Security: policy, ID: id, Image: prepared, Ports: opts.Ports,
		Timeout: opts.Timeout, Resources: opts.Resources, Env: opts.Env,
	})
	if err != nil {
		return sandbox.Created{}, err
	}
	if created == nil {
		return sandbox.Created{}, errors.New("runtime returned no creation transaction")
	}
	result = created.Sandbox()
	if req.workspace != nil {
		err = s.prepareAndAdopt(ctx, created, id, identity, *req.workspace)
	} else {
		if eligible && result.ID == id {
			identity.Publication.HistoryImage = s.warm.historyImage(key)
		}
		err = created.Adopt(ctx, identity)
		if result.ID != id {
			err = errors.Join(err, errors.New("created sandbox public identity mismatch"))
		}
	}
	if err == nil && req.workspace == nil {
		row, readErr := s.repo.FindByID(string(id))
		if readErr != nil {
			err = readErr
		} else if row == nil {
			err = errors.New("created sandbox lacks ownership metadata")
		} else {
			result.Name = row.Name
			result.URL = s.url(*row)
		}
	}
	if err != nil {
		cleanup, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if rollbackErr := created.Rollback(cleanup); rollbackErr != nil {
			cause := errors.Join(err, rollbackErr)
			return sandbox.Created{}, errors.Join(cause, created.Recover(cleanup, identity, cause))
		}
		return sandbox.Created{}, err
	}
	if eligible {
		s.warm.used(key)
	}
	return result, nil
}

// Keep the creation intent live until the upload has succeeded. The native
// deadline includes setup time and bounds both the session and adoption.
func (s *Service) prepareAndAdopt(ctx context.Context, created sandbox.Provisioned, id sandbox.SandboxID, identity sandbox.Provenance, w sandbox.Workspace) error {
	lease, ok := created.(sandbox.WorkspaceProvisioned)
	if !ok {
		return sandbox.ErrUnsupported
	}
	row, err := s.repo.WithContext(ctx).FindByID(string(id))
	if err != nil {
		return err
	}
	result := created.Sandbox()
	if row == nil || row.ExpiresAt == nil || row.RuntimeKind != s.caps.Runtime || row.Name != result.Name ||
		result.ID != id || row.Ephemeral || row.Warm || len(row.Ports) != 0 || len(result.Ports) != 0 {
		return errors.New("invalid workspace creation identity or metadata")
	}
	ctx, cancel := context.WithDeadline(ctx, *row.ExpiresAt)
	defer cancel()
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := lease.PrepareWorkspace(ctx, w); err != nil {
		return fmt.Errorf("workspace preparation failed: %w", err)
	}
	return lease.Adopt(ctx, identity)
}
func (s *Service) SetAddress(addr net.Addr) { _, s.port, _ = net.SplitHostPort(addr.String()) }
func (s *Service) Route(ctx context.Context, name string) (string, error) {
	row, err := s.routeOwner(ctx, name)
	if err != nil {
		return "", err
	}
	// A restart can replace the published port without changing ownership.
	key := fmt.Sprintf("%q:%q:%q:%q:%d", row.ID, row.NativeID, row.RuntimeKind, row.AttemptToken, row.Generation)
	wait := s.routes.DoChan(key, func() (any, error) {
		readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return s.Runtime.Routing(readCtx, sandbox.SandboxID(row.ID))
	})
	var route sandbox.Route
	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case result := <-wait:
		if result.Err != nil {
			return "", result.Err
		}
		route = result.Val.(sandbox.Route)
	}
	// Every waiter rechecks after the shared read: a running native snapshot is
	// not authorization to bypass a newly persisted intent or removed ownership.
	current, err := s.routeOwner(ctx, name)
	if err != nil {
		return "", err
	}
	if current.ID != row.ID || current.NativeID != row.NativeID || current.RuntimeKind != row.RuntimeKind ||
		current.AttemptToken != row.AttemptToken || current.Generation != row.Generation {
		return "", sandbox.ErrNotFound
	}
	if !route.Running {
		return "", sandbox.ErrNotRunning
	}
	if route.Network.Main.Protocol != "tcp" {
		return "", errors.New("sandbox main port is not TCP")
	}
	for _, p := range route.Network.Ports {
		if p.Guest == route.Network.Main {
			return strconv.Itoa(int(p.Host)), nil
		}
	}
	return "", nil
}

func (s *Service) routeOwner(ctx context.Context, name string) (*database.Sandbox, error) {
	row, pending, err := s.repo.WithContext(ctx).FindRoutingState(name, s.caps.Runtime)
	if err != nil {
		return nil, err
	}
	if row == nil || row.Warm || row.RuntimeKind != s.caps.Runtime {
		return nil, sandbox.ErrNotFound
	}
	// Any pending lifecycle kind is uncommitted, including start/restart and
	// unknown kinds. Stopped owners have no active deadline.
	if pending || (row.ExpiresAt != nil && !row.ExpiresAt.After(time.Now())) {
		return nil, sandbox.ErrNotRunning
	}
	return row, nil
}
func (s *Service) url(row database.Sandbox) string {
	if row.Port == "" && len(row.Ports) == 1 {
		for p := range row.Ports {
			row.Port = p
		}
	}
	if s.port == "" || row.Name == "" || !strings.HasSuffix(row.Port, "/tcp") {
		return ""
	}
	n, err := strconv.Atoi(row.Ports[row.Port])
	if err != nil || n < 1 || n > 65535 {
		return ""
	}
	return "http://" + row.Name + ".localhost:" + s.port
}
func (s *Service) List(ctx context.Context) ([]sandbox.Summary, error) {
	return s.ListFiltered(ctx, nil)
}
func (s *Service) ListFiltered(ctx context.Context, filters map[string]string) ([]sandbox.Summary, error) {
	if err := sandbox.ValidateTags(filters); err != nil {
		return nil, err
	}
	ctx, rows, err := s.repo.ListTagged(ctx, s.caps.Runtime, filters)
	if err != nil {
		return nil, err
	}
	if len(filters) != 0 && len(rows) == 0 {
		return []sandbox.Summary{}, nil
	}
	items, err := s.Runtime.List(ctx)
	if err != nil {
		return nil, err
	}
	byID := map[sandbox.SandboxID]database.Sandbox{}
	for _, row := range rows {
		byID[sandbox.SandboxID(row.ID)] = row
	}
	for i := range items {
		row, ok := byID[items[i].ID]
		if !ok {
			return nil, sandbox.ErrNotFound
		}
		items[i].URL = s.url(row)
		items[i].ImageRef = row.ImageRef
		items[i].Tags = row.Tags
	}
	return items, nil
}
func (s *Service) Inspect(ctx context.Context, id sandbox.SandboxID) (sandbox.Detail, error) {
	item, err := s.Runtime.Inspect(ctx, id)
	if err != nil {
		return sandbox.Detail{}, err
	}
	row, err := s.repo.FindByID(string(id))
	if err != nil {
		return sandbox.Detail{}, err
	}
	if row == nil {
		return sandbox.Detail{}, sandbox.ErrNotFound
	}
	item.URL = s.url(*row)
	item.Security = row.Security
	item.SnapshotPolicy = row.SnapshotPolicy
	item.SnapshotStatus, item.SnapshotTrigger = row.SnapshotStatus, row.SnapshotTrigger
	item.SnapshotError, item.LastSnapshotID = row.SnapshotError, row.LastSnapshotID
	item.ParentSnapshotID = row.ParentSnapshotID
	item.ClonedFrom = row.ClonedFrom
	item.Metadata, err = s.repo.WithContext(ctx).Metadata(row.ID)
	if err != nil {
		return sandbox.Detail{}, err
	}
	m := item.Metadata
	if since := m.Activity.ActiveSinceMS; since != nil && (item.Running || item.State == "paused") {
		item.Metadata.Activity.ActiveTimeMS += max(0, time.Now().UnixMilli()-*since)
	}
	if row.RuntimeKind == "container" && item.Status == "stopped" && m.LastStoppedAt != nil &&
		m.LastStartedAt != nil && !m.LastStoppedAt.Before(*m.LastStartedAt) {
		item.FinishedAt = m.LastStoppedAt.Format(time.RFC3339Nano)
	}
	mounts, err := s.repo.WithContext(ctx).VolumeMounts(row.ID)
	if err != nil {
		return sandbox.Detail{}, err
	}
	for _, m := range mounts {
		item.Mounts = append(item.Mounts, m.Mount)
	}
	item.Tags, err = s.repo.WithContext(ctx).Tags(row.ID)
	if err != nil {
		return sandbox.Detail{}, err
	}
	return item, nil
}
func (s *Service) Stats(ctx context.Context, id sandbox.SandboxID) (sandbox.Stats, error) {
	repo := s.repo.WithContext(ctx)
	session, recordErr := repo.ActiveSession(string(id))
	stats, err := s.Runtime.Stats(ctx, id)
	if err == nil && session != 0 {
		recordErr = repo.ObserveUsage(string(id), database.UsageSample{SessionID: session, At: time.Now(), Stats: stats})
	}
	if recordErr != nil && ctx.Err() == nil {
		log.Printf("record session usage: %v", recordErr)
	}
	return stats, err
}

func (s *Service) Pause(ctx context.Context, id sandbox.SandboxID) error {
	if !s.caps.Pause {
		return fmt.Errorf("%w: pause", sandbox.ErrUnsupported)
	}
	return s.Runtime.Pause(ctx, id)
}
func (s *Service) Resume(ctx context.Context, id sandbox.SandboxID) error {
	if !s.caps.Pause {
		return fmt.Errorf("%w: resume", sandbox.ErrUnsupported)
	}
	return s.Runtime.Resume(ctx, id)
}
func (s *Service) PullImage(ctx context.Context, ref string) error {
	return s.images.Pull(ctx, ref, s.platform())
}
func (s *Service) RemoveImage(ctx context.Context, ref string, force bool) error {
	return s.images.Remove(ctx, ref, force)
}
func (s *Service) ListImages(ctx context.Context) ([]sandbox.ImageSummary, error) {
	return s.images.List(ctx)
}
func (s *Service) InspectImage(ctx context.Context, ref string) (sandbox.ImageDetail, error) {
	return s.images.Inspect(ctx, ref, s.platform())
}

var _ sandbox.Application = (*Service)(nil)
