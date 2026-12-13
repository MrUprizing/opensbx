package doctor

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	moby "github.com/moby/moby/client"
	"opensbx/internal/applecontainer"
	"opensbx/internal/runtimechoice"
)

const probeOutputLimit = 64 << 10

type cappedBuffer struct{ buf bytes.Buffer }

func (b *cappedBuffer) Write(p []byte) (int, error) {
	if remaining := probeOutputLimit - b.buf.Len(); remaining > 0 {
		_, _ = b.buf.Write(p[:min(remaining, len(p))])
	}
	// Discard excess output while allowing the bounded probe to finish.
	return len(p), nil
}

// probeEnvironment passes only basic process-location variables to runtime CLI
// probes. In particular, API_KEY and registry credentials are never inherited.
func probeEnvironment() []string {
	var env []string
	for _, key := range []string{"PATH", "HOME", "TMPDIR", "XDG_CONFIG_HOME", "XDG_DATA_HOME", "XDG_CACHE_HOME"} {
		if value, ok := os.LookupEnv(key); ok {
			env = append(env, key+"="+value)
		}
	}
	return env
}

func runLocal(ctx context.Context, name string, args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.WaitDelay = time.Second
	cmd.Env = probeEnvironment()
	var output cappedBuffer
	cmd.Stdout = &output
	cmd.Stderr = &cappedBuffer{}
	if err := cmd.Run(); err != nil {
		return nil, errors.New("local probe failed")
	}
	return output.buf.Bytes(), nil
}

func appleContainerCheck(ctx context.Context, r *Report) {
	output, err := runLocal(ctx, "container", "system", "status", "--format", "json")
	if err != nil {
		r.Add("runtime", Fail, "Apple container status probe failed", "install the signed container CLI and start the service with `container system start`")
		return
	}
	version, err := applecontainer.ValidateStatus(output)
	if err != nil {
		r.Add("runtime", Fail, err.Error(), "check `container system status --format json`")
		return
	}
	r.Add("runtime", Pass, "Apple container service running; client/server version "+version, "")
}

func firecrackerCheck(ctx context.Context, r *Report, check func(context.Context) (string, error)) {
	if err := runtimechoice.CheckFirecrackerHost(r.Platform); err != nil {
		r.Add("runtime-host", Fail, err.Error(), "use Docker or run on Linux amd64/arm64")
		return
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	version, err := check(ctx)
	if err != nil {
		r.Add("runtime", Fail, "Firecracker is not ready: "+err.Error(), "check the Firecracker installation and KVM access")
		return
	}
	r.Add("runtime", Pass, "Firecracker version "+version, "")
}

func dockerCheck(ctx context.Context, r *Report) {
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	cli, err := moby.New(moby.FromEnv, moby.WithTimeout(2*time.Second))
	if err != nil {
		r.Add("runtime", Fail, "Docker client configuration is invalid", "configure a local Docker endpoint")
		return
	}
	defer cli.Close()
	if err := validateLocalDockerEndpoint(cli.DaemonHost()); err != nil {
		r.Add("runtime", Fail, "Docker endpoint is not local", "use the default local Docker socket or a loopback endpoint")
		return
	}
	if _, err := cli.Ping(ctx, moby.PingOptions{}); err != nil {
		r.Add("runtime", Fail, "local Docker daemon is unavailable", "start the local Docker daemon")
		return
	}
	info, err := cli.Info(ctx, moby.InfoOptions{})
	if err != nil {
		r.Add("runtime", Fail, "local Docker daemon information is unavailable", "check local daemon health")
		return
	}
	r.Add("runtime", Pass, "Docker daemon version "+info.Info.ServerVersion, "")
	_, registered := info.Info.Runtimes["runsc"]
	runscCheck(r, registered, info.Info.DefaultRuntime == "runsc")
}

func runscCheck(r *Report, registered, isDefault bool) {
	switch {
	case !registered && isDefault:
		r.Add("docker-runsc", Fail, "Docker names runsc as default but does not list it as registered", "check the Docker runtime configuration")
	case !registered:
		r.Add("docker-runsc", Skipped, "optional gVisor runtime runsc is not registered", "")
	case isDefault:
		r.Add("docker-runsc", Pass, "runsc is registered and is Docker's default runtime", "")
	default:
		r.Add("docker-runsc", Pass, "runsc is registered but is not Docker's default runtime", "")
	}
}

func validateLocalDockerEndpoint(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return errors.New("invalid endpoint")
	}
	switch u.Scheme {
	case "unix":
		if u.Host == "" && filepath.IsAbs(u.Path) {
			return nil
		}
	case "npipe":
		if u.Host == "" && strings.HasPrefix(strings.ToLower(u.Path), "//./pipe/") {
			return nil
		}
	case "tcp", "http", "https":
		host := u.Hostname()
		ip := net.ParseIP(host)
		if (host == "localhost" || ip != nil && ip.IsLoopback()) && u.Port() != "" && u.Path == "" {
			return nil
		}
	}
	return errors.New("endpoint is not local")
}
