// Package localauth manages the per-data-directory management credential.
package localauth

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

const keyFile = "api.key"

// EnsureKey runs only in the daemon, under the data directory's server lock.
func EnsureKey(dir string) (string, error) {
	key, err := ReadKey(dir)
	if !errors.Is(err, os.ErrNotExist) {
		return key, err
	}
	var secret [32]byte
	rand.Read(secret[:])
	key = hex.EncodeToString(secret[:])
	if err := publishPrivate(dir, filepath.Join(dir, keyFile), key+"\n"); err != nil {
		return "", err
	}
	return ReadKey(dir)
}

// Both the key and the endpoint lock must be private: on some platforms a
// reader can take an exclusive lock on a stale file and impersonate a daemon.
func publishPrivate(dir, path, contents string) error {
	tmp, err := createPrivate(dir)
	if err != nil {
		return err
	}
	defer os.Remove(tmp.Name())
	_, err = tmp.WriteString(contents)
	if closeErr := tmp.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(tmp.Name(), path)
}

func privateFile(path string) (os.FileInfo, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s must be a regular file, not a link or device", path)
	}
	return info, checkPrivate(path, false)
}

// ReadKey never creates or fixes credentials on the client's behalf.
func ReadKey(dir string) (string, error) {
	if err := checkPrivate(dir, true); err != nil {
		return "", err
	}
	path := filepath.Join(dir, keyFile)
	info, err := privateFile(path)
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	opened, err := f.Stat()
	if err != nil || !os.SameFile(info, opened) {
		return "", fmt.Errorf("cannot verify %s", path)
	}
	data, err := io.ReadAll(io.LimitReader(f, 66))
	if err != nil {
		return "", err
	}
	if len(data) != 65 || data[64] != '\n' {
		return "", fmt.Errorf("invalid management key in %s", path)
	}
	key := string(data[:64])
	if _, err := hex.DecodeString(key); err != nil {
		return "", fmt.Errorf("invalid management key in %s", path)
	}
	return key, nil
}
