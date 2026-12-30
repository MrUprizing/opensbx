package sandbox

import (
	"context"
	"errors"
	"fmt"
	"path"
	"regexp"
	"strings"
	"time"
)

var ErrVolumeNotFound = errors.New("volume or version not found")

type VolumeCapabilities struct {
	Enabled, Quota, Versions bool
}

type Mount struct {
	Volume, Version, Destination string
	ReadOnly                     bool
}

type Volume struct {
	ID, Name, ParentID, Runtime string
	SizeMiB, CapacityMiB        int64
	CreatedAt                   time.Time
	Attachments                 []string
}

// An empty parent addresses the mutable volume collection. Version names
// are scoped to their parent and resolve to independent immutable IDs.
type Volumes interface {
	CreateVolume(ctx context.Context, parent, name string, sizeMiB int64) (Volume, error)
	ListVolumes(ctx context.Context, parent string) ([]Volume, error)
	GetVolume(ctx context.Context, parent, ref string) (Volume, error)
	DeleteVolume(ctx context.Context, parent, ref string) error
}

// VolumeRef is private to the daemon. Neither native handles nor ownership
// tokens can be supplied by management clients.
type VolumeRef struct {
	ID, Token            string
	SizeMiB, CapacityMiB int64
}

type ResolvedMount struct {
	Mount
	Ref VolumeRef
}

type VolumeDriver interface {
	// A non-nil source is pinned and quiescent for the entire copy.
	CreateVolumeData(ctx context.Context, dst VolumeRef, src *VolumeRef) (capacityMiB int64, err error)
	VerifyVolumeData(context.Context, VolumeRef) error
	// Missing data is success during recovery. Never remove a different owner.
	RemoveVolumeData(context.Context, VolumeRef) error
}

var volumeID = regexp.MustCompile(`^vol-[0-9a-f]{32}$`)
var volumeName = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)
var mountPath = regexp.MustCompile(`^/[a-zA-Z0-9_./-]+$`)

func ValidVolumeName(name string) bool {
	return volumeName.MatchString(name) && !volumeID.MatchString(name)
}

func (r VolumeRef) Valid() bool {
	return volumeID.MatchString(r.ID) && volumeID.MatchString("vol-"+r.Token) &&
		r.SizeMiB >= 0 && r.CapacityMiB >= 0 && (r.SizeMiB == 0 || r.CapacityMiB == 0 || r.SizeMiB == r.CapacityMiB)
}

const MaxMounts = 8

func PathsOverlap(a, b string) bool {
	return a == "/" || b == "/" || strings.HasPrefix(a+"/", b+"/") || strings.HasPrefix(b+"/", a+"/")
}

func ValidateMounts(mounts []Mount, policy SecurityPolicy) error {
	if len(mounts) > MaxMounts {
		return fmt.Errorf("%w: too many mounts (maximum %d)", ErrInvalidInput, MaxMounts)
	}
	for i, m := range mounts {
		if !volumeName.MatchString(m.Volume) || m.Version != "" && !volumeName.MatchString(m.Version) ||
			m.ReadOnly != (m.Version != "") {
			return fmt.Errorf("%w: mount a named volume for writing or a named version read-only", ErrInvalidInput)
		}
		if !m.ReadOnly && (policy.ReadOnly || policy.Profile == "restricted") {
			return fmt.Errorf("%w: writable mounts require a writable root", ErrInvalidInput)
		}
		d := m.Destination
		if !mountPath.MatchString(d) || len(d) > 1024 || path.Clean(d) != d {
			return fmt.Errorf("%w: invalid mount destination", ErrInvalidInput)
		}
		for _, reserved := range []string{"/dev", "/proc", "/sys", "/tmp", "/run", "/etc"} {
			if PathsOverlap(d, reserved) {
				return fmt.Errorf("%w: reserved mount destination", ErrInvalidInput)
			}
		}
		for _, prev := range mounts[:i] {
			if PathsOverlap(d, prev.Destination) || prev.Volume == m.Volume && prev.Version == m.Version {
				return fmt.Errorf("%w: overlapping destinations or repeated volume", ErrInvalidInput)
			}
		}
	}
	return nil
}
