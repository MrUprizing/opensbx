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

type ImageMetrics struct {
	Runtime, ImageRoot              string
	Creations, WarmHits, WarmMisses int64
	AverageMS                       float64
	LastUsed                        time.Time
}

type WarmStatus struct {
	Image         string
	Network       string
	Ready, Target int
	Manual        bool
	Paused        bool
	LastUsed      time.Time
}

type WarmService interface {
	ImageMetrics(context.Context) ([]ImageMetrics, error)
	WarmWithSecurity(context.Context, string, int, SecurityOptions) (WarmStatus, error)
	ListWarm() []WarmStatus
	RemoveWarm(context.Context, string) error
	WarmHistory(context.Context, string) (bool, []WarmUsage, error)
}

// Only the daemon may inspect or consume a private reserve.
type WarmRuntime interface {
	CheckWarm(context.Context, SandboxID, WarmImage) error
	ClaimWarm(context.Context, SandboxID, WarmImage, CreateOptions, bool) error
	DiscardWarm(context.Context, SandboxID) error
}
