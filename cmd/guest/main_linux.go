//go:build linux

// Build statically (CGO_ENABLED=0) and install as /init in the initramfs.
package main

import (
	"fmt"
	"os"

	"opensbx/internal/guest"
)

func main() {
	if err := guest.Run(); err != nil {
		fmt.Fprintln(os.Stderr, "opensbx:", err)
		os.Exit(125)
	}
}
