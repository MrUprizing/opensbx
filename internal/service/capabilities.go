package service

import (
	"context"

	"opensbx/internal/sandbox"
)

func (s *Service) Events(ctx context.Context, id sandbox.SandboxID) (sandbox.History, error) {
	return s.repo.WithContext(ctx).Events(s.caps.Runtime, string(id))
}

func (s *Service) RecoverySummary(ctx context.Context) (sandbox.RecoverySummary, error) {
	return s.repo.WithContext(ctx).RecoverySummary(s.caps.Runtime)
}

// DoctorCapabilities provides the selected runtime capabilities and daemon minimum.
func (s *Service) DoctorCapabilities() (sandbox.Capabilities, string) {
	minimum := s.minimum
	if minimum == "" {
		minimum = "compatible"
	}
	return s.caps, minimum
}
