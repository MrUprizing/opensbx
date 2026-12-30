//go:build !darwin

package applecontainer

import "opensbx/internal/sandbox"

func checkVolumeImage(volumeConfig) error { return sandbox.ErrUnsupported }

func cloneVolumeImage(volumeConfig, volumeConfig) error { return sandbox.ErrUnsupported }
