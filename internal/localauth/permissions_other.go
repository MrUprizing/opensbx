//go:build !unix && !windows

package localauth

import (
	"errors"
	"os"
)

var errUnsupported = errors.New("automatic key storage unavailable on this platform; set API_KEY")

func createPrivate(string) (*os.File, error) { return nil, errUnsupported }
func checkPrivate(string, bool) error        { return errUnsupported }
