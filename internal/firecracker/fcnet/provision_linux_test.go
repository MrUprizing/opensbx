package fcnet

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// Keep real process pipes, descriptor inheritance and Wait semantics. Only
// the replacement commands below may run, never the privileged binaries.
type networkCommands struct {
	ipScript, readyScript string
	batch                 bytes.Buffer
	ns, rules             string
	commands              []string
	slirpArgs             []string
	onLaunch              func(string)
}

func isolatedNetwork(t *testing.T) (network, *networkCommands) {
	t.Helper()
	t.Chdir(t.TempDir()) // Keep the API path within sockaddr_un even for long test names.
	n := localNetwork()
	n.networkState = isolatedState(t)
	n.root = "state"
	f := &networkCommands{ipScript: "/bin/cat", readyScript: "printf 1 >&4"}
	n.stat = func(path string) (os.FileInfo, error) {
		require.Equal(t, "/usr/sbin/ip", path)
		return nil, os.ErrNotExist
	}
	n.mount = func(source, target, _ string, flags uintptr, _ string) error {
		require.Regexp(t, `^/proc/[0-9]+/ns/net$`, source)
		require.Equal(t, uintptr(unix.MS_BIND), flags)
		require.FileExists(t, target)
		f.ns = target
		return nil
	}
	n.combinedOutput = func(cmd *exec.Cmd) ([]byte, error) {
		f.commands = append(f.commands, cmd.Path)
		require.Equal(t, []string{"LC_ALL=C"}, cmd.Env)
		require.Equal(t, []string{"/usr/bin/nsenter", "--net=" + f.ns, "--", "/usr/sbin/nft", "-f", "-"}, cmd.Args)
		rules, err := io.ReadAll(cmd.Stdin)
		f.rules = string(rules)
		return nil, err
	}
	n.start = func(cmd *exec.Cmd) error {
		require.Equal(t, []string{"LC_ALL=C"}, cmd.Env)
		f.commands = append(f.commands, cmd.Path)
		var script string
		switch cmd.Path {
		case "/usr/bin/ip", "/usr/sbin/ip":
			require.Equal(t, []string{cmd.Path, "-batch", "-"}, cmd.Args)
			require.Equal(t, uintptr(unix.CLONE_NEWNET), cmd.SysProcAttr.Cloneflags)
			cmd.SysProcAttr = nil
			cmd.Stdout = &f.batch
			script = f.ipScript
		case "/usr/bin/unshare":
			require.True(t, cmd.SysProcAttr.Setsid)
			require.Nil(t, cmd.Cancel)
			require.Len(t, cmd.ExtraFiles, 2)
			require.Equal(t, n.root+"/"+testID+"/exit", cmd.ExtraFiles[0].Name())
			f.slirpArgs = cmd.Args
			if f.onLaunch != nil {
				f.onLaunch(n.root + "/" + testID + "/api")
			}
			script = f.readyScript
		default:
			return fmt.Errorf("unexpected program %s", cmd.Path)
		}
		cmd.Path = "/bin/sh"
		cmd.Args = []string{cmd.Path, "-c", script}
		return cmd.Start()
	}
	return n, f
}

func listenAPI(t *testing.T, path string) *net.UnixListener {
	t.Helper()
	l, err := net.ListenUnix("unix", &net.UnixAddr{Name: path, Net: "unix"})
	require.NoError(t, err)
	t.Cleanup(func() { l.Close() })
	require.NoError(t, l.SetDeadline(time.Now().Add(5*time.Second)))
	return l
}

func serveForwards(l *net.UnixListener, count int) (map[string]string, error) {
	ports := make(map[string]string)
	for range count {
		c, err := l.AcceptUnix()
		if err != nil {
			return nil, err
		}
		defer c.Close()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		request, err := io.ReadAll(c)
		if err != nil {
			return nil, err
		}
		var msg struct {
			Arguments struct {
				Proto string
				Host  int `json:"host_port"`
				Guest int `json:"guest_port"`
			}
		}
		if err := json.Unmarshal(request, &msg); err != nil {
			return nil, err
		}
		args := msg.Arguments
		if args.Host < 1 || args.Host > 65535 {
			return nil, fmt.Errorf("invalid host port %d", args.Host)
		}
		ports[fmt.Sprintf("%d/%s", args.Guest, args.Proto)] = strconv.Itoa(args.Host)
		if _, err := io.WriteString(c, `{"return":{"id":1}}`); err != nil {
			return nil, err
		}
	}
	return ports, nil
}

func TestProvisionAndRemoveNetwork(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		t.Run(proto, func(t *testing.T) {
			n, f := isolatedNetwork(t)
			require.NoError(t, n.removeByID(t.Context(), testID))
			ports := []string{"8080", "08080/tcp"}
			wantCommands := []string{"/usr/bin/ip", "/usr/bin/unshare"}
			if proto == "udp" {
				ports = append(ports, "53/udp")
				n.stat = func(string) (os.FileInfo, error) { return nil, nil }
				wantCommands = []string{"/usr/sbin/ip", "/usr/bin/nsenter", "/usr/bin/unshare"}
			}
			done := make(chan error, 1)
			var published map[string]string
			f.onLaunch = func(path string) {
				l := listenAPI(t, path)
				go func() {
					var err error
					published, err = serveForwards(l, len(ports)-1)
					done <- err
				}()
			}
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			cfg, err := n.create(ctx, testID, 12345, ports)
			require.NoError(t, err)
			require.NoError(t, <-done)
			require.Equal(t, published, cfg.Ports)
			require.Contains(t, cfg.Ports, "8080/tcp")
			require.Equal(t, wantCommands, f.commands)
			require.Equal(t, f.ns, cfg.Namespace)
			require.FileExists(t, cfg.Namespace)
			require.Equal(t, "02:01:23:45:67:89", cfg.MAC)
			require.Contains(t, f.batch.String(), "link add br0 type bridge\n")
			require.Contains(t, f.batch.String(), "tuntap add dev fc0 mode tap user 12345 vnet_hdr\n")
			for _, dev := range []string{cfg.TAP, "uplink"} {
				require.Contains(t, f.batch.String(), "link set "+dev+" master br0 up\n")
			}
			for _, flag := range []string{"--mount", "--enable-sandbox", "--enable-seccomp", "--exit-fd=3", "--ready-fd=4", "--api-socket=" + n.root + "/" + testID + "/api"} {
				require.Contains(t, f.slirpArgs, flag)
			}
			require.Contains(t, strings.Join(f.slirpArgs, " "), "--propagation private -- /usr/bin/slirp4netns --netns-type=path")
			require.Equal(t, []string{cfg.Namespace, "uplink"}, f.slirpArgs[len(f.slirpArgs)-2:])
			if proto == "udp" {
				require.Contains(t, cfg.Ports, "53/udp")
				require.NotContains(t, f.slirpArgs, "--disable-host-loopback")
				require.Contains(t, f.rules, `oifname != "uplink" accept`)
				require.Contains(t, f.rules, "ip saddr != 10.0.2.100 drop")
				require.Contains(t, f.rules, "ip daddr 10.0.2.2 ct direction reply ct state established accept")
				require.Contains(t, f.rules, "ip daddr { 0.0.0.0, 127.0.0.0/8, 10.0.2.2, 255.255.255.255 } drop")
			} else {
				require.Contains(t, f.slirpArgs, "--disable-host-loopback")
			}
			_, err = os.Lstat(n.root + "/" + testID + "/api")
			require.ErrorIs(t, err, os.ErrNotExist)
			_, err = n.create(ctx, testID, 12345, nil)
			require.ErrorIs(t, err, os.ErrExist)
			require.FileExists(t, cfg.Namespace)
			require.NoError(t, n.removeByID(ctx, testID))
			require.NoDirExists(t, n.root+"/"+testID)
			require.NoError(t, n.removeByID(ctx, testID))
		})
	}
}

func TestProvisionRollsBackFailures(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		fail       func(*network, *networkCommands)
	}{
		{"ip start", "start ip", func(n *network, _ *networkCommands) {
			n.start = func(cmd *exec.Cmd) error {
				cmd.Path = "./missing-ip"
				return cmd.Start()
			}
		}},
		{"ip batch", "bad tap", func(_ *network, f *networkCommands) {
			f.ipScript = "/bin/cat; echo 'bad tap' >&2; exit 1"
		}},
		{"pin", "pin Firecracker namespace", func(n *network, _ *networkCommands) {
			n.mount = func(string, string, string, uintptr, string) error { return unix.EPERM }
		}},
		{"guard", "conntrack unavailable", func(n *network, _ *networkCommands) {
			n.combinedOutput = func(*exec.Cmd) ([]byte, error) {
				return []byte("conntrack unavailable"), unix.ENOTSUP
			}
		}},
		{"ready pipe", unix.EMFILE.Error(), func(n *network, _ *networkCommands) {
			n.pipe = func() (*os.File, *os.File, error) { return nil, nil, unix.EMFILE }
		}},
		{"slirp start", "start slirp4netns", func(n *network, _ *networkCommands) {
			start := n.start
			n.start = func(cmd *exec.Cmd) error {
				if cmd.Path == "/usr/bin/unshare" {
					return unix.EACCES
				}
				return start(cmd)
			}
		}},
		{"bad ready byte", "did not become ready", func(_ *network, f *networkCommands) {
			f.readyScript = "printf 0 >&4"
		}},
		{"publish", "publish 53/udp", func(_ *network, _ *networkCommands) {}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			n, f := isolatedNetwork(t)
			tc.fail(&n, f)
			cfg, err := n.create(t.Context(), testID, 12345, []string{"53/udp"})
			require.ErrorContains(t, err, tc.want)
			require.Empty(t, cfg)
			require.NoDirExists(t, n.root+"/"+testID)
			if tc.name == "guard" {
				require.Empty(t, f.slirpArgs, "must fail closed before launch")
			}
			if tc.name == "pin" {
				require.Empty(t, f.batch.String(), "must pin before configuring links")
			}
		})
	}
}

func TestProvisionPreservesCleanupErrorAndAllowsRetry(t *testing.T) {
	n, _ := isolatedNetwork(t)
	n.unlink = func(path string) error {
		if strings.HasSuffix(path, "/api") {
			return os.Remove(path)
		}
		return unix.EACCES
	}
	_, err := n.create(t.Context(), testID, 12345, nil)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorIs(t, err, unix.EACCES)
	require.DirExists(t, n.root+"/"+testID)
	n.unlink = os.Remove
	n.euid = func() int { return 1000 }
	require.ErrorContains(t, n.removeByID(t.Context(), testID), "requires root")
	n.euid = func() int { return 0 }
	require.NoError(t, n.removeByID(t.Context(), testID))
	require.NoDirExists(t, n.root+"/"+testID)
}

func TestProvisionCancellationRollsBack(t *testing.T) {
	for _, stage := range []string{"waiting for ready", "publishing", "after unlink"} {
		t.Run(stage, func(t *testing.T) {
			n, f := isolatedNetwork(t)
			ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
			defer cancel()
			var ports []string
			switch stage {
			case "waiting for ready":
				f.readyScript = "exec /bin/sleep 10"
				f.onLaunch = func(string) { cancel() }
			case "publishing":
				ports = []string{"8080"}
				done := make(chan struct{})
				defer close(done)
				f.onLaunch = func(path string) {
					l := listenAPI(t, path)
					go func() {
						c, err := l.Accept()
						if err != nil {
							return
						}
						defer c.Close()
						io.Copy(io.Discard, c)
						cancel()
						// Wait for cancellation to close the client, not a peer EOF.
						<-done
					}()
				}
			case "after unlink":
				f.onLaunch = func(path string) { listenAPI(t, path) }
				n.unlink = func(path string) error {
					err := os.Remove(path)
					if strings.HasSuffix(path, "/api") {
						cancel()
					}
					return err
				}
			}
			_, err := n.create(ctx, testID, 12345, ports)
			if stage == "publishing" {
				require.ErrorContains(t, err, "publish 8080/tcp")
				require.ErrorIs(t, err, net.ErrClosed)
			} else {
				require.ErrorIs(t, err, context.Canceled)
			}
			require.NoDirExists(t, n.root+"/"+testID)
		})
	}
}

func TestLaunchRejectsUnusableShutdownFIFO(t *testing.T) {
	n, f := isolatedNetwork(t)
	dir := t.TempDir()
	n.openFile = func(string, int, os.FileMode) (*os.File, error) { return nil, unix.EACCES }
	require.ErrorIs(t, n.launch(t.Context(), dir, "ns", false), unix.EACCES)
	require.ErrorIs(t, n.launch(t.Context(), dir, "ns", false), unix.EEXIST)
	require.Empty(t, f.commands)
}
