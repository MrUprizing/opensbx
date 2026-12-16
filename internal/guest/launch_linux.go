//go:build linux

package guest

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

type launch struct {
	cmd   *exec.Cmd
	reply chan error
}

type namespaceOps struct {
	pipe  func() (*os.File, *os.File, error)
	start func(*exec.Cmd) error
	setns func(int, int) error
}

func linuxNamespace() namespaceOps {
	return namespaceOps{pipe: os.Pipe, start: (*exec.Cmd).Start, setns: unix.Setns}
}

// setns(CLONE_NEWPID) affects only future children of this thread. The
// agent stays outside the workload PID namespace, including for /proc, signal
// delivery and ptrace. All commands share the same namespace and orphan reaper.
func (n namespaceOps) startNamespace(a *agent) error {
	ready := make(chan error, 1)
	a.launch = make(chan launch)
	go func() {
		runtime.LockOSThread()
		// Never return a thread with a changed child namespace to the pool.
		r, w, err := n.pipe()
		if err != nil {
			ready <- err
			return
		}
		init := exec.Command("/proc/self/exe", "reap")
		init.SysProcAttr = &syscall.SysProcAttr{Cloneflags: unix.CLONE_NEWPID}
		init.ExtraFiles = []*os.File{w}
		init.Env = []string{"GOMAXPROCS=1"}
		err = n.start(init)
		_ = w.Close()
		if err == nil {
			a.init = &identity{pid: init.Process.Pid, fd: -1}
			a.init.fd, err = unix.PidfdOpen(a.init.pid, 0)
			if err == nil {
				a.init.start, err = processStart(a.init.pid)
			}
		}
		if err == nil {
			_ = r.SetReadDeadline(time.Now().Add(3 * time.Second))
			var ack [1]byte
			_, err = io.ReadFull(r, ack[:])
		}
		_ = r.Close()
		if err == nil {
			var ns *os.File
			ns, err = os.Open(fmt.Sprintf("/proc/%d/ns/pid", a.init.pid))
			if err == nil {
				err = n.setns(int(ns.Fd()), unix.CLONE_NEWPID)
				_ = ns.Close()
			}
		}
		if err != nil {
			// Keep the PID pinned until the namespace handshake completes.
			if init.Process != nil {
				_ = init.Process.Kill()
				_ = init.Wait()
				a.init.close()
				a.init = nil
			}
			ready <- err
			return
		}
		go init.Wait()
		ready <- nil
		for item := range a.launch {
			item.reply <- item.cmd.Start()
		}
	}()
	return <-ready
}

// The reaper and launcher run in separate processes. Both must enter the
// guest root and disable dumps before handing control to the workload.
type childOps struct {
	chroot func(string) error
	chdir  func(string) error
	prctl  func(int, uintptr, uintptr, uintptr, uintptr) error

	mount func(string, string, string, uintptr, string) error
	write func(int, []byte) (int, error)
	close func(int) error
	wait4 func(int, *unix.WaitStatus, int, *unix.Rusage) (int, error)
	sleep func(time.Duration)

	newFile       func(uintptr, string) *os.File
	restrict      func(credentials, sandbox.SecurityPolicy) error
	verifyFilter  func() error
	fileOperation func(gp.Frame) error
	setenv        func(string, string) error
	lookPath      func(string) (string, error)
	exec          func(string, []string, []string) error
}

func linuxChild() childOps {
	security := linuxSecurity()
	return childOps{
		chroot: unix.Chroot, chdir: os.Chdir, prctl: unix.Prctl,
		mount: linuxBoot().mount, write: unix.Write, close: unix.Close,
		wait4: unix.Wait4, sleep: time.Sleep, newFile: os.NewFile,
		restrict: security.restrict, verifyFilter: security.verifyWorkloadFilter,
		fileOperation: fileOperation, setenv: os.Setenv, lookPath: exec.LookPath, exec: unix.Exec,
	}
}

func reap() error {
	c := linuxChild()
	if err := c.prepareReaper(os.Getpid()); err != nil {
		return err
	}
	for {
		c.reapOne()
	}
}

func (c childOps) prepareReaper(pid int) error {
	if pid != 1 {
		return errors.New("not a namespace init")
	}
	if err := c.mount("proc", rootfs+"/proc", "proc", pseudo|unix.MS_RDONLY, "hidepid=2"); err != nil {
		return err
	}
	if err := c.enterRoot(); err != nil {
		return err
	}
	if err := c.prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return err
	}
	if _, err := c.write(3, []byte{1}); err != nil {
		return err
	}
	_ = c.close(3)
	return nil
}

func (c childOps) reapOne() {
	if _, err := c.wait4(-1, nil, 0, nil); err != nil && !errors.Is(err, unix.EINTR) {
		c.sleep(100 * time.Millisecond)
	}
}

type payload struct {
	Config  gp.Config
	User    credentials
	Request gp.Frame
}

func helperCommand() *exec.Cmd {
	cmd := exec.Command("/proc/self/exe", "launch")
	// No OCI variables reach the trusted Go runtime or affect its startup.
	cmd.Env = []string{"GOMAXPROCS=1"}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.WaitDelay = time.Second
	return cmd
}

func processStart(pid int) (uint64, error) {
	data, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	return parseStart(string(data))
}

type identity struct {
	mu      sync.Mutex
	pid, fd int
	start   uint64
}

func (i *identity) close() {
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fd >= 0 {
		_ = unix.Close(i.fd)
		i.fd = -1
	}
}

func (i *identity) signal(sig int) error {
	if sig < 1 || sig > 64 {
		return sandbox.ErrInvalidInput
	}
	i.mu.Lock()
	defer i.mu.Unlock()
	if i.fd < 0 || i.pid <= 1 {
		return sandbox.ErrCommandFinished
	}
	start, err := processStart(i.pid)
	if errors.Is(err, os.ErrNotExist) {
		return sandbox.ErrCommandFinished
	}
	if err != nil {
		return err
	}
	if start != i.start {
		return errors.New("guest command identity changed")
	}
	// pidfd closes the check-to-signal race even across PID reuse.
	err = unix.PidfdSendSignal(i.fd, unix.Signal(sig), nil, 0)
	if errors.Is(err, unix.ESRCH) {
		return sandbox.ErrCommandFinished
	}
	return err
}

func (a *agent) start(cmd *exec.Cmd, req gp.Frame) (*identity, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	defer r.Close()
	defer w.Close()
	cmd.ExtraFiles = []*os.File{r}
	if a.cgroup != nil {
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = int(a.cgroup.Fd())
	}
	reply := make(chan error, 1)
	a.launch <- launch{cmd, reply}
	if err := <-reply; err != nil {
		return nil, err
	}
	_ = r.Close()
	// The trusted child blocks on fd 3. Capture both kernel identities
	// before releasing any untrusted code; it is not reaped until Wait.
	id := &identity{pid: cmd.Process.Pid, fd: -1}
	id.fd, err = unix.PidfdOpen(id.pid, 0)
	if err == nil {
		id.start, err = processStart(id.pid)
	}
	if err == nil {
		req.Data = nil
		_ = w.SetWriteDeadline(time.Now().Add(5 * time.Second))
		err = json.NewEncoder(w).Encode(payload{a.config, a.user, req})
	}
	if err != nil {
		id.close()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, err
	}
	return id, nil
}

func (c childOps) enterRoot() error {
	if err := c.chroot(rootfs); err != nil {
		return err
	}
	return c.chdir("/")
}

func runPayload() error {
	runtime.LockOSThread()
	return linuxChild().runPayload()
}

func (c childOps) runPayload() error {
	if err := c.prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
		return err
	}
	f := c.newFile(3, "launch")
	var p payload
	err := json.NewDecoder(io.LimitReader(f, 2<<20)).Decode(&p)
	_ = f.Close()
	if err != nil {
		return err
	}
	if err := c.enterRoot(); err != nil {
		return err
	}
	if err := c.restrict(p.User, p.Config.Security); err != nil {
		return err
	}
	if p.Request.Kind == "probe" {
		return c.verifyFilter()
	}
	if p.Config.WorkingDir != "" {
		if err := c.chdir(p.Config.WorkingDir); err != nil {
			return err
		}
	}
	if p.Request.Process == nil {
		return c.fileOperation(p.Request)
	}
	req := p.Request.Process
	if req.Cwd != "" {
		if err := c.chdir(req.Cwd); err != nil {
			return err
		}
	}
	env, search := environment(p.Config.Env, req.Env, p.User.Home, p.Request.Window.Width != 0)
	file := req.Command
	if !strings.Contains(file, "/") {
		// Resolve PATH only after chroot and credential changes.
		if err := c.setenv("PATH", search); err != nil {
			return err
		}
		file, err = c.lookPath(file)
		if err != nil && !errors.Is(err, exec.ErrDot) {
			return err
		}
	}
	return c.exec(file, append([]string{req.Command}, req.Args...), env)
}
