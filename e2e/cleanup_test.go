//go:build e2e

package e2e_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/glebarez/sqlite"
	"github.com/stretchr/testify/require"
	"gorm.io/gorm"
	"gorm.io/gorm/logger"
	"opensbx/internal/applecontainer"
	"opensbx/internal/database"
)

func (h *harness) native(args ...string) ([]byte, error) {
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	return exec.CommandContext(ctx, h.runtime, args...).CombinedOutput()
}

func (h *harness) preflight(t *testing.T) {
	t.Helper()
	if h.runtime == "docker" {
		b, err := h.native("info", "--format", "{{.OSType}}/{{.Architecture}}")
		require.NoError(t, err, "Docker is required (never skipped): %s", b)
		h.platform = strings.TrimSpace(string(b))
		h.platform = strings.ReplaceAll(h.platform, "aarch64", "arm64")
		h.platform = strings.ReplaceAll(h.platform, "x86_64", "amd64")
	} else if h.runtime == "container" {
		b, err := h.native("system", "status")
		require.NoError(t, err, "Apple container must already be running: %s", b)
		h.platform = "linux/arm64"
	} else {
		require.Equal(t, "linux", runtime.GOOS, "Firecracker E2E requires Linux")
		require.Contains(t, []string{"amd64", "arm64"}, runtime.GOARCH, "Firecracker E2E requires Linux amd64 or arm64")
		binary := "/usr/local/lib/opensbx/firecracker/firecracker"
		info, err := os.Stat(binary)
		require.NoError(t, err, "Firecracker binary from the prepared host")
		require.True(t, info.Mode().IsRegular() && info.Mode().Perm()&0111 != 0, "Firecracker binary must be executable")
		h.platform = "linux/" + runtime.GOARCH
	}
	require.Contains(t, []string{"linux/amd64", "linux/arm64"}, h.platform)
	var err error
	h.baseline, err = h.imageRefs()
	require.NoError(t, err, "snapshot native image references before creating resources")
}

func (h *harness) imageRefs() (map[string]bool, error) {
	refs := map[string]bool{}
	if h.runtime == "docker" {
		b, err := h.native("image", "ls", "--format", "{{.Repository}}:{{.Tag}}")
		if err != nil {
			return nil, fmt.Errorf("list Docker image refs: %w: %s", err, b)
		}
		for _, ref := range strings.Fields(string(b)) {
			refs[ref] = true
		}
	} else if h.runtime == "container" {
		b, err := h.native("image", "list", "--format", "json")
		if err != nil {
			return nil, fmt.Errorf("list Apple image refs: %w: %s", err, b)
		}
		var entries []struct{ Configuration struct{ Name string } }
		if err := json.Unmarshal(b, &entries); err != nil {
			return nil, err
		}
		for _, entry := range entries {
			refs[entry.Configuration.Name] = true
		}
	}
	return refs, nil
}

func (h *harness) inventory() (map[string]string, error) {
	states := map[string]string{}
	if h.runtime == "docker" {
		b, err := h.native("ps", "--all", "--no-trunc", "--format", "{{.ID}} {{.State}}")
		if err != nil {
			return nil, fmt.Errorf("Docker inventory: %w: %s", err, b)
		}
		for _, line := range strings.Split(strings.TrimSpace(string(b)), "\n") {
			if line == "" {
				continue
			}
			fields := strings.Fields(line)
			if len(fields) != 2 {
				return nil, fmt.Errorf("invalid Docker inventory line: %q", line)
			}
			states[fields[0]] = fields[1]
		}
	} else if h.runtime == "container" {
		b, err := h.native("list", "--all", "--format", "json")
		if err != nil {
			return nil, fmt.Errorf("Apple inventory: %w: %s", err, b)
		}
		var entries []struct {
			Configuration struct{ ID string }
			Status        struct{ State string }
		}
		if err := json.Unmarshal(b, &entries); err != nil {
			return nil, err
		}
		for _, entry := range entries {
			if entry.Configuration.ID == "" || entry.Status.State == "" {
				return nil, fmt.Errorf("invalid Apple inventory entry")
			}
			states[entry.Configuration.ID] = entry.Status.State
		}
	} else {
		instances := filepath.Join(h.data, "runtimes", "firecracker", "instances")
		entries, err := os.ReadDir(instances)
		if err != nil && !os.IsNotExist(err) {
			return nil, fmt.Errorf("Firecracker instance inventory: %w", err)
		}
		for _, entry := range entries {
			if entry.IsDir() {
				// Independently check whether the jailer's per-VM cgroup has
				// processes, even when the management daemon is down.
				states[entry.Name()] = "stopped"
				data, err := os.ReadFile(filepath.Join("/sys/fs/cgroup/opensbx", entry.Name(), "cgroup.events"))
				if err != nil && !os.IsNotExist(err) {
					return nil, err
				}
				if strings.Contains(string(data), "populated 1") {
					states[entry.Name()] = "running"
				}
			}
		}
	}
	return states, nil
}

// Open existing state read-only: assertions must not migrate, repair, or create
// the database they are verifying.
func (h *harness) database() (*gorm.DB, func(), error) {
	path := filepath.Join(h.data, "runtimes", h.runtime, "sandbox.db")
	if _, err := os.Stat(path); err != nil {
		return nil, nil, err
	}
	db, err := gorm.Open(sqlite.Open("file:"+filepath.ToSlash(path)+"?mode=ro"), &gorm.Config{Logger: logger.Default.LogMode(logger.Silent)})
	if err != nil {
		return nil, nil, err
	}
	sqlDB, err := db.DB()
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = sqlDB.Close() }, nil
}

func (h *harness) captureOwnership() error {
	db, closeDB, err := h.database()
	if err != nil {
		return err
	}
	defer closeDB()
	var rows []database.Sandbox
	if err := db.Find(&rows).Error; err != nil {
		return err
	}
	for _, row := range rows {
		if !strings.HasPrefix(row.ID, "sbx-") || row.NativeID == "" {
			return fmt.Errorf("invalid identity in isolated database: %q", row.ID)
		}
		if h.runtime == "firecracker" {
			if matched, _ := regexp.MatchString(`^[0-9a-f]{32}$`, row.NativeID); !matched {
				return fmt.Errorf("invalid Firecracker native identity %q", row.NativeID)
			}
			if h.jailTokens == nil {
				h.jailTokens = make(map[string]string)
			}
			h.jailTokens[row.NativeID] = row.AttemptToken
			cache := filepath.Join(h.data, "runtimes", "firecracker", "rootfs")
			if info, err := os.Stat(cache); err != nil || !info.IsDir() {
				return fmt.Errorf("Firecracker rootfs cache is missing: %v", err)
			}
			instance := filepath.Join(h.data, "runtimes", "firecracker", "instances", row.NativeID)
			for _, file := range []string{"metadata.json", "rootfs.ext4"} {
				if info, err := os.Stat(filepath.Join(instance, file)); err != nil || !info.Mode().IsRegular() {
					return fmt.Errorf("Firecracker instance %s missing regular %s: %v", row.NativeID, file, err)
				}
			}
		}
		h.owned[row.ID] = row.NativeID
		if row.BaseManifest != "" {
			if err := h.trackSnapshotCache(row.ImageManifest); err != nil {
				return err
			}
		}
	}
	return nil
}

func (h *harness) trackSnapshotCache(digest string) error {
	if h.runtime == "firecracker" {
		return nil
	}
	ref, err := applecontainer.CacheReference(digest)
	if err != nil {
		return err
	}
	if h.runtime == "docker" {
		ref = "localhost/opensbx-cache:" + strings.TrimPrefix(digest, "sha256:")
	}
	h.snapshotCaches[ref] = true
	return nil
}

func (h *harness) emptyDB() error {
	db, closeDB, err := h.database()
	if err != nil {
		return err
	}
	defer closeDB()
	for _, model := range []any{&database.Sandbox{}, &database.Command{}, &database.Snapshot{}, &database.Operation{}, &database.Volume{}} {
		var n int64
		if err := db.Model(model).Count(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("%T retains %d test records", model, n)
		}
	}
	for _, table := range []string{"sandbox_tags", "volume_attachments"} {
		var n int64
		if err := db.Table(table).Count(&n).Error; err != nil {
			return err
		}
		if n != 0 {
			return fmt.Errorf("%s retains %d test records", table, n)
		}
	}
	entries, err := os.ReadDir(filepath.Join(h.data, "runtimes", h.runtime, "sandbox.db.snapshots"))
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(entries) != 0 {
		return fmt.Errorf("snapshot storage retains %d artifacts", len(entries))
	}
	return nil
}

func (h *harness) cleanup(t *testing.T) {
	// Capture recovery rows even when a create failed before returning an ID.
	if err := h.captureOwnership(); err != nil && !os.IsNotExist(err) {
		t.Errorf("cleanup ownership discovery: %v", err)
	}
	if h.done != nil {
		select {
		case <-h.done:
		default:
			for id := range h.owned {
				status, b, err := h.request("DELETE", "/v1/sandboxes/"+id, nil, h.key, nil)
				if err != nil || (status != 204 && status != 404) {
					t.Errorf("API cleanup %s: status=%d err=%v body=%s", id, status, err, b)
				}
			}
		}
	}
	if err := h.stop(); err != nil {
		t.Errorf("cleanup server termination: %v", err)
	}
	processLogs := make([]string, len(h.logs))
	for i, log := range h.logs {
		processLogs[i] = log.text()
	}
	if processIDs := raceReportProcessIDs(processLogs); len(processIDs) > 0 {
		t.Errorf("Go race detector WARNING: DATA RACE found in server process log(s) %v", processIDs)
	}
	if len(h.owned) > 0 {
		states, err := h.inventory()
		if err != nil {
			t.Errorf("cleanup native inventory: %v", err)
		} else {
			for _, id := range h.owned {
				if _, exists := states[id]; !exists {
					continue
				}
				t.Errorf("API cleanup left native sandbox %s; attempting exact-resource fallback", id)
				// This fallback is limited to exact IDs from our private DB.
				args := []string{"rm", "--force", id}
				if h.runtime == "container" {
					args = []string{"delete", "--force", id}
				}
				if h.runtime == "firecracker" {
					// The launcher must verify the durable owner token and stop
					// the cgroup before removing any mount or jail.
					h.removeJail(t, id)
					continue
				}
				b, err := h.native(args...)
				if err != nil {
					t.Errorf("fallback removal %s: %v: %s", id, err, b)
				}
			}
			states, err = h.inventory()
			if err != nil {
				t.Errorf("verify native cleanup: %v", err)
			}
			for _, id := range h.owned {
				if _, exists := states[id]; exists {
					t.Errorf("test-owned sandbox remains in runtime: %s", id)
				}
			}
		}
	}
	if h.runtime == "firecracker" {
		for _, nativeID := range h.owned {
			jail := filepath.Join("/srv/opensbx/firecracker", nativeID)
			if _, err := os.Lstat(jail); err == nil {
				t.Errorf("API cleanup left Firecracker jail %s", nativeID)
				h.removeJail(t, nativeID)
			} else if !os.IsNotExist(err) {
				t.Errorf("verify Firecracker jail cleanup %s: %v", nativeID, err)
			}
			if _, err := os.Lstat(filepath.Join("/sys/fs/cgroup/opensbx", nativeID)); err == nil {
				t.Errorf("API cleanup left Firecracker cgroup %s", nativeID)
			} else if !os.IsNotExist(err) {
				t.Errorf("verify Firecracker cgroup cleanup %s: %v", nativeID, err)
			}
		}
	}
	if err := h.emptyDB(); err != nil && !os.IsNotExist(err) {
		t.Errorf("database cleanup verification: %v", err)
	}
	if h.cache != "" {
		h.snapshotCaches[h.cache] = true
	}
	for ref := range h.snapshotCaches {
		if h.baseline[ref] {
			continue
		}
		refs, err := h.imageRefs()
		if err != nil {
			t.Errorf("cache cleanup inventory: %v", err)
		} else if refs[ref] {
			args := []string{"image", "rm", ref}
			if h.runtime == "container" {
				args = []string{"image", "delete", ref}
			} else if h.runtime == "firecracker" {
				// Firecracker's immutable rootfs cache is scoped to this
				// harness's data directory and is removed with that directory.
				continue
			}
			b, err := h.native(args...)
			if err != nil {
				t.Errorf("cache cleanup: %v: %s", err, b)
			}
			refs, err = h.imageRefs()
			if err != nil || refs[ref] {
				t.Errorf("cache reference remains or verification failed: %v", err)
			}
		}
	}
	if h.baseline != nil && h.runtime != "firecracker" {
		refs, err := h.imageRefs()
		if err != nil {
			t.Errorf("verify preserved native image references: %v", err)
		} else {
			for ref := range h.baseline {
				if ref != "<none>:<none>" && !refs[ref] {
					t.Errorf("pre-existing native image reference is missing: %s", ref)
				}
			}
		}
	}
	var logs strings.Builder
	for i, processLog := range processLogs {
		fmt.Fprintf(&logs, "\n--- server process %d ---\n%s", i+1, processLog)
	}
	if t.Failed() {
		t.Log(logs.String())
	}
	if dir := os.Getenv("OPENSBX_E2E_ARTIFACTS"); dir != "" {
		if err := os.MkdirAll(dir, 0700); err != nil {
			t.Errorf("create diagnostic directory: %v", err)
		} else if err := os.WriteFile(filepath.Join(dir, h.runtime+"-server.log"), []byte(logs.String()), 0600); err != nil {
			t.Errorf("save diagnostic log: %v", err)
		}
	}
	h.http.CloseIdleConnections()
	if err := os.RemoveAll(h.root); err != nil {
		t.Errorf("remove isolated database/catalog directory: %v", err)
	}
	if _, err := os.Stat(h.root); !os.IsNotExist(err) {
		t.Errorf("isolated test state still exists: %v", err)
	}
	if !t.Failed() {
		t.Log("Cleanup verified: no owned sandboxes, sandbox/command/snapshot/volume rows, attachments, snapshot artifacts or introduced cache references; temporary database and catalog removed")
	}
}
