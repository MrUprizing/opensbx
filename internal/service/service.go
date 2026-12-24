// Package service orchestrates domain operations; HTTP DTOs and native handles
// are confined to transport and runtime adapters respectively.
package service

import (
	"context"
	"errors"
	"fmt"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"golang.org/x/sync/singleflight"
	"math"
	"net"
	"opensbx/internal/database"
	"opensbx/internal/images"
	"opensbx/internal/sandbox"
	"opensbx/internal/snapshots"
	"strconv"
	"strings"
	"time"
)

type Service struct {
	sandbox.Runtime
	cache   sandbox.Cache
	images  *images.Store
	snaps   *snapshots.Store
	repo    *database.Repository
	caps    sandbox.Capabilities
	minimum string
	port    string
	routes  singleflight.Group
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
	return s.create(ctx, opts, false)
}

func (s *Service) create(ctx context.Context, opts sandbox.CreateOptions, ephemeral bool) (sandbox.Created, error) {
	return s.provision(ctx, opts, ephemeral, nil, "", false)
}

func (s *Service) provision(ctx context.Context, opts sandbox.CreateOptions, ephemeral bool, pinned *sandbox.Image, base string, reserve bool) (result sandbox.Created, err error) {
	if !reserve && s.warm != nil {
		s.warm.beginRequest()
		defer s.warm.endRequest()
	}
	policy, err := resolveSecurity(opts.Security, s.minimum, len(opts.Ports), s.caps.Security)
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
	var image sandbox.Image
	if pinned != nil {
		image = *pinned
	} else {
		image, err = s.images.ResolveImage(ctx, opts.Image, s.caps.Platform)
		if err != nil {
			return sandbox.Created{}, err
		}
	}
	// Only ordinary creations participate. A fill uses the same verified
	// provisioning path, but cannot recursively consume or train the reserve.
	eligible := pinned == nil && s.warm != nil && s.warm.eligible(opts, policy)
	checkFilesystem := policy.ReadOnly || policy.StorageMiB > 0
	// Docker creates anonymous volumes at startup. Never allocate those for
	// speculative work: removing the container alone can leave volumes behind.
	if checkFilesystem || s.caps.Runtime == "docker" && (reserve || eligible && s.warm.auto) {
		cfg, err := image.Content.ConfigFile()
		if err != nil {
			return sandbox.Created{}, err
		}
		if len(cfg.Config.Volumes) > 0 {
			if checkFilesystem {
				return sandbox.Created{}, fmt.Errorf("%w: image volumes conflict with root filesystem policy", sandbox.ErrInvalidInput)
			}
			if reserve {
				return sandbox.Created{}, fmt.Errorf("%w: cannot prewarm Docker images declaring volumes", sandbox.ErrInvalidInput)
			}
			eligible = false
		}
	}
	var key sandbox.WarmImage
	if eligible {
		key = s.warm.key(opts.Image, image, opts.Resources)
		if s.warm.auto {
			s.warm.beginDemand(key)
			defer func() { s.warm.endDemand(key, err == nil) }()
		}
		if result, ok := s.warm.take(ctx, key, opts, ephemeral); ok {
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
	identity := sandbox.Provenance{Root: image.RootDigest, Manifest: image.ManifestDigest, BaseManifest: base, CacheVersion: s.caps.Runtime + ":" + s.caps.Version}
	if prepared.Identity().Root != identity.Root || prepared.Identity().Manifest != identity.Manifest {
		return sandbox.Created{}, errors.New("prepared image identity mismatch")
	}
	id, err := sandbox.NewID()
	if err != nil {
		return sandbox.Created{}, err
	}
	created, err := s.Runtime.Create(ctx, sandbox.RunOptions{
		Warm: reserve, Ephemeral: ephemeral, ImageRef: opts.Image,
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
	err = created.Adopt(ctx, identity)
	if result.ID != id {
		err = errors.Join(err, errors.New("created sandbox public identity mismatch"))
	}
	if err == nil {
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
func (s *Service) SetAddress(addr net.Addr) { _, s.port, _ = net.SplitHostPort(addr.String()) }
func (s *Service) Route(ctx context.Context, name string) (string, error) {
	row, err := s.routeOwner(ctx, name)
	if err != nil {
		return "", err
	}
	// Do not share an earlier owner's in-flight native snapshot with a replacement
	// that reuses the same public ID. No result is cached after the flight ends.
	key := fmt.Sprintf("%q:%q:%q:%q", row.ID, row.RuntimeID(), row.RuntimeKind, row.AttemptToken)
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
	if current.ID != row.ID || current.RuntimeID() != row.RuntimeID() || current.RuntimeKind != row.RuntimeKind || current.AttemptToken != row.AttemptToken {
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
	if row == nil || row.Warm || (row.RuntimeKind != "" && row.RuntimeKind != s.caps.Runtime) {
		return nil, sandbox.ErrNotFound
	}
	// Any pending lifecycle kind is uncommitted, including start/restart and
	// unknown kinds. Legacy rows without a deadline remain eligible.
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
	ctx, rows, err := s.repo.ListInventory(ctx)
	if err != nil {
		return nil, err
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
	return item, nil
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
