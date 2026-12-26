// Package runtimeio is the private adapter boundary for native execution data.
// These records are not HTTP DTOs and are never returned by the application port.
package runtimeio

import (
	"time"

	"opensbx/internal/sandbox"
)

type ResourceLimits struct {
	Memory int64
	CPUs   float64
}
type CreateSandboxRequest struct {
	PublicID  string
	ImageRoot string
	Name      string
	Tags      map[string]string
	Warm      bool
	Ephemeral bool
	ImageRef  string
	Security  sandbox.SecurityPolicy
	Image     string
	Ports     []string
	Timeout   int
	Resources *ResourceLimits
	Env       []string
}

const DefaultTTL = 15 * time.Minute

// Require both application identities before reserving or creating native resources.
func (r CreateSandboxRequest) ValidateIdentity() error {
	if r.PublicID == "" || r.ImageRoot == "" {
		return sandbox.ErrInvalidInput
	}
	if r.Security.Network == "allowlist" && (r.Warm && !r.Ephemeral || len(r.Ports) > 0 || r.Security.Profile != "compatible") {
		return sandbox.ErrInvalidInput
	}
	return nil
}

func (r CreateSandboxRequest) TTL() time.Duration {
	if r.Timeout <= 0 {
		return DefaultTTL
	}
	return time.Duration(r.Timeout) * time.Second
}

func (r CreateSandboxRequest) Limits() ResourceLimits {
	var limits ResourceLimits
	if r.Resources != nil {
		limits = *r.Resources
	}
	resources := sandbox.ResourceLimits{MemoryMB: limits.Memory, CPUs: limits.CPUs}.WithDefaults()
	return ResourceLimits{Memory: resources.MemoryMB, CPUs: resources.CPUs}
}

type CreateSandboxResponse struct {
	ID, Name string
	Ports    []string
}
type SandboxSummary struct {
	ID, Name, Image, Status, State string
	Ports                          []string
	ExpiresAt                      *time.Time
}
type SandboxDetail struct {
	ID, Name, Image, Status string
	Running                 bool
	Ports                   []string
	Resources               ResourceLimits
	StartedAt, FinishedAt   string
	ExpiresAt               *time.Time
}
type RestartResponse struct {
	Status    string
	Ports     []string
	ExpiresAt *time.Time
}
type SandboxNetwork struct {
	MainPort string
	PortsMap map[string]string
}
type ExecCommandRequest struct {
	Command string
	Args    []string
	Cwd     string
	Env     map[string]string
}
type CommandDetail struct {
	ID, Name       string
	Args           []string
	Cwd, SandboxID string
	ExitCode       *int
	Unobserved     bool
	StartedAt      int64
	FinishedAt     *int64
}
type CommandLogsResponse struct {
	Stdout, Stderr string
	ExitCode       *int
}
type SandboxStats struct {
	CPU    float64
	Memory MemoryUsage
	PIDs   uint64
}
type MemoryUsage struct {
	Usage, Limit uint64
	Percent      float64
}
