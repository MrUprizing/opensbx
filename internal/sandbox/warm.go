package sandbox

import (
	"context"
	"time"
)

// WarmImage pins the local catalog entry, policy and idle guest size.
type WarmImage struct {
	Ref, Root, Manifest, Isolation string
	Policy                         SecurityPolicy
	Resources                      ResourceLimits
}

type WarmUsage struct {
	Image    WarmImage
	LastUsed time.Time
}

type WarmStatus struct {
	Image         string
	Ready, Target int
	Manual        bool
	Paused        bool
	LastUsed      time.Time
}

type WarmService interface {
	Warm(context.Context, string, int) (WarmStatus, error)
	ListWarm() []WarmStatus
	RemoveWarm(context.Context, string) error
	WarmHistory(context.Context, string) (bool, []WarmUsage, error)
}

// Only the daemon may inspect or consume a private reserve.
type WarmRuntime interface {
	CheckWarm(context.Context, SandboxID, WarmImage) error
	ClaimWarm(context.Context, SandboxID, WarmImage, ResourceLimits, bool, time.Duration) error
	DiscardWarm(context.Context, SandboxID) error
}
