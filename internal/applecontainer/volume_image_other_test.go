//go:build !darwin

package applecontainer

import (
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/sandbox"
)

func TestAppleVolumesRefuseImageAccessWithoutDarwin(t *testing.T) {
	src, dst := volumeFixtureConfig(fixtureVolume("a").Ref()), volumeFixtureConfig(fixtureVolume("b").Ref())
	c, _ := testClient(t, expectCLI(t, volumeStep(src)))
	require.ErrorIs(t, c.RemoveVolumeData(t.Context(), fixtureVolume("a").Ref()), sandbox.ErrUnsupported)
	require.ErrorIs(t, cloneVolumeImage(src, dst), sandbox.ErrUnsupported)
}
