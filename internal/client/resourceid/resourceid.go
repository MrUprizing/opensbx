// Package resourceid validates resource path segments for the CLI and templates.
package resourceid

import (
	"errors"
	"regexp"
)

var pattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,63}$`)

func Valid(value string) bool { return pattern.MatchString(value) }

func ValidateSnapshot(value string) error {
	if !Valid(value) {
		return errors.New("snapshot name or ID must match [A-Za-z0-9][A-Za-z0-9._-]{0,63}")
	}
	return nil
}
