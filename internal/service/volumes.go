package service

import (
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"
)

var _ sandbox.Volumes = (*Service)(nil)

// RecoverVolumes runs with the execution lock held, before accepting clients.
// Only unpublished objects are disposable; never discover ownership by name.
func (s *Service) RecoverVolumes(ctx context.Context, driver sandbox.VolumeDriver) error {
	if !s.caps.Volumes.Enabled {
		return nil
	}
	if driver == nil {
		return sandbox.ErrUnsupported
	}
	s.volumes = driver
	pending, err := s.repo.WithContext(ctx).Volumes(s.caps.Runtime, "", false)
	if err != nil {
		return err
	}
	for _, v := range pending {
		if err := s.removeVolume(ctx, v); err != nil {
			return err
		}
	}
	return nil
}

func (s *Service) volumeParent(ctx context.Context, parent string) (database.Volume, error) {
	if s.volumes == nil || parent != "" && !s.caps.Volumes.Versions {
		return database.Volume{}, sandbox.ErrUnsupported
	}
	if parent == "" {
		return database.Volume{}, nil
	}
	return s.repo.WithContext(ctx).FindVolume(s.caps.Runtime, "", parent)
}

func (s *Service) volumeInfo(ctx context.Context, v database.Volume) (sandbox.Volume, error) {
	users, err := s.repo.WithContext(ctx).VolumeUsers(v.ID, true)
	if err != nil {
		return sandbox.Volume{}, err
	}
	return sandbox.Volume{ID: v.ID, Name: v.Name, Runtime: v.Runtime, ParentID: v.ParentID, SizeMiB: v.SizeMiB, CapacityMiB: v.CapacityMiB, CreatedAt: v.CreatedAt, Attachments: users}, nil
}

func (s *Service) ListVolumes(ctx context.Context, parent string) ([]sandbox.Volume, error) {
	p, err := s.volumeParent(ctx, parent)
	if err != nil {
		return nil, err
	}
	rows, err := s.repo.WithContext(ctx).Volumes(s.caps.Runtime, p.ID, true)
	if err != nil {
		return nil, err
	}
	out := make([]sandbox.Volume, len(rows))
	for i, v := range rows {
		out[i], err = s.volumeInfo(ctx, v)
		if err != nil {
			return nil, err
		}
	}
	return out, nil
}

func (s *Service) lookupVolume(ctx context.Context, parent, ref string) (database.Volume, error) {
	p, err := s.volumeParent(ctx, parent)
	if err != nil {
		return database.Volume{}, err
	}
	return s.repo.WithContext(ctx).FindVolume(s.caps.Runtime, p.ID, ref)
}

func (s *Service) GetVolume(ctx context.Context, parent, ref string) (sandbox.Volume, error) {
	v, err := s.lookupVolume(ctx, parent, ref)
	if err != nil {
		return sandbox.Volume{}, err
	}
	if err := s.volumes.VerifyVolumeData(ctx, v.Ref()); err != nil {
		return sandbox.Volume{}, err
	}
	return s.volumeInfo(ctx, v)
}

func (s *Service) DeleteVolume(ctx context.Context, parent, ref string) error {
	v, err := s.lookupVolume(ctx, parent, ref)
	if err != nil {
		return err
	}
	if err := s.repo.WithContext(ctx).UnpublishVolume(v); err != nil {
		return err
	}
	return s.removeVolume(ctx, v)
}

func (s *Service) removeVolume(ctx context.Context, v database.Volume) error {
	if !v.Ref().Valid() {
		return errors.New("invalid stored volume identity")
	}
	if err := s.volumes.RemoveVolumeData(ctx, v.Ref()); err != nil {
		return err
	}
	return s.repo.WithContext(ctx).ForgetVolume(v)
}

func (s *Service) CreateVolume(ctx context.Context, parent, name string, sizeMiB int64) (result sandbox.Volume, err error) {
	if !sandbox.ValidVolumeName(name) || sizeMiB < 0 || sizeMiB > (1<<63-1)>>20 || parent != "" && sizeMiB != 0 {
		return result, fmt.Errorf("%w: invalid volume name or size", sandbox.ErrInvalidInput)
	}
	if sizeMiB > 0 && !s.caps.Volumes.Quota {
		return result, fmt.Errorf("%w: volume quota", sandbox.ErrUnsupported)
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()
	p, err := s.volumeParent(ctx, parent)
	if err != nil {
		return result, err
	}
	v := database.Volume{ID: fmt.Sprintf("vol-%x", randArray()), Token: fmt.Sprintf("%x", randArray()), Runtime: s.caps.Runtime, Name: name, SizeMiB: sizeMiB, ParentID: p.ID}
	if parent != "" {
		v.SizeMiB = p.SizeMiB
		v.CapacityMiB = p.CapacityMiB
	}
	repo := s.repo.WithContext(ctx)
	if err = repo.ReserveVolume(&v); err != nil {
		return result, err
	}
	var src *sandbox.VolumeRef
	if parent != "" {
		if err = s.checkWriterStopped(ctx, p); err != nil {
			return result, errors.Join(err, s.repo.ForgetVolume(v))
		}
		ref := p.Ref()
		src = &ref
	}
	// A failed create may already have allocated storage. Compensation uses
	// the original identity even when the returned capacity was invalid.
	reserved := v
	publishing := false
	defer func() {
		if err != nil && !publishing {
			cleanup, stop := context.WithTimeout(context.Background(), 30*time.Second)
			defer stop()
			err = errors.Join(err, s.removeVolume(cleanup, reserved))
		}
	}()
	v.CapacityMiB, err = s.volumes.CreateVolumeData(ctx, v.Ref(), src)
	if err != nil {
		return result, err
	}
	if !v.Ref().Valid() || v.SizeMiB > 0 && v.CapacityMiB != v.SizeMiB || src != nil && src.CapacityMiB != v.CapacityMiB {
		return result, fmt.Errorf("%w: volume capacity not confirmed", sandbox.ErrUnsupported)
	}
	if err = s.volumes.VerifyVolumeData(ctx, v.Ref()); err != nil {
		return result, err
	}
	// Never delete storage after an ambiguous SQLite commit. Startup will
	// clean it up only if the row actually remained unpublished.
	publishing = true
	if err = repo.PublishVolume(v); err != nil {
		return result, err
	}
	return sandbox.Volume{ID: v.ID, Name: v.Name, Runtime: v.Runtime, ParentID: v.ParentID, SizeMiB: v.SizeMiB, CapacityMiB: v.CapacityMiB, CreatedAt: v.CreatedAt}, nil
}

func randArray() (b [16]byte) {
	rand.Read(b[:])
	return b
}

func (s *Service) checkWriterStopped(ctx context.Context, p database.Volume) error {
	users, err := s.repo.WithContext(ctx).VolumeUsers(p.ID, false)
	if err != nil {
		return err
	}
	for _, id := range users {
		info, err := s.Runtime.Inspect(ctx, sandbox.SandboxID(id))
		if err != nil {
			return err
		}
		if info.Running || info.State != "stopped" && info.State != "exited" {
			return fmt.Errorf("%w: stop the writer before creating a volume version", sandbox.ErrConflict)
		}
	}
	return s.volumes.VerifyVolumeData(ctx, p.Ref())
}

func (s *Service) resolveMounts(ctx context.Context, mounts []sandbox.Mount, policy sandbox.SecurityPolicy, req provisionRequest) ([]sandbox.ResolvedMount, error) {
	if len(mounts) == 0 {
		return nil, nil
	}
	if req.reserve || req.pinned != nil {
		return nil, fmt.Errorf("%w: mounts require a fresh sandbox", sandbox.ErrUnsupported)
	}
	if err := sandbox.ValidateMounts(mounts, policy); err != nil {
		return nil, err
	}
	resolved := make([]sandbox.ResolvedMount, 0, len(mounts))
	for _, m := range mounts {
		if req.workspace != nil && sandbox.PathsOverlap(m.Destination, req.workspace.Destination) {
			return nil, fmt.Errorf("%w: mount overlaps workspace", sandbox.ErrInvalidInput)
		}
		parent, ref := "", m.Volume
		if m.ReadOnly {
			parent, ref = m.Volume, m.Version
		}
		v, err := s.lookupVolume(ctx, parent, ref)
		if err != nil {
			return nil, err
		}
		if !m.ReadOnly && policy.StorageMiB > 0 && v.SizeMiB == 0 {
			return nil, fmt.Errorf("%w: a writable-layer limit requires a separate quota on writable volumes", sandbox.ErrInvalidInput)
		}
		if err := s.volumes.VerifyVolumeData(ctx, v.Ref()); err != nil {
			return nil, err
		}
		if m.ReadOnly {
			m.Version = v.Name
		} else {
			m.Volume = v.Name
		}
		resolved = append(resolved, sandbox.ResolvedMount{Mount: m, Ref: v.Ref()})
	}
	slices.SortFunc(resolved, func(a, b sandbox.ResolvedMount) int { return strings.Compare(a.Destination, b.Destination) })
	return resolved, nil
}
