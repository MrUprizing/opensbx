//go:build e2e && performance

package e2e_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"opensbx/models"
)

func benchmarkCLI(t *testing.T, h *harness, input []byte, args ...string) []byte {
	t.Helper()
	data, stderr, err := h.commandCLI(t, input, args...)
	require.NoError(t, err, "%s: %s", args[0], stderr)
	return data
}

func fileHash(t *testing.T, path string) []byte {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	hash := sha256.New()
	_, err = io.Copy(hash, f)
	require.NoError(t, err)
	return hash.Sum(nil)
}

func measureTransfers(t *testing.T, h *harness, id string, r *performanceReport) {
	r.TransferSizes = map[string]int64{}
	for _, tc := range []struct{ count, size int }{
		{1, 1024}, {1, 1 << 20}, {1, 10 << 20}, {1, 100 << 20}, {100, 1024}, {1000, 1024},
	} {
		label := fmt.Sprintf("%dx%d", tc.count, tc.size)
		dir := t.TempDir()
		src, dst := filepath.Join(dir, "src"), filepath.Join(dir, "dst")
		if tc.count > 1 {
			require.NoError(t, os.Mkdir(src, 0700))
		}
		guest := "/tmp/bench-" + label
		rng := rand.NewChaCha8([32]byte{})
		var names []string
		for i := range tc.count {
			name := ""
			if tc.count > 1 {
				name = fmt.Sprintf("data-%04d", i)
			}
			names = append(names, name)
			f, err := os.Create(filepath.Join(src, name))
			require.NoError(t, err)
			_, err = io.CopyN(f, rng, int64(tc.size))
			require.NoError(t, f.Close())
			require.NoError(t, err)
		}
		for _, op := range []struct{ verb, from, to string }{{"push", src, guest}, {"pull", guest, dst}} {
			name := "transfer/" + op.verb + "/" + label
			start := time.Now()
			benchmarkCLI(t, h, nil, "file", op.verb, id, op.from, op.to)
			r.record(name, "CLI wall time including process start; excludes file generation and SHA-256 checks", time.Since(start))
			r.TransferSizes[name] = int64(tc.count * tc.size)
		}
		if tc.count > 1 {
			entries, err := os.ReadDir(dst)
			require.NoError(t, err)
			require.Len(t, entries, tc.count)
		}
		for _, name := range names {
			require.True(t, bytes.Equal(fileHash(t, filepath.Join(src, name)), fileHash(t, filepath.Join(dst, name))), "SHA-256 mismatch for %s/%s", label, name)
		}
	}
}

// Use a deterministic, low-compressibility workload instead of sparse zeros.
const prepareSnapshot = `const fs = require("fs"), crypto = require("crypto");
const stream = crypto.createCipheriv("aes-256-ctr", Buffer.alloc(32), Buffer.alloc(16));
const hash = crypto.createHash("sha256"), fd = fs.openSync("/bench-data", "w");
for (let i = 0; i < Number(process.argv[1]); i++) {
  const block = stream.update(Buffer.alloc(1 << 20));
  fs.writeFileSync(fd, block);
  hash.update(block);
}
fs.closeSync(fd);
fs.writeFileSync("/bench.sha", hash.digest("hex") + "  /bench-data\n");`

func prepareSource(t *testing.T, h *harness, mib int) string {
	id := createPerformanceSandbox(t, h, nil).ID
	cmd := h.command(t, id, "node", "-e", prepareSnapshot, fmt.Sprint(mib))
	require.Zero(t, *h.waitCommand(t, id, cmd.ID).ExitCode)
	h.api(t, "POST", "/v1/sandboxes/"+id+"/stop", nil, 200, nil)
	return id
}

func measureSnapshots(t *testing.T, h *harness, r *performanceReport) {
	r.SnapshotSizes = map[string]int64{}
	for _, size := range []int{0, 10, 100, 500} {
		id := prepareSource(t, h, size)
		label := fmt.Sprintf("%dMiB", size)
		base := "/v1/sandboxes/" + id
		var snap models.Snapshot
		start := time.Now()
		h.api(t, "POST", base+"/snapshots", nil, 201, &snap)
		r.record("snapshot/capture/"+label, "REST capture of a stopped, prepared sandbox", time.Since(start))
		r.SnapshotSizes[label] = snap.Size
		require.Positive(t, snap.Size)
		require.NoError(t, h.trackSnapshotCache(snap.Digest))
		path := "/v1/snapshots/" + snap.ID
		for _, op := range []struct{ name, url string }{{"restore", path + "/restore"}, {"clone", base + "/clone"}} {
			var copy models.CreateSandboxResponse
			start := time.Now()
			h.api(t, "POST", op.url, models.RestoreRequest{Confirm: op.name == "restore"}, 201, &copy)
			r.record("snapshot/"+op.name+"/"+label, "REST operation through startup; excludes checksum verification", time.Since(start))
			verifyCreated(t, h, copy.ID)
			check := h.command(t, copy.ID, "sha256sum", "-c", "/bench.sha")
			require.Zero(t, *h.waitCommand(t, copy.ID, check.ID).ExitCode)
			h.remove(t, copy.ID)
		}
		start = time.Now()
		h.api(t, "DELETE", path, nil, 204, nil)
		r.record("snapshot/delete/"+label, "REST snapshot deletion", time.Since(start))
		h.remove(t, id)
	}
	ids := []string{prepareSource(t, h, 0), prepareSource(t, h, 0)}
	snaps := make([]models.Snapshot, 2)
	errs := make([]error, 2)
	elapsed := simultaneous(2, func(i int) {
		_, body, err := timedPerformanceRequest(h, "POST", "/v1/sandboxes/"+ids[i]+"/snapshots", nil, 201)
		if err == nil {
			err = json.Unmarshal(body, &snaps[i])
		}
		errs[i] = err
	})
	for i, snap := range snaps {
		require.NoError(t, errs[i])
		require.NotEmpty(t, snap.ID)
		h.api(t, "DELETE", "/v1/snapshots/"+snap.ID, nil, 204, nil)
		h.remove(t, ids[i])
	}
	r.record("snapshot/capture_pair", "two simultaneous REST captures of different stopped sources", elapsed)
}
