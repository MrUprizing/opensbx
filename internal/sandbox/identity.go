package sandbox

import (
	"crypto/rand"
	"encoding/hex"
)

func NewID() (SandboxID, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return SandboxID("sbx-" + hex.EncodeToString(b[:])), nil
}
