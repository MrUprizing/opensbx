//go:build linux

package guest

import (
	"bytes"
	"encoding/json"
	"flag"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	gp "opensbx/internal/guestprotocol"
	"opensbx/internal/sandbox"
)

func TestProcessStartReadsCurrentProcessIdentity(t *testing.T) {
	start, err := processStart(os.Getpid())
	require.NoError(t, err)
	require.Positive(t, start)

	_, err = processStart(-1)
	require.Error(t, err)
}

func guestSubprocess(t *testing.T, name string) *exec.Cmd {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), "/proc/self/exe", "-test.run=^"+t.Name()+"$")
	cmd.Args[0] = name
	if dir := flag.Lookup("test.gocoverdir"); dir != nil && dir.Value.String() != "" {
		cmd.Args = append(cmd.Args, "-test.gocoverdir="+dir.Value.String())
	}
	return cmd
}

func TestLaunchStopsOnMissingPayload(t *testing.T) {
	// Use a separate process: the launcher locks its thread, disables dumps,
	// and takes ownership of descriptor 3.
	if os.Args[0] == "guest-launch" {
		require.ErrorIs(t, runPayload(), io.EOF)
		return
	}
	f, err := os.Open(os.DevNull)
	require.NoError(t, err)
	defer f.Close()
	cmd := guestSubprocess(t, "guest-launch")
	cmd.ExtraFiles = []*os.File{f}
	out, err := cmd.CombinedOutput()
	require.NoError(t, err, "%s", out)
}

func TestDescriptorExhaustionPreventsWorkloadLaunch(t *testing.T) {
	// Limit only this subprocess and restore the soft limit before reporting.
	if os.Args[0] != "guest-no-fds" {
		cmd := guestSubprocess(t, "guest-no-fds")
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, "%s", out)
		return
	}
	a := newAgent()
	var limit unix.Rlimit
	require.NoError(t, unix.Getrlimit(unix.RLIMIT_NOFILE, &limit))
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &unix.Rlimit{Max: limit.Max}))
	_, launchErr := a.start(helperCommand(), gp.Frame{Kind: "probe"})
	req := processFrame("session")
	pipeErr := a.session(nil, req)
	req.Window = sandbox.Window{Width: 80, Height: 24}
	ptyErr := a.session(nil, req)
	require.NoError(t, unix.Setrlimit(unix.RLIMIT_NOFILE, &limit))
	for _, err := range []error{launchErr, pipeErr, ptyErr} {
		require.ErrorIs(t, err, unix.EMFILE)
	}
	require.Empty(t, a.commands)
}

func TestIdentitySignalValidatesAndSignalsOwnedProcess(t *testing.T) {
	cmd := exec.Command("sleep", "10")
	require.NoError(t, cmd.Start())
	id, err := func() (*identity, error) {
		fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
		if err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, err
		}
		start, err := processStart(cmd.Process.Pid)
		if err != nil {
			_ = unix.Close(fd)
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, err
		}
		return &identity{pid: cmd.Process.Pid, fd: fd, start: start}, nil
	}()
	require.NoError(t, err)
	defer id.close()

	for _, sig := range []int{0, 65} {
		require.ErrorIs(t, id.signal(sig), sandbox.ErrInvalidInput)
	}
	require.NoError(t, id.signal(15))
	require.Error(t, cmd.Wait())
	require.ErrorIs(t, id.signal(15), sandbox.ErrCommandFinished)
}

func TestIdentitySignalRejectsClosedAndInvalidIdentities(t *testing.T) {
	id := &identity{pid: 2, fd: -1}
	require.ErrorIs(t, id.signal(15), sandbox.ErrCommandFinished)
	require.ErrorIs(t, id.signal(0), sandbox.ErrInvalidInput)
	id.close()
	require.Equal(t, -1, id.fd)
}

func TestAgentStartSendsSanitizedPayloadAndReturnsIdentity(t *testing.T) {
	a := &agent{
		config: gp.Config{User: "image-user"},
		user:   credentials{UID: 1000, GID: 1000, Home: "/home/user"},
		launch: make(chan launch),
	}
	go func() {
		item := <-a.launch
		item.reply <- item.cmd.Start()
	}()
	cmd := exec.Command("sh", "-c", `cat <&3`)
	var output bytes.Buffer
	cmd.Stdout = &output
	id, err := a.start(cmd, gp.Frame{Kind: "run", Data: []byte("untrusted")})
	require.NoError(t, err)
	require.NotNil(t, id)
	defer id.close()

	err = cmd.Wait()
	require.NoError(t, err)
	var got payload
	require.NoError(t, json.Unmarshal(output.Bytes(), &got))
	require.Equal(t, a.config, got.Config)
	require.Equal(t, a.user, got.User)
	require.Equal(t, "run", got.Request.Kind)
	require.Nil(t, got.Request.Data)
}

func TestHelperCommandUsesRestrictedEnvironmentAndSession(t *testing.T) {
	cmd := helperCommand()
	require.Equal(t, "/proc/self/exe", cmd.Path)
	require.Equal(t, []string{"GOMAXPROCS=1"}, cmd.Env)
	require.Equal(t, true, cmd.SysProcAttr.Setsid)
	require.Equal(t, time.Second, cmd.WaitDelay)
}

func TestNamespaceHandshakeAndLaunch(t *testing.T) {
	for _, tc := range []struct {
		name string
		want error
	}{
		{"pipe", unix.EMFILE}, {"start", unix.EAGAIN}, {"no ack", io.EOF},
		{"setns", unix.EPERM}, {"ready", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := &agent{}
			n := linuxNamespace()
			var args, env []string
			var flags uintptr
			var init *exec.Cmd
			var writer *os.File
			var nsType int
			var nsStat unix.Stat_t
			if tc.name == "pipe" {
				n.pipe = func() (*os.File, *os.File, error) { return nil, nil, unix.EMFILE }
			}
			n.start = func(cmd *exec.Cmd) error {
				init = cmd
				args, env, flags = cmd.Args, cmd.Env, cmd.SysProcAttr.Cloneflags
				writer = cmd.ExtraFiles[0]
				if tc.name == "start" {
					return unix.EAGAIN
				}
				// A normal child supplies the one-byte acknowledgement on fd 3.
				cmd.SysProcAttr = nil
				cmd.Path = "/bin/sh"
				cmd.Args = []string{"sh", "-c", `printf '\001' >&3; exec /bin/sleep 30`}
				if tc.name == "no ack" {
					cmd.Args = []string{"sh", "-c", "exit 1"}
				}
				return cmd.Start()
			}
			n.setns = func(fd, kind int) error {
				nsType = kind
				if err := unix.Fstat(fd, &nsStat); err != nil {
					return err
				}
				return tc.want
			}
			err := n.startNamespace(a)
			defer close(a.launch)
			if a.init != nil {
				defer a.init.close()
				defer init.Process.Kill()
			}
			require.ErrorIs(t, err, tc.want)
			if init != nil {
				require.Equal(t, []string{"/proc/self/exe", "reap"}, args)
				require.Equal(t, []string{"GOMAXPROCS=1"}, env)
				require.Equal(t, uintptr(unix.CLONE_NEWPID), flags)
				_, err := writer.Stat()
				require.ErrorIs(t, err, os.ErrClosed)
			}
			if tc.name == "setns" || tc.name == "ready" {
				require.Equal(t, unix.CLONE_NEWPID, nsType)
				require.NotZero(t, nsStat.Ino)
			} else {
				require.Zero(t, nsType)
			}
			if tc.want != nil {
				require.Nil(t, a.init)
				if init != nil && init.Process != nil {
					require.NotNil(t, init.ProcessState, "failed reaper must be waited for")
				}
				return
			}
			require.Equal(t, init.Process.Pid, a.init.pid)
			require.Positive(t, a.init.start)
			require.GreaterOrEqual(t, a.init.fd, 0)
			cmd := exec.Command("/bin/sh", "-c", "cat <&3")
			var out bytes.Buffer
			cmd.Stdout = &out
			id, err := a.start(cmd, gp.Frame{Kind: "probe"})
			require.NoError(t, err)
			defer id.close()
			require.NoError(t, cmd.Wait())
			require.Contains(t, out.String(), `"Kind":"probe"`)
		})
	}
}

func TestStartPassesCgroupAndClosesPipeOnRejection(t *testing.T) {
	group, err := os.Open(t.TempDir())
	require.NoError(t, err)
	defer group.Close()
	a := &agent{cgroup: group, launch: make(chan launch)}
	go func() {
		item := <-a.launch
		item.reply <- unix.EPERM
	}()
	cmd := helperCommand()
	id, err := a.start(cmd, gp.Frame{Kind: "probe"})
	require.ErrorIs(t, err, unix.EPERM)
	require.Nil(t, id)
	require.True(t, cmd.SysProcAttr.UseCgroupFD)
	require.Equal(t, int(group.Fd()), cmd.SysProcAttr.CgroupFD)
	_, err = cmd.ExtraFiles[0].Stat()
	require.ErrorIs(t, err, os.ErrClosed)
}

func TestStartKillsAndReapsOnPayloadFailure(t *testing.T) {
	a := &agent{launch: make(chan launch)}
	go func() {
		item := <-a.launch
		// No child inherits the reader. The first payload write must fail.
		item.cmd.ExtraFiles = nil
		item.reply <- item.cmd.Start()
	}()
	cmd := exec.Command("/bin/sleep", "30")
	id, err := a.start(cmd, gp.Frame{Kind: "probe"})
	require.ErrorIs(t, err, unix.EPIPE)
	require.Nil(t, id)
	require.NotNil(t, cmd.ProcessState)
	require.Equal(t, -1, cmd.ProcessState.ExitCode())
}

func TestIdentityRejectsReusedPID(t *testing.T) {
	cmd := exec.Command("/bin/sleep", "30")
	require.NoError(t, cmd.Start())
	defer cmd.Wait()
	defer cmd.Process.Kill()
	fd, err := unix.PidfdOpen(cmd.Process.Pid, 0)
	require.NoError(t, err)
	id := &identity{pid: cmd.Process.Pid, fd: fd}
	defer id.close()
	start, err := processStart(id.pid)
	require.NoError(t, err)
	id.start = start + 1
	require.ErrorContains(t, id.signal(int(unix.SIGTERM)), "identity changed")
}

func TestReaperAcknowledgesOnlyAfterIsolation(t *testing.T) {
	if os.Getpid() != 1 {
		require.EqualError(t, reap(), "not a namespace init")
	}
	order := []string{"proc", "chroot", "chdir", "nondumpable", "ack", "close"}
	for i, fail := range []string{"proc", "chroot", "chdir", "nondumpable", "ack", "success"} {
		t.Run(fail, func(t *testing.T) {
			var steps []string
			step := func(name string) error {
				steps = append(steps, name)
				if name == fail {
					return unix.EPERM
				}
				return nil
			}
			c := childOps{
				mount: func(src, target, kind string, flags uintptr, data string) error {
					require.Equal(t, bootMount{"proc", "/rootfs/proc", "proc", pseudo | unix.MS_RDONLY, "hidepid=2"}, bootMount{src, target, kind, flags, data})
					return step("proc")
				},
				chroot: func(path string) error {
					require.Equal(t, rootfs, path)
					return step("chroot")
				},
				chdir: func(path string) error {
					require.Equal(t, "/", path)
					return step("chdir")
				},
				prctl: func(op int, a, b, d, e uintptr) error {
					require.Equal(t, unix.PR_SET_DUMPABLE, op)
					require.Zero(t, a|b|d|e)
					return step("nondumpable")
				},
				write: func(fd int, data []byte) (int, error) {
					require.Equal(t, 3, fd)
					require.Equal(t, []byte{1}, data)
					return 1, step("ack")
				},
				close: func(fd int) error {
					require.Equal(t, 3, fd)
					return step("close")
				},
			}
			err := c.prepareReaper(1)
			if fail == "success" {
				require.NoError(t, err)
			} else {
				require.ErrorIs(t, err, unix.EPERM)
			}
			require.Equal(t, order[:i+1], steps)
		})
	}
}

func TestReaperBacksOffOnlyOnPersistentWaitErrors(t *testing.T) {
	for _, waitErr := range []error{nil, unix.EINTR, unix.ECHILD} {
		var delay time.Duration
		c := childOps{
			wait4: func(pid int, status *unix.WaitStatus, options int, usage *unix.Rusage) (int, error) {
				require.Equal(t, -1, pid)
				require.Zero(t, options)
				return 0, waitErr
			},
			sleep: func(d time.Duration) { delay += d },
		}
		c.reapOne()
		if waitErr == unix.ECHILD {
			require.Equal(t, 100*time.Millisecond, delay)
		} else {
			require.Zero(t, delay)
		}
	}
}

func TestPayloadIsolationBeforeDispatch(t *testing.T) {
	base := []string{"nondumpable", "decode", "root", "cd /", "restrict"}
	process := append(base, "cd /image", "cd work")
	search := append(process[:len(process):len(process)], "PATH", "lookup")
	for _, tc := range []struct {
		name, fail string
		want       []string
	}{
		{"probe", "", append(base, "verify")},
		{"probe error", "verify", append(base, "verify")},
		{"read", "", append(base, "cd /image", "file")},
		{"absolute", "", append(process, "exec")},
		{"search", "", append(search, "exec")},
		{"relative PATH", "", append(search, "exec")},
		{"prctl", "nondumpable", base[:1]},
		{"malformed", "", base[:2]},
		{"oversized", "", base[:2]},
		{"chroot", "root", base[:3]},
		{"credentials", "restrict", base},
		{"image directory", "cd /image", process[:6]},
		{"request directory", "cd work", process},
		{"environment", "PATH", search[:8]},
		{"not found", "lookup", search},
		{"exec error", "exec", append(search, "exec")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := payload{
				User:   credentials{UID: 101, GID: 102, Home: "/home/guest"},
				Config: gp.Config{WorkingDir: "/image", Env: []string{"PATH=/bin", "FROM=image"}, Security: sandbox.SecurityPolicy{DropAllCapabilities: true}},
				Request: gp.Frame{Kind: "session", Window: sandbox.Window{Width: 80}, Process: &sandbox.ProcessRequest{
					Cwd: "work", Command: "tool", Args: []string{"--", "a b"}, Env: map[string]string{"PATH": "/custom"},
				}},
			}
			path := "/custom/tool"
			switch tc.name {
			case "probe", "probe error":
				p.Request = gp.Frame{Kind: "probe"}
			case "read":
				p.Request = gp.Frame{Kind: "read", Path: "data"}
			case "absolute":
				p.Request.Process.Command = path
			case "relative PATH":
				p.Request.Process.Env["PATH"] = "."
				path = "tool"
			}
			f, err := os.CreateTemp(t.TempDir(), "payload")
			require.NoError(t, err)
			defer f.Close()
			switch tc.name {
			case "malformed":
				_, err = f.WriteString("{")
			case "oversized":
				_, err = f.WriteString(strings.Repeat(" ", 2<<20) + "{}")
			default:
				err = json.NewEncoder(f).Encode(p)
			}
			require.NoError(t, err)
			_, err = f.Seek(0, io.SeekStart)
			require.NoError(t, err)
			var steps []string
			step := func(name string) error {
				steps = append(steps, name)
				if name == tc.fail {
					return unix.EACCES
				}
				return nil
			}
			c := childOps{
				prctl: func(op int, a, _, _, _ uintptr) error {
					require.Equal(t, unix.PR_SET_DUMPABLE, op)
					require.Zero(t, a)
					return step("nondumpable")
				},
				newFile: func(fd uintptr, name string) *os.File {
					require.Equal(t, uintptr(3), fd)
					require.Equal(t, "launch", name)
					steps = append(steps, "decode")
					return f
				},
				chroot: func(dir string) error {
					require.Equal(t, rootfs, dir)
					_, err := f.Stat()
					require.ErrorIs(t, err, os.ErrClosed)
					return step("root")
				},
				chdir: func(dir string) error { return step("cd " + dir) },
				restrict: func(user credentials, policy sandbox.SecurityPolicy) error {
					require.Equal(t, p.User, user)
					require.Equal(t, p.Config.Security, policy)
					return step("restrict")
				},
				verifyFilter: func() error { return step("verify") },
				fileOperation: func(req gp.Frame) error {
					require.Equal(t, p.Request, req)
					return step("file")
				},
				setenv: func(name, value string) error {
					require.Equal(t, "PATH", name)
					require.Equal(t, p.Request.Process.Env["PATH"], value)
					return step("PATH")
				},
				lookPath: func(file string) (string, error) {
					require.Equal(t, "tool", file)
					err := step("lookup")
					if tc.name == "relative PATH" {
						err = &exec.Error{Name: file, Err: exec.ErrDot}
					}
					return path, err
				},
				exec: func(file string, args, env []string) error {
					require.Equal(t, path, file)
					require.Equal(t, []string{p.Request.Process.Command, "--", "a b"}, args)
					require.ElementsMatch(t, []string{"PATH=" + p.Request.Process.Env["PATH"], "FROM=image", "HOME=/home/guest", "TERM=xterm"}, env)
					return step("exec")
				},
			}
			err = c.runPayload()
			switch {
			case tc.fail != "":
				require.ErrorIs(t, err, unix.EACCES)
			case tc.name == "malformed" || tc.name == "oversized":
				require.Error(t, err)
				_, err := f.Stat()
				require.ErrorIs(t, err, os.ErrClosed)
			default:
				require.NoError(t, err)
			}
			require.Equal(t, tc.want, steps)
		})
	}
}
