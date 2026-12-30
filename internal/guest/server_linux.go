//go:build linux

package guest

import (
	"errors"
	"io"
	"os"
	"sync"
	"time"

	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

type agent struct {
	system                    guestSystem
	mu                        sync.Mutex
	attempted, ready, closing bool
	config                    gp.Config
	user                      credentials
	cgroup                    *os.File
	launch                    chan launch
	init                      *identity
	commands                  map[string]*command
}

// These operations affect the whole VM, not just a single workload.
type guestSystem struct {
	configure func(*agent, gp.Config) error
	stats     func() (gp.Stats, error)
	sync      func()
	reboot    func(int) error
}

func newAgent() *agent {
	return &agent{
		system: guestSystem{
			configure: (*agent).configure, stats: sampleStats,
			sync: unix.Sync, reboot: unix.Reboot,
		},
		commands: make(map[string]*command),
	}
}

type serverOps struct {
	launch, reap func() error
	socket       func(int, int, int) (int, error)
	bind         func(int, unix.Sockaddr) error
	listen       func(int, int) error
	accept       func(int, int) (int, unix.Sockaddr, error)
}

// Run is the sole entry point of the static /init executable.
func Run() error {
	s := serverOps{
		launch: runPayload, reap: reap,
		socket: unix.Socket, bind: unix.Bind, listen: unix.Listen, accept: unix.Accept4,
	}
	return s.run(os.Args, os.Getpid())
}

func (s serverOps) run(args []string, pid int) error {
	if len(args) == 2 {
		switch args[1] {
		case "launch":
			return s.launch()
		case "reap":
			return s.reap()
		}
	}
	if pid != 1 {
		return errors.New("guest agent requires PID 1")
	}
	fd, err := s.socket(unix.AF_VSOCK, unix.SOCK_STREAM|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return err
	}
	defer unix.Close(fd)
	if err := s.bind(fd, &unix.SockaddrVM{CID: unix.VMADDR_CID_ANY, Port: gp.Port}); err != nil {
		return err
	}
	if err := s.listen(fd, 64); err != nil {
		return err
	}
	return s.serve(fd, newAgent(), make(chan struct{}, gp.MaxCommands+64))
}

func (s serverOps) serve(fd int, a *agent, slots chan struct{}) error {
	for {
		n, addr, err := s.accept(fd, unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK)
		if errors.Is(err, unix.EINTR) || errors.Is(err, unix.ECONNABORTED) {
			continue
		}
		if err != nil {
			return err
		}
		peer, ok := addr.(*unix.SockaddrVM)
		if !ok || peer.CID != unix.VMADDR_CID_HOST {
			_ = unix.Close(n)
			continue
		}
		select {
		case slots <- struct{}{}:
			go func(f *os.File) {
				defer func() { <-slots }()
				defer f.Close()
				_ = f.SetDeadline(time.Now().Add(15 * time.Second))
				req, err := gp.Read(f)
				if err == nil {
					err = a.handle(f, req)
				}
				if err != nil {
					_ = gp.Write(f, gp.Failure(err))
				}
			}(os.NewFile(uintptr(n), "vsock"))
		default:
			_ = unix.Close(n)
		}
	}
}

func (a *agent) handle(f *os.File, req gp.Frame) error {
	a.mu.Lock()
	switch {
	case a.closing:
		a.mu.Unlock()
		return errors.New("guest shutting down")
	case req.Kind == "configure" || req.Kind == "configureVolumes":
		defer a.mu.Unlock()
		if a.attempted || req.Config == nil || (req.Kind == "configureVolumes") != (len(req.Config.Mounts) != 0) {
			return sandbox.ErrInvalidInput
		}
		a.attempted = true
		if err := a.system.configure(a, *req.Config); err != nil {
			return err
		}
		a.ready = true
		return gp.Write(f, gp.Frame{Kind: "ok"})
	case req.Kind == "shutdown":
		a.closing = true
		a.mu.Unlock()
		if a.init != nil {
			_ = a.init.signal(int(unix.SIGKILL))
		}
		a.system.sync()
		_ = gp.Write(f, gp.Frame{Kind: "ok"})
		_ = f.Close()
		// Firecracker exits on reboot (reboot=k on x86, PSCI on ARM).
		// Power-off alone leaves the x86 VMM running until forced cleanup.
		return a.system.reboot(unix.LINUX_REBOOT_CMD_RESTART)
	case !a.ready:
		a.mu.Unlock()
		return errors.New("guest not configured")
	}
	a.mu.Unlock()
	switch req.Kind {
	case "prepareStats":
		// Hold one slot per private reserve. Do not dispatch arbitrary
		// operations, or include idle time in a user's session counters.
		if err := gp.Write(f, gp.Frame{Kind: "ready"}); err != nil {
			return err
		}
		if err := f.SetDeadline(time.Now().Add(24 * time.Hour)); err != nil {
			return err
		}
		next, err := gp.Read(f)
		if err != nil {
			return err
		}
		if next.Kind != "stats" || !next.SingleSample {
			return sandbox.ErrInvalidInput
		}
		if err := f.SetDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return err
		}
		return a.handle(f, next)
	case "stats":
		var s gp.Stats
		var err error
		if req.SingleSample {
			s, err = readProc(os.DirFS("/proc"), 0, time.Time{})
		} else {
			s, err = a.system.stats()
		}
		if err != nil {
			return err
		}
		return gp.Write(f, gp.Frame{Kind: "stats", Stats: &s})
	case "read", "write", "delete", "list":
		data, err := a.file(req, 10*time.Second)
		if err != nil {
			return err
		}
		return gp.Write(f, gp.Frame{Kind: "file", Data: data})
	case "exec", "session":
		if err := gp.ValidateProcess(req.Process); err != nil {
			return err
		}
		if req.Kind == "session" {
			return a.session(f, req)
		}
		return a.exec(f, req)
	default:
		return a.query(f, req)
	}
}

func disconnected(f *os.File) <-chan struct{} {
	ch := make(chan struct{})
	go func() {
		defer close(ch)
		var b [1]byte
		_, _ = io.ReadFull(f, b[:])
	}()
	return ch
}
