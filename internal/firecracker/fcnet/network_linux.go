package fcnet

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"opensbx/internal/sandbox"
)

type network struct {
	networkState
	stat           func(string) (os.FileInfo, error)
	pipe           func() (*os.File, *os.File, error)
	start          func(*exec.Cmd) error
	combinedOutput func(*exec.Cmd) ([]byte, error)
}

func localNetwork() network {
	return network{
		networkState: localState(), stat: os.Stat, pipe: os.Pipe,
		start: (*exec.Cmd).Start, combinedOutput: (*exec.Cmd).CombinedOutput,
	}
}

func (n network) provision(ctx context.Context, id string, uid int, ports []sandbox.Port) (_ Config, err error) {
	dir, err := n.acquire(id, true)
	if err != nil {
		return Config{}, err
	}
	defer dir.Close()
	defer func() {
		if err != nil {
			cleanup, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			err = errors.Join(err, n.release(cleanup, dir.Name()))
		}
	}()
	ns, err := n.setup(ctx, dir.Name(), uid)
	if err != nil {
		return Config{}, err
	}
	udp := slices.ContainsFunc(ports, func(p sandbox.Port) bool { return p.Protocol == "udp" })
	if udp {
		if err := n.guardLoopback(ctx, ns); err != nil {
			return Config{}, err
		}
	}
	if err := n.launch(ctx, dir.Name(), ns, udp); err != nil {
		return Config{}, err
	}
	cfg := config(id, ns)
	socket := apiSocket{path: dir.Name() + "/api"}
	if err := publish(ctx, cfg, ports, socket.bind); err != nil {
		return Config{}, err
	}
	if err := n.unlink(socket.path); err != nil {
		return Config{}, err
	}
	if err := ctx.Err(); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func (n network) remove(ctx context.Context, id string) error {
	dir, err := n.acquire(id, false)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer dir.Close()
	return n.release(ctx, dir.Name())
}

// Use a child namespace from the first instruction of ip. Never setns on a
// Go thread, modify /run/netns mount propagation or configure a host link.
// The open batch pipe pins the child until we have recorded and bound its ns.
func (n network) setup(ctx context.Context, dir string, uid int) (string, error) {
	ip := "/usr/sbin/ip"
	if _, err := n.stat(ip); errors.Is(err, os.ErrNotExist) {
		ip = "/usr/bin/ip"
	}
	cmd := exec.CommandContext(ctx, ip, "-batch", "-")
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWNET}
	cmd.Env = []string{"LC_ALL=C"}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	in, err := cmd.StdinPipe()
	if err != nil {
		return "", err
	}
	if err := n.start(cmd); err != nil {
		return "", fmt.Errorf("start ip in new network namespace: %w", err)
	}
	ns, err := n.pin(dir, fmt.Sprintf("/proc/%d/ns/net", cmd.Process.Pid))
	if err == nil {
		_, err = fmt.Fprintf(in, `link add br0 type bridge
tuntap add dev %s mode tap user %d vnet_hdr
tuntap add dev uplink mode tap
link set %s master br0 up
link set uplink master br0 up
link set br0 up
link set lo up
`, tap, uid, tap)
	}
	in.Close()
	if waitErr := cmd.Wait(); waitErr != nil {
		return "", errors.Join(err, fmt.Errorf("configure Firecracker network: %w: %s", waitErr, stderr.String()))
	}
	return ns, err
}

// libslirp 4.7 applies disable_host_loopback to UDP replies to forwarded
// clients, too. In UDP mode enforce the restriction on the private bridge
// instead. Only replies to inbound flows may reach the gateway. Install
// before starting slirp and fail closed if bridge conntrack is unavailable.
func (n network) guardLoopback(ctx context.Context, ns string) error {
	cmd := exec.CommandContext(ctx, "/usr/bin/nsenter", "--net="+ns, "--", "/usr/sbin/nft", "-f", "-")
	cmd.Env = []string{"LC_ALL=C"}
	cmd.Stdin = strings.NewReader(`table bridge fcnet {
	chain outbound {
		type filter hook forward priority filter; policy accept;
		oifname != "uplink" accept
		ether type arp accept
		ether type != ip drop
		ip saddr != ` + guest + ` drop
		ip daddr 10.0.2.2 ct direction reply ct state established accept
		ip daddr { 0.0.0.0, 127.0.0.0/8, 10.0.2.2, 255.255.255.255 } drop
	}
}
`)
	if out, err := n.combinedOutput(cmd); err != nil {
		return fmt.Errorf("guard Firecracker UDP forwarding: %w: %s", err, out)
	}
	return nil
}

// slirp runs in the host network namespace and attaches only its TAP to the bridge.
// A separate session, no inherited stdio and no CommandContext let it outlive
// the helper. The ready byte confirms both the TAP and the API are available.
func (n network) launch(ctx context.Context, dir, ns string, udp bool) error {
	if err := unix.Mkfifo(dir+"/exit", 0600); err != nil {
		return err
	}
	exit, err := n.openFile(dir+"/exit", os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return err
	}
	defer exit.Close()
	r, w, err := n.pipe()
	if err != nil {
		return err
	}
	defer r.Close()
	// Make all mounts recursively private before slirp sets up its sandbox.
	// unshare execs in place, preserving the ready and shutdown descriptors.
	args := []string{"--mount", "--propagation", "private", "--", "/usr/bin/slirp4netns",
		"--netns-type=path", "--enable-sandbox", "--enable-seccomp", "--exit-fd=3",
		"--ready-fd=4", "--api-socket=" + dir + "/api"}
	if !udp {
		args = append(args, "--disable-host-loopback")
	}
	cmd := exec.Command("/usr/bin/unshare", append(args, ns, "uplink")...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = []string{"LC_ALL=C"}
	cmd.ExtraFiles = []*os.File{exit, w}
	err = n.start(cmd)
	w.Close()
	if err != nil {
		return fmt.Errorf("start slirp4netns: %w", err)
	}
	go cmd.Wait()
	stop := context.AfterFunc(ctx, func() { r.Close() })
	defer stop()
	var ready [1]byte
	if n, err := r.Read(ready[:]); err != nil || n != 1 || ready[0] != '1' {
		_ = cmd.Process.Kill()
		return errors.Join(errors.New("slirp4netns did not become ready"), ctx.Err(), err)
	}
	return nil
}
