package sandbox

import (
	"regexp"
	"testing"
)

func TestNewIDGeneratesUniquePublicSandboxIDs(t *testing.T) {
	pattern := regexp.MustCompile(`^sbx-[0-9a-f]{32}$`)
	first, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	second, err := NewID()
	if err != nil {
		t.Fatal(err)
	}
	if !pattern.MatchString(string(first)) || !pattern.MatchString(string(second)) {
		t.Fatalf("invalid sandbox identity %q / %q", first, second)
	}
	if first == second {
		t.Fatalf("public ID collision: %q", first)
	}
}
