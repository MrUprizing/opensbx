//go:build firecrackerintegration && linux

package firecracker

import (
	"bytes"
	"context"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/firecracker/host"
	"opensbx/internal/firecracker/rootfs"
	"opensbx/internal/images"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
	"opensbx/internal/service"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
)

// A real KVM boot is mandatory when this tag is selected, including in CI.
func TestFirecrackerIntegration(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Minute)
	defer cancel()
	dir := t.TempDir()
	db, err := database.Open(filepath.Join(dir, "sandbox.db"))
	require.NoError(t, err)
	sql, err := db.DB()
	require.NoError(t, err)
	defer sql.Close()
	repo := database.NewRepository(db)
	client, err := New(ctx, repo, dir)
	require.NoError(t, err)
	defer client.Shutdown(context.Background())
	catalog, err := images.Open(dir)
	require.NoError(t, err)
	a := runtimeio.New(client, client, repo)
	app, err := service.New(ctx, a, a, catalog, repo)
	require.NoError(t, err)
	require.NoError(t, client.Recover(ctx))
	require.NoError(t, app.RecoverVolumes(ctx, client))
	require.NoError(t, app.RequireProfile(ctx, "compatible"))
	image := "alpine:3.22"
	require.NoError(t, app.PullImage(ctx, image))
	opts := sandbox.CreateOptions{Image: image, Env: []string{"DEMO=a b"}, Security: sandbox.SecurityOptions{Network: "none"}}
	start := time.Now()
	created, err := app.Create(ctx, opts)
	require.NoError(t, err)
	t.Log("first boot", time.Since(start))
	row, err := repo.FindByID(string(created.ID))
	require.NoError(t, err)
	require.NotNil(t, row)
	defer func() {
		if t.Failed() {
			_ = app.Remove(context.Background(), created.ID)
		}
	}()
	require.FileExists(t, client.disk(row.NativeID))
	checkDiskAccess(t, client, row.NativeID, false)
	require.NoError(t, app.WriteFile(ctx, created.ID, "/isolated", "retained"))
	require.NoError(t, app.Pause(ctx, created.ID))
	require.NoError(t, app.Resume(ctx, created.ID))
	start = time.Now()
	_, err = app.Restart(ctx, created.ID)
	require.NoError(t, err)
	t.Log("restart", time.Since(start))
	checkDiskAccess(t, client, row.NativeID, false)
	data, err := app.ReadFile(ctx, created.ID, "/isolated")
	require.NoError(t, err)
	require.Equal(t, "retained", data)
	run := func(cmd string) string {
		start := time.Now()
		var out, stderr bytes.Buffer
		code, err := app.Run(ctx, opts, sandbox.ProcessRequest{Command: "/bin/sh", Args: []string{"-ec", cmd}}, sandbox.Session{Input: io.NopCloser(strings.NewReader("")), Out: &out, Err: &stderr})
		require.NoError(t, err)
		require.Zero(t, code, stderr.String())
		t.Log("cached boot, command and teardown", time.Since(start), out.String())
		return out.String()
	}
	require.Equal(t, "a b", run(`test ! -e /isolated; test ! -e /sys/class/net/eth0; grep -Eq '^Seccomp:[[:space:]]+2$' /proc/self/status; printf %s "$DEMO"`))
	opts.Security = sandbox.SecurityOptions{Profile: "restricted"}
	restricted, err := app.Create(ctx, opts)
	require.NoError(t, err)
	defer func() {
		if t.Failed() {
			_ = app.Remove(context.Background(), restricted.ID)
		}
	}()
	ro, err := repo.FindByID(string(restricted.ID))
	require.NoError(t, err)
	require.NotNil(t, ro)
	checkDiskAccess(t, client, ro.NativeID, true)
	_, err = app.Restart(ctx, restricted.ID)
	require.NoError(t, err)
	checkDiskAccess(t, client, ro.NativeID, true)
	require.NoError(t, app.Remove(ctx, restricted.ID))
	// Odd MiB sizes must boot without Firecracker's 2 MiB-aligned THP hint.
	opts.Resources.MemoryMB = 257
	require.Equal(t, "restricted", run(`if touch /forbidden 2>/dev/null; then exit 1; fi; touch /tmp/write; grep -Eq '^NoNewPrivs:[[:space:]]+1' /proc/self/status; printf restricted`))
	// Verify that the guest itself terminates the VMM. Normal removal can
	// mask a halted x86 guest by forcibly reclaiming its cgroup.
	start = time.Now()
	_ = shutdownGuest(ctx, host.Jail(row.NativeID)+"/guest.sock")
	require.Eventually(t, func() bool {
		state, err := client.backend.state(ctx, row.NativeID, row.AttemptToken)
		return err == nil && state == "stopped"
	}, 5*time.Second, 10*time.Millisecond)
	t.Log("guest shutdown through VMM exit", time.Since(start))
	require.NoError(t, app.Remove(ctx, created.ID))
	require.NoDirExists(t, host.Jail(row.NativeID))
	require.NoDirExists(t, "/sys/fs/cgroup/opensbx/"+row.NativeID)
	t.Run("persistent volumes", func(t *testing.T) {
		require.NoError(t, app.OpenSnapshots(ctx, dir, 10<<30))
		v, err := app.CreateVolume(ctx, "", "cache", 64)
		require.NoError(t, err)
		require.EqualValues(t, 64, v.CapacityMiB)
		const target = "/root/.npm"
		const file = target + "/example"
		opts := sandbox.CreateOptions{Image: image, Security: sandbox.SecurityOptions{Network: "none"},
			Mounts: []sandbox.Mount{{Volume: "cache", Destination: target}}}
		writer, err := app.Create(ctx, opts)
		require.NoError(t, err)
		require.NoError(t, app.WriteFile(ctx, writer.ID, file, "saved"))
		require.NoError(t, app.WriteFile(ctx, writer.ID, "/root-only", "root"))
		_, err = app.Restart(ctx, writer.ID)
		require.NoError(t, err)
		got, err := app.ReadFile(ctx, writer.ID, file)
		require.NoError(t, err)
		require.Equal(t, "saved", got)
		require.NoError(t, app.Stop(ctx, writer.ID))
		_, err = app.CreateVolume(ctx, "cache", "stable", 0)
		require.NoError(t, err)
		clone, err := app.Clone(ctx, writer.ID, sandbox.CreateOptions{})
		require.NoError(t, err)
		got, err = app.ReadFile(ctx, clone.ID, "/root-only")
		require.NoError(t, err)
		require.Equal(t, "root", got)
		_, err = app.ReadFile(ctx, clone.ID, file)
		require.Error(t, err)
		require.NoError(t, app.Remove(ctx, clone.ID))
		require.NoError(t, app.Remove(ctx, writer.ID))
		writer, err = app.Create(ctx, opts)
		require.NoError(t, err)
		require.NoError(t, app.WriteFile(ctx, writer.ID, file, "updated"))
		opts.Security = sandbox.SecurityOptions{Profile: "restricted"}
		opts.Mounts[0].Version, opts.Mounts[0].ReadOnly = "stable", true
		reader, err := app.Create(ctx, opts)
		require.NoError(t, err)
		got, err = app.ReadFile(ctx, reader.ID, file)
		require.NoError(t, err)
		require.Equal(t, "saved", got)
		require.Error(t, app.WriteFile(ctx, reader.ID, file, "denied"))
		require.NoError(t, app.Remove(ctx, reader.ID))
		require.NoError(t, app.Remove(ctx, writer.ID))
		require.NoError(t, app.DeleteVolume(ctx, "cache", "stable"))
		require.NoError(t, app.DeleteVolume(ctx, "", "cache"))
	})
	rows, err := repo.FindAll()
	require.NoError(t, err)
	require.Empty(t, rows)
	ops, err := repo.Operations(kind)
	require.NoError(t, err)
	require.Empty(t, ops)
	entries, err := os.ReadDir(filepath.Join(client.dir, "instances"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

func checkDiskAccess(t *testing.T, client *Client, id string, readOnly bool) {
	t.Helper()
	path := client.disk(id)
	info, err := os.Stat(path)
	require.NoError(t, err)
	mounted, err := os.Stat(host.Jail(id) + "/disk")
	require.NoError(t, err)
	require.True(t, os.SameFile(info, mounted))
	var fs unix.Statfs_t
	require.NoError(t, unix.Statfs(host.Jail(id)+"/disk", &fs))
	require.Equal(t, readOnly, fs.Flags&unix.ST_RDONLY != 0)
	acl, err := exec.Command("getfacl", "-ncp", path).Output()
	require.NoError(t, err)
	perm := "rw-"
	if readOnly {
		perm = "r--"
	}
	uid := (host.Request{ID: id}).UID()
	require.Contains(t, string(acl), "user:"+strconv.Itoa(uid)+":"+perm+"\n")
	require.Contains(t, string(acl), "group::---\n")
	require.Contains(t, string(acl), "other::---\n")
}

// Exercise the launcher and the agent independently of the registry and OCI
// formatter. The only input to mke2fs here is the host's trusted busybox-static.
func TestFirecrackerOfflineBoot(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client, _ := testClient(t)
	client.backend = nativeVMM()
	// Simulate a failed clone after the VMM is already running. The staged
	// inode must still be private and rollback must reclaim the empty VM.
	var failedID string
	var aclErr error
	var config struct {
		Drives []struct {
			Path string `json:"path_on_host"`
		} `json:"drives"`
	}
	client.clone = func(_ context.Context, _, _, disk string, prepare func(*os.File) error) (rootfs.Disk, error) {
		failedID = filepath.Base(filepath.Dir(disk))
		staged := disk + ".test"
		f, err := os.OpenFile(staged, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
		if err != nil {
			return rootfs.Disk{}, err
		}
		defer f.Close()
		if err := prepare(f); err != nil {
			return rootfs.Disk{}, err
		}
		_, aclErr = unix.Getxattr(staged, "system.posix_acl_access", nil)
		if err := api(ctx, host.Jail(failedID)+"/api.sock", "GET", "/vm/config", "", &config); err != nil {
			return rootfs.Disk{}, err
		}
		return rootfs.Disk{}, io.ErrUnexpectedEOF
	}
	_, err := client.Create(ctx, testRequest())
	require.ErrorIs(t, err, io.ErrUnexpectedEOF)
	require.ErrorIs(t, aclErr, unix.ENODATA)
	require.Len(t, config.Drives, 1)
	require.Equal(t, "/empty", config.Drives[0].Path)
	require.NoDirExists(t, host.Jail(failedID))
	require.NoDirExists(t, client.path(failedID))
	require.NoDirExists(t, "/sys/fs/cgroup/opensbx/"+failedID)
	require.NoDirExists(t, "/run/opensbx-fcnet/"+failedID)

	client.clone = func(ctx context.Context, _, _, disk string, prepare func(*os.File) error) (rootfs.Disk, error) {
		dir := t.TempDir()
		for _, sub := range []string{"dev", "proc", "sys", "etc", "tmp", "bin"} {
			require.NoError(t, os.Mkdir(filepath.Join(dir, sub), 0755))
		}
		busybox, err := exec.LookPath("busybox")
		require.NoError(t, err)
		bin, err := os.ReadFile(busybox)
		require.NoError(t, err)
		require.NoError(t, os.WriteFile(dir+"/bin/busybox", bin, 0755))
		require.NoError(t, os.WriteFile(disk, nil, 0600))
		require.NoError(t, os.Truncate(disk, 128<<20))
		require.NoError(t, exec.CommandContext(ctx, "mke2fs", "-q", "-F", "-t", "ext4", "-d", dir, disk).Run())
		return testDisk(disk, prepare)
	}
	req := testRequest()
	req.Ports = []string{"8080/tcp", "8080/udp"}
	start := time.Now()
	created, err := client.Create(ctx, req)
	require.NoError(t, err)
	t.Log("disk creation and jailed boot", time.Since(start))
	id := created.ID
	defer func() { require.NoError(t, client.Remove(context.Background(), id)) }()
	row, err := client.owned(id)
	require.NoError(t, err)
	row.ImageManifest = "manifest"
	require.NoError(t, client.AdoptCreation(ctx, *row))
	require.ErrorContains(t, client.backend.remove(ctx, id, randomID()), "unrelated jail")
	// Even graceful shutdown via vsock must require a matching ownership proof.
	state, err := client.backend.state(ctx, id, row.AttemptToken)
	require.NoError(t, err)
	require.Equal(t, "running", state)
	start = time.Now()
	require.NoError(t, client.Pause(ctx, id))
	require.NoError(t, client.Resume(ctx, id))
	t.Log("pause and resume", time.Since(start))
	start = time.Now()
	command, err := client.ExecCommand(ctx, id, runtimeio.ExecCommandRequest{Command: "/bin/busybox", Args: []string{"sh", "-ec", `test -e /sys/class/net/eth0; echo ready; echo warning >&2; exit 23`}})
	require.NoError(t, err)
	finished, err := client.WaitCommand(ctx, id, command.ID)
	require.NoError(t, err)
	require.NotNil(t, finished.ExitCode)
	require.Equal(t, 23, *finished.ExitCode)
	t.Log("exec through exit", time.Since(start))
	logs, err := client.GetCommandLogs(ctx, id, command.ID)
	require.NoError(t, err)
	require.Equal(t, "ready\n", logs.Stdout)
	require.Equal(t, "warning\n", logs.Stderr)
	var out bytes.Buffer
	input := []byte{0, 255, '\n', 42}
	code, err := client.Session(ctx, id, sandbox.ProcessRequest{Command: "/bin/busybox", Args: []string{"cat"}}, sandbox.Session{Input: io.NopCloser(bytes.NewReader(input)), Out: &out})
	require.NoError(t, err)
	require.Zero(t, code)
	require.Equal(t, input, out.Bytes())
	out.Reset()
	code, err = client.Session(ctx, id, sandbox.ProcessRequest{Command: "/bin/busybox", Args: []string{"stty", "size"}}, sandbox.Session{Out: &out, Window: sandbox.Window{Width: 101, Height: 38}})
	require.NoError(t, err)
	require.Zero(t, code, out.String())
	require.Equal(t, "38 101", strings.TrimSpace(out.String()))
	// Reproduce a disk reference outliving the VMM. Stop must wait for
	// the bind mount to drain instead of returning EBUSY or detaching it.
	pin, err := os.Open(host.Jail(id) + "/disk")
	require.NoError(t, err)
	defer pin.Close()
	start = time.Now()
	stopped := make(chan error, 1)
	go func() { stopped <- client.Stop(ctx, id) }()
	require.Eventually(t, func() bool {
		_, err := os.Stat("/sys/fs/cgroup/opensbx/" + id)
		return os.IsNotExist(err)
	}, 5*time.Second, 10*time.Millisecond)
	select {
	case err := <-stopped:
		t.Fatalf("stop returned while the disk mount was busy: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	require.NoError(t, pin.Close())
	require.NoError(t, <-stopped)
	t.Log("stop and host cleanup", time.Since(start))
	info, err := os.Stat(client.disk(id))
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), info.Mode().Perm())
	_, err = unix.Getxattr(client.disk(id), "system.posix_acl_access", nil)
	require.ErrorIs(t, err, unix.ENODATA)
	require.NoDirExists(t, host.Jail(id))
	require.NoDirExists(t, "/sys/fs/cgroup/opensbx/"+id)
}
