package sandbox

import (
	"errors"
	"fmt"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

var ErrConflict = errors.New("sandbox conflict")

var (
	dnsLabel = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]{0,61}[a-z0-9])?$`)
	tagKey   = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,62}$`)
)

// ValidateName checks a user-selected name. The sbx- namespace belongs to
// public IDs and their prefixes, including generated names on VM runtimes.
func ValidateName(name string) error {
	if !dnsLabel.MatchString(name) || strings.HasPrefix(name, "sbx-") {
		return fmt.Errorf("%w: name must be a lowercase DNS label (1-63 characters) outside the sbx- namespace", ErrInvalidInput)
	}
	return nil
}

// ParseTags splits only the first '='. Values may contain commas, spaces and '='.
func ParseTags(pairs []string) (map[string]string, error) {
	if len(pairs) == 0 {
		return nil, nil
	}
	tags := make(map[string]string)
	for _, pair := range pairs {
		key, value, ok := strings.Cut(pair, "=")
		if !ok {
			return nil, fmt.Errorf("%w: expected KEY=VALUE", ErrInvalidInput)
		}
		if _, exists := tags[key]; exists {
			return nil, fmt.Errorf("%w: duplicate tag key", ErrInvalidInput)
		}
		tags[key] = value
	}
	return tags, ValidateTags(tags)
}

func ValidateTags(tags map[string]string) error {
	if len(tags) > 32 {
		return fmt.Errorf("%w: at most 32 tags are allowed", ErrInvalidInput)
	}
	for key, value := range tags {
		if !tagKey.MatchString(key) {
			return fmt.Errorf("%w: tag key must start with a letter or digit and contain 1-63 ASCII letters, digits, dots, underscores or hyphens", ErrInvalidInput)
		}
		if len(value) > 256 || !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 {
			return fmt.Errorf("%w: tag values must be valid UTF-8 up to 256 bytes without control characters", ErrInvalidInput)
		}
	}
	return nil
}
