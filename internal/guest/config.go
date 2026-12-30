//go:build linux

// Package guest implements the trusted initramfs agent. It deliberately has
// no dependency on the host runtime, image store or database.
package guest

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"os"
	"path"
	"strconv"
	"strings"

	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func validateConfig(c gp.Config) error {
	p := c.Security
	if err := sandbox.ValidateMounts(c.Mounts, p); err != nil {
		return err
	}
	if p.Version > 1 || p.Version < 0 || p.StorageMiB != 0 ||
		(p.Profile != "" && p.Profile != "compatible" && p.Profile != "restricted") ||
		(p.Network != "" && p.Network != "none" && p.Network != "default") {
		return sandbox.ErrUnsupported
	}
	if p.PIDs < 0 || p.PIDs > 1<<31-1 || (p.ReadOnly && p.TmpMiB != 64) || (!p.ReadOnly && p.TmpMiB != 0) ||
		(p.Profile == "restricted" && (!p.DropAllCapabilities || !p.NoNewPrivileges || !p.ReadOnly || p.Network != "none" || p.PIDs < 1 || p.PIDs > 128)) {
		return errors.New("incomplete guest security policy")
	}
	if c.WorkingDir != "" && (!path.IsAbs(c.WorkingDir) || gp.ValidatePath(c.WorkingDir) != nil) {
		return errors.New("invalid OCI working directory")
	}
	if len(c.Env) > 1024 || len(c.User) > 4096 || strings.ContainsRune(c.User, 0) {
		return sandbox.ErrInvalidInput
	}
	n := 0
	for _, kv := range c.Env {
		n += len(kv) + 1
		k, _, ok := strings.Cut(kv, "=")
		if !ok || k == "" || strings.ContainsRune(kv, 0) || n > 128<<10 {
			return errors.New("invalid OCI environment")
		}
	}
	if c.Address == "" {
		if c.Gateway != "" || c.DNS != "" {
			return sandbox.ErrInvalidInput
		}
		return nil
	}
	ip, err := netip.ParsePrefix(c.Address)
	if err != nil || !ip.Addr().Is4() || p.Network == "none" {
		return errors.New("invalid guest network")
	}
	for _, v := range []string{c.Gateway, c.DNS} {
		if v != "" {
			if a, err := netip.ParseAddr(v); err != nil || !a.Is4() {
				return sandbox.ErrInvalidInput
			}
		}
	}
	return nil
}

type credentials struct {
	UID, GID int
	Home     string
}

func numericID(s string) (int, bool) {
	n, err := strconv.ParseUint(s, 10, 32)
	return int(n), err == nil && n < 1<<32-1
}

// Linux stat's second field can contain spaces, closing parentheses and
// newlines. Field 22 is relative to the final ')' rather than the first.
func parseStart(stat string) (uint64, error) {
	end := strings.LastIndexByte(stat, ')')
	fields := strings.Fields(stat[end+1:])
	if end < 0 || len(fields) < 20 {
		return 0, errors.New("invalid process stat")
	}
	return strconv.ParseUint(fields[19], 10, 64)
}

// Only regular, bounded files inside the still-idle image may supply IDs.
func lookup(root *os.Root, file, key string, fields int) ([]string, error) {
	info, err := root.Stat(file)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil || !info.Mode().IsRegular() || info.Size() > 4<<20 {
		return nil, errors.New("invalid OCI account database")
	}
	f, err := root.Open(file)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	num, numeric := numericID(key)
	scanner := bufio.NewScanner(io.LimitReader(f, 4<<20))
	for scanner.Scan() {
		line := strings.Split(scanner.Text(), ":")
		if len(line) < fields {
			continue
		}
		id, ok := numericID(line[2])
		if ok && ((numeric && id == num) || (!numeric && key == line[0])) {
			return line, nil
		}
	}
	return nil, scanner.Err()
}

func resolveUser(root *os.Root, user string) (credentials, error) {
	c := credentials{Home: "/"}
	name, group, explicit := strings.Cut(user, ":")
	if name == "" {
		if explicit {
			return c, sandbox.ErrInvalidInput
		}
		name = "0"
	}
	uid, numeric := numericID(name)
	entry, err := lookup(root, "etc/passwd", name, 7)
	if err != nil {
		return c, err
	}
	if entry != nil {
		c.UID, _ = numericID(entry[2])
		gid, ok := numericID(entry[3])
		if !ok {
			return c, errors.New("invalid OCI primary group")
		}
		c.GID = gid
		if path.IsAbs(entry[5]) && gp.ValidatePath(entry[5]) == nil {
			c.Home = entry[5]
		}
	} else if numeric {
		c.UID = uid
		if uid == 0 {
			c.Home = "/root"
		}
	} else {
		return c, errors.New("unknown OCI user")
	}
	if explicit {
		if gid, ok := numericID(group); ok {
			c.GID = gid
		} else {
			entry, err := lookup(root, "etc/group", group, 3)
			if err != nil || entry == nil || group == "" {
				return c, errors.New("unknown OCI group")
			}
			c.GID, _ = numericID(entry[2])
		}
	}
	return c, nil
}

func environment(base []string, overrides map[string]string, home string, tty bool) ([]string, string) {
	values := map[string]string{"HOME": home, "PATH": "/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	if tty {
		values["TERM"] = "xterm"
	}
	for _, entry := range base {
		k, v, _ := strings.Cut(entry, "=")
		values[k] = v
	}
	for k, v := range overrides {
		values[k] = v
	}
	env := make([]string, 0, len(values))
	for k, v := range values {
		env = append(env, fmt.Sprintf("%s=%s", k, v))
	}
	return env, values["PATH"]
}
