//go:build integration

package fcnet

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// Run only on a dedicated Linux host, as root. The helper that creates the
// network exits before we exercise either published port or remove the network.
func TestIntegrationFirecrackerNetwork(t *testing.T) {
	if os.Getenv("OPENSBX_FCNET_INTEGRATION") != "1" {
		t.Skip("set OPENSBX_FCNET_INTEGRATION=1 on a dedicated Linux host")
	}
	before := hostMounts(t)
	t.Cleanup(func() {
		if after := hostMounts(t); !maps.Equal(before, after) {
			t.Errorf("host mounts changed: before=%v after=%v", before, after)
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), 45*time.Second)
	defer cancel()
	var key [16]byte
	rand.Read(key[:])
	id := hex.EncodeToString(key[:])
	t.Cleanup(func() {
		if err := Remove(context.Background(), id); err != nil {
			t.Error(err)
		}
	})
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	creator := exec.CommandContext(ctx, exe, "-test.run=^TestFCNetHelper$")
	creator.Env = append(os.Environ(), "FCNET_CREATE="+id)
	out, err := creator.CombinedOutput()
	if err != nil {
		t.Fatalf("create: %v: %s", err, out)
	}
	var cfg Config
	if err := json.NewDecoder(bytes.NewReader(out)).Decode(&cfg); err != nil {
		t.Fatal(err)
	}
	if _, err := Create(ctx, id, 65534, nil); !errors.Is(err, os.ErrExist) {
		t.Fatalf("duplicate create: %v", err)
	}
	probe, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer probe.Close()
	_, port, _ := net.SplitHostPort(probe.LocalAddr().String())
	peer := exec.CommandContext(ctx, "nsenter", "--net="+cfg.Namespace, "--", exe, "-test.run=^TestFCNetHelper$")
	peer.Env = append(os.Environ(), "FCNET_PEER="+id, "FCNET_NS="+cfg.Namespace, "FCNET_PROBE="+port)
	peer.Stderr = os.Stderr
	stdout, err := peer.StdoutPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := peer.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if peer.ProcessState == nil {
			peer.Process.Kill()
			peer.Wait()
		}
	}()
	reader := bufio.NewReader(stdout)
	if ready, err := reader.ReadString('\n'); ready != "ready\n" || err != nil {
		rest, _ := io.ReadAll(reader)
		t.Fatalf("peer: %v %s%s", err, ready, rest)
	}
	for _, proto := range []string{"tcp", "udp"} {
		addr := "127.0.0.1:" + cfg.Ports["8080/"+proto]
		c, err := net.DialTimeout(proto+"4", addr, 5*time.Second)
		if err != nil {
			t.Fatal(err)
		}
		c.SetDeadline(time.Now().Add(5 * time.Second))
		_, err = io.WriteString(c, proto)
		var reply [3]byte
		_, readErr := io.ReadFull(c, reply[:])
		c.Close()
		if err != nil || readErr != nil || string(reply[:]) != proto {
			t.Fatalf("%s echo: %q, %v %v", proto, reply, err, readErr)
		}
	}
	rest, _ := io.ReadAll(reader)
	if err := peer.Wait(); err != nil {
		t.Fatalf("peer: %v %s", err, rest)
	}
	probe.SetReadDeadline(time.Now().Add(100 * time.Millisecond))
	if _, _, err := probe.ReadFrom(make([]byte, 64)); !errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatalf("guest could initiate UDP to host loopback: %v", err)
	}
	if err := Remove(ctx, id); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Lstat(cfg.Namespace); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("namespace still mounted")
	}
	for key, port := range cfg.Ports {
		addr := "127.0.0.1:" + port
		var c io.Closer
		if strings.HasSuffix(key, "/tcp") {
			c, err = net.Listen("tcp4", addr)
		} else {
			c, err = net.ListenPacket("udp4", addr)
		}
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
}

func hostMounts(t *testing.T) map[string]string {
	t.Helper()
	data, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		t.Fatal(err)
	}
	mounts := make(map[string]string)
	for line := range strings.Lines(string(data)) {
		fields := strings.Fields(line)
		switch fields[4] {
		case "/", "/sys", "/sys/fs/cgroup", "/proc", "/run", "/dev":
			mounts[fields[4]] = fields[0]
		}
	}
	return mounts
}

func TestFCNetHelper(t *testing.T) {
	if os.Getenv("OPENSBX_FCNET_INTEGRATION") != "1" {
		t.Skip()
	}
	if id := os.Getenv("FCNET_CREATE"); id != "" {
		cfg, err := Create(t.Context(), id, 65534, []string{"8080", "8080/udp"})
		if err != nil {
			t.Fatal(err)
		}
		if err := json.NewEncoder(os.Stdout).Encode(cfg); err != nil {
			t.Fatal(err)
		}
		return
	}
	id := os.Getenv("FCNET_PEER")
	if !validID.MatchString(id) {
		t.Skip()
	}
	want, err := os.Stat(os.Getenv("FCNET_NS"))
	if err != nil {
		t.Fatal(err)
	}
	current, err := os.Stat("/proc/self/ns/net")
	if err != nil || !os.SameFile(current, want) {
		t.Fatal("peer outside its assigned network namespace")
	}
	// A veth peer exercises bridge forwarding, unlike assigning the IP to
	// the bridge itself, which would bypass the guest traffic filters.
	cfg := config(id, "")
	ip := exec.Command("ip", "-batch", "-")
	ip.Stdin = strings.NewReader(fmt.Sprintf(`link add peer type veth peer name guest
link set peer master br0 up
link set guest address %s up
address add %s dev guest
route add default via %s dev guest
`, cfg.MAC, cfg.Address, cfg.Gateway))
	if out, err := ip.CombinedOutput(); err != nil {
		t.Fatalf("peer setup: %v: %s", err, out)
	}
	if err := syscall.Setuid(65534); err != nil {
		t.Fatal(err)
	}
	fd, err := unix.Open("/dev/net/tun", unix.O_RDWR, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer unix.Close(fd)
	req, _ := unix.NewIfreq(cfg.TAP)
	req.SetUint16(unix.IFF_TAP | unix.IFF_NO_PI | unix.IFF_VNET_HDR)
	if err := unix.IoctlIfreq(fd, unix.TUNSETIFF, req); err != nil {
		t.Fatalf("jailer TAP: %v", err)
	}
	probe, err := net.Dial("udp4", cfg.Gateway+":"+os.Getenv("FCNET_PROBE"))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(probe, "loopback probe"); err != nil {
		t.Fatal(err)
	}
	probe.Close()
	if target := os.Getenv("OPENSBX_FCNET_EGRESS"); target != "" {
		d := net.Dialer{Timeout: 5 * time.Second, Resolver: &net.Resolver{
			PreferGo: true,
			Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, cfg.DNS+":53")
			},
		}}
		c, err := d.Dial("tcp4", target)
		if err != nil {
			t.Fatal(err)
		}
		c.Close()
	}
	tcp, err := net.Listen("tcp4", guest+":8080")
	if err != nil {
		t.Fatal(err)
	}
	defer tcp.Close()
	udp, err := net.ListenPacket("udp4", guest+":8080")
	if err != nil {
		t.Fatal(err)
	}
	defer udp.Close()
	fmt.Println("ready")
	c, err := tcp.Accept()
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var buf [3]byte
	if _, err := io.ReadFull(c, buf[:]); err != nil {
		t.Fatal(err)
	}
	if _, err := c.Write(buf[:]); err != nil {
		t.Fatal(err)
	}
	n, addr, err := udp.ReadFrom(buf[:])
	if err != nil {
		t.Fatal(err)
	}
	if _, err := udp.WriteTo(buf[:n], addr); err != nil {
		t.Fatal(err)
	}
}
