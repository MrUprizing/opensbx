package applecontainer

import (
	"net"
	"reflect"
	"testing"
)

func TestResourceArgumentValidationAndLoopbackPortReservations(t *testing.T) {
	ports, err := normalizePorts([]string{"3000", "3000/tcp", "53/udp"})
	if err != nil || !reflect.DeepEqual(ports, []string{"3000/tcp", "53/udp"}) {
		t.Fatalf("normalized ports = %v, %v", ports, err)
	}
	for _, bad := range [][]string{{"1/tcp"}, {"70000/tcp"}, {"80/sctp"}, {"80/tcp/extra"}, {" 80/tcp"}} {
		if _, err := normalizePorts(bad); err == nil {
			t.Errorf("invalid ports %v accepted", bad)
		}
	}
	args, err := envArgs([]string{"A=one=two", "_B=value"})
	if err != nil || !reflect.DeepEqual(args, []string{"--env", "A=one=two", "--env", "_B=value"}) {
		t.Fatalf("env argv = %v, %v", args, err)
	}
	for _, bad := range []string{"NAME", "=value", "1BAD=x", "A=x\x00y"} {
		if _, err := envArgs([]string{bad}); err == nil {
			t.Errorf("invalid environment %q accepted", bad)
		}
	}
	for _, invalid := range []string{"", "name with space", "A\nB"} {
		if validEnv(invalid, "v") {
			t.Errorf("invalid environment key %q accepted", invalid)
		}
	}
	mapping, release, err := reservePorts([]string{"3000/tcp", "53/udp"})
	if err != nil {
		t.Fatal(err)
	}
	if mapping["3000/tcp"] == "" || mapping["53/udp"] == "" || mapping["3000/tcp"] == mapping["53/udp"] {
		t.Fatalf("invalid loopback reservations: %v", mapping)
	}
	release()
}

func TestPortBoundsAndDuplicateLimitsFailClosed(t *testing.T) {
	if _, err := normalizePorts(make([]string, 129)); err == nil {
		t.Fatal("more than 128 published ports accepted")
	}
	for _, port := range []struct {
		host, container int
		proto           string
		count           int
	}{
		{1, 8080, "tcp", 1}, {65536, 8080, "tcp", 1}, {1234, 1, "tcp", 1}, {1234, 8080, "sctp", 1}, {1234, 8080, "tcp", 2},
	} {
		info := containerInfo{}
		info.Configuration.PublishedPorts = []struct {
			HostPort      int
			ContainerPort int
			Proto         string
			Count         int
		}{{HostPort: port.host, ContainerPort: port.container, Proto: port.proto, Count: port.count}}
		if _, err := networkPorts(info); err == nil {
			t.Errorf("invalid native port configuration accepted: %+v", port)
		}
	}
}

func TestReservePortsAllocatesAndReleasesLoopbackTCPAndUDPLeases(t *testing.T) {
	ports, release, err := reservePorts([]string{"3000/tcp", "53/udp"})
	if err != nil {
		t.Fatal(err)
	}
	for _, guest := range []string{"3000/tcp", "53/udp"} {
		port := ports[guest]
		if port == "" {
			t.Fatalf("no host lease for %s: %v", guest, ports)
		}
		if _, err := net.LookupPort("tcp", port); err != nil {
			t.Errorf("non-numeric host lease for %s: %q", guest, port)
		}
	}
	release()
}
