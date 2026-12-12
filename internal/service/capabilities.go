package service

import "opensbx/internal/sandbox"

// DoctorCapabilities provides the selected runtime capabilities and daemon minimum.
func (s *Service) DoctorCapabilities() (sandbox.Capabilities, string) {
	minimum := s.minimum
	if minimum == "" {
		minimum = "compatible"
	}
	return s.caps, minimum
}
