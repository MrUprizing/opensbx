//go:build linux

package fcnet

import (
	"context"
	"errors"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"opensbx/internal/sandbox"
)

const testID = "0123456789abcdef0123456789abcdef"

func TestRejectInvalidRequestsBeforeProvisioning(t *testing.T) {
	ctx := t.Context()
	for _, id := range []string{"", "../" + testID[3:], testID[:31], testID + "0", strings.ToUpper(testID), testID + "\n"} {
		if _, err := Create(ctx, id, 10, nil); err == nil {
			t.Errorf("accepted ID %q", id)
		}
		if err := Remove(ctx, id); err == nil {
			t.Errorf("accepted removal ID %q", id)
		}
	}
	for _, uid := range []int{0, -1} {
		if _, err := Create(ctx, testID, uid, nil); err == nil {
			t.Errorf("accepted UID %d", uid)
		}
	}
	for _, ports := range [][]string{{"0"}, {"65536/tcp"}, {"8/bad"}, {"53/udp", "1;cmd"}, make([]string, 129)} {
		if _, err := Create(ctx, testID, 10, ports); err == nil {
			t.Errorf("accepted ports %q", ports)
		}
	}
	canceled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := Create(canceled, testID, 10, nil); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	if err := Remove(canceled, testID); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
}

func TestConfigAndPublishedPorts(t *testing.T) {
	cfg := config(testID, "/test/ns")
	prefix := netip.MustParsePrefix(cfg.Address)
	mac, err := net.ParseMAC(cfg.MAC)
	if err != nil || mac[0]&3 != 2 || !prefix.Contains(netip.MustParseAddr(cfg.Gateway)) ||
		!prefix.Contains(netip.MustParseAddr(cfg.DNS)) || prefix.Addr().String() != guest {
		t.Fatalf("invalid guest settings: %+v", cfg)
	}
	ports, err := sandbox.ParsePorts([]string{"8080", "08080/tcp", "8080/udp"})
	if err != nil {
		t.Fatal(err)
	}
	calls := 0
	err = publish(t.Context(), cfg, ports, func(_ context.Context, p sandbox.Port) (int, error) {
		calls++
		if calls == 1 {
			return 0, errBind
		}
		return 40000 + calls, nil
	})
	if err != nil || !maps.Equal(cfg.Ports, map[string]string{"8080/tcp": "40002", "8080/udp": "40003"}) {
		t.Fatalf("ports: %v, err %v", cfg.Ports, err)
	}
	for _, failure := range []error{errBind, io.ErrUnexpectedEOF} {
		calls = 0
		cfg = config(testID, "/test/ns")
		err = publish(t.Context(), cfg, ports, func(context.Context, sandbox.Port) (int, error) {
			calls++
			return 0, failure
		})
		if !errors.Is(err, failure) || len(cfg.Ports) != 0 || calls > 8 || failure != errBind && calls != 1 {
			t.Fatalf("failure %v, attempts %d, result %+v, %v", failure, calls, cfg, err)
		}
	}
}

func TestSlirpProtocol(t *testing.T) {
	// Keep the path short enough for Darwin's sockaddr_un.
	t.Chdir(t.TempDir())
	l, err := net.Listen("unix", "api")
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	request := make(chan string, 1)
	go func() {
		c, err := l.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		b, _ := io.ReadAll(c)
		request <- string(b)
		_, _ = io.WriteString(c, `{"return":{"id":0}}`)
	}()
	p, _ := sandbox.ParsePort("53/udp")
	socket := apiSocket{path: "api"}
	if err := socket.forward(ctx, p, 45678); err != nil {
		t.Fatal(err)
	}
	if got := <-request; got != `{"execute":"add_hostfwd","arguments":{"proto":"udp","host_addr":"127.0.0.1","host_port":45678,"guest_addr":"10.0.2.100","guest_port":53}}` {
		t.Fatal(got)
	}
	l.Close()
	if err := socket.forward(ctx, p, 45678); !errors.Is(err, os.ErrNotExist) {
		t.Fatal(err)
	}
	for _, body := range []string{`{"return":{}}`, `{"return":{"id":-1}}`, `{}`, `{"error":{"desc":"bad request"}}`, `{"return":`} {
		if err := readReply(strings.NewReader(body)); err == nil || errors.Is(err, errBind) {
			t.Errorf("unexpected reply for %s: %v", body, err)
		}
	}
	if err := readReply(strings.NewReader(`{"error":{"desc":"bad request: add_hostfwd: slirp_add_hostfwd failed"}}`)); !errors.Is(err, errBind) {
		t.Fatal(err)
	}
}

func TestCandidateReturnsAvailableLoopbackPorts(t *testing.T) {
	for _, proto := range []string{"tcp", "udp"} {
		var socket apiSocket
		port, err := socket.candidate(t.Context(), proto)
		if err != nil || port < 1 || port > 65535 {
			t.Fatalf("candidate(%q) = %d, %v", proto, port, err)
		}
		socket.listen.Control = func(network, address string, _ syscall.RawConn) error {
			if network != proto+"4" || address != "127.0.0.1:0" {
				t.Errorf("unexpected allocation: %s %s", network, address)
			}
			return syscall.EACCES
		}
		p, _ := sandbox.ParsePort("8080/" + proto)
		if port, err := socket.bind(t.Context(), p); port != 0 || !errors.Is(err, syscall.EACCES) {
			t.Fatalf("allocation failure: %d, %v", port, err)
		}
	}
}

func TestSlirpBindAndForwardFailures(t *testing.T) {
	p, err := sandbox.ParsePort("8080/tcp")
	if err != nil {
		t.Fatal(err)
	}
	socket := apiSocket{path: t.TempDir() + "/missing"}
	if _, err := socket.bind(t.Context(), p); err == nil {
		t.Fatal("bind succeeded without an API socket")
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := socket.forward(ctx, p, 40000); !errors.Is(err, context.Canceled) {
		t.Fatalf("forward with canceled context: %v", err)
	}
}
