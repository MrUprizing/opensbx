//go:build linux

package guest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"time"

	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

// File operations execute as the OCI user, with the same root, mount policy
// and cgroup as a normal command. The privileged agent never resolves a path
// supplied by a file request.
func (a *agent) file(req gp.Frame, timeout time.Duration) ([]byte, error) {
	if err := gp.ValidatePath(req.Path); err != nil {
		return nil, err
	}
	var out bytes.Buffer
	var stderr logBuffer
	cmd := helperCommand()
	cmd.Stdin = bytes.NewReader(req.Data)
	cmd.Stdout, cmd.Stderr = &out, &stderr
	req.Process = nil
	id, err := a.start(cmd, req)
	if err != nil {
		return nil, err
	}
	defer id.close()
	timer := time.AfterFunc(timeout, func() { _ = id.signal(9) })
	defer timer.Stop()
	if err := cmd.Wait(); err != nil {
		if detail := stderr.tail(); len(detail) != 0 {
			return nil, errors.New(string(detail))
		}
		return nil, err
	}
	return out.Bytes(), nil
}

func fileOperation(req gp.Frame) error {
	name := req.Path
	switch req.Kind {
	case "list":
		return listDir(name, os.Stdout)
	case "delete":
		abs, err := filepath.Abs(name)
		if err != nil || abs == "/" || filepath.Base(name) == ".." || filepath.Base(name) == "." {
			return sandbox.ErrInvalidInput
		}
		return os.RemoveAll(name)
	case "read", "write":
		flags := os.O_RDONLY
		if req.Kind == "write" {
			if err := os.MkdirAll(filepath.Dir(name), 0755); err != nil {
				return err
			}
			flags = os.O_WRONLY | os.O_CREATE
		}
		f, err := os.OpenFile(name, flags|unix.O_NONBLOCK|unix.O_NOCTTY, 0644)
		if err != nil {
			return err
		}
		defer f.Close()
		stat, err := f.Stat()
		if err != nil || !stat.Mode().IsRegular() {
			return errors.New("guest path must be a regular file")
		}
		if req.Kind == "write" {
			if err := f.Truncate(0); err != nil {
				return err
			}
			_, err = io.Copy(f, os.Stdin)
			return errors.Join(err, f.Close())
		}
		n, err := io.Copy(os.Stdout, io.LimitReader(f, gp.MaxFile+1))
		if n > gp.MaxFile {
			return errors.New("file exceeds 4 MiB")
		}
		return err
	}
	return sandbox.ErrInvalidInput
}

func listDir(name string, out io.Writer) error {
	f, err := os.OpenFile(name, unix.O_DIRECTORY|unix.O_RDONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return writeListing(f, out, gp.MaxFile)
}

func writeListing(f *os.File, out io.Writer, limit int) error {
	total := 0
	for {
		entries, err := f.Readdir(128)
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		for _, entry := range entries {
			line := fmt.Sprintf("%s %12d %s %s\n", entry.Mode(), entry.Size(), entry.ModTime().UTC().Format(time.RFC3339), entry.Name())
			total += len(line)
			if total > limit {
				return errors.New("directory listing exceeds 4 MiB")
			}
			if _, err := io.WriteString(out, line); err != nil {
				return err
			}
		}
	}
}
