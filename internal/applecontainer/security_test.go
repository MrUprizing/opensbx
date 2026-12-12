package applecontainer

import (
	"encoding/json"
	"io"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"opensbx/internal/database"
	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"
)

func TestApple171IsolationInventory(t *testing.T) {
	// Security fields from `container list --all --format json` on 1.7.1.
	const data = `{"configuration":{"capAdd":[],"capDrop":["ALL"],
		"mounts":[{"destination":"/tmp","options":["nosuid","nodev","noexec","size=32m","mode=1777"],"source":"tmpfs","type":{"tmpfs":{}}}],
		"networks":[],"publishedPorts":[],"publishedSockets":[],"readOnly":true,
		"resources":{"cpuOverhead":1,"cpus":1,"memoryInBytes":536870912},"virtualization":false},"status":{"networks":[],"state":"stopped"}}`
	var info containerInfo
	require.NoError(t, json.Unmarshal([]byte(data), &info))
	policy := sandbox.SecurityPolicy{Network: "none", ReadOnly: true, DropAllCapabilities: true, TmpMiB: 32}
	require.NoError(t, verifySecurity(info, policy))
	info.Configuration.CapAdd = []string{"NET_RAW"}
	require.ErrorIs(t, verifySecurity(info, policy), sandbox.ErrUnsupported)
	info.Configuration.CapAdd = nil
	info.Configuration.Networks = nil
	require.ErrorIs(t, verifySecurity(info, policy), sandbox.ErrUnsupported)
}

func TestAppleIsolationCreationAndDrift(t *testing.T) {
	var id string
	state := "stopped"
	drift := false
	r := &scriptedRunner{t: t}
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch args[0] {
		case "image":
			_, _ = io.WriteString(out, `[{"ID":"sha256:img","Configuration":{"Name":"node:24","Descriptor":{"Digest":"sha256:img"}},"Variants":[{"Platform":{"Architecture":"arm64","OS":"linux"},"Size":55}]}]`)
		case "create":
			id = args[4]
			require.Contains(t, strings.Join(args, " "), "--network none --read-only --tmpfs /tmp:nosuid,nodev,noexec,size=64m,mode=1777 --cap-drop ALL --tty node:24")
		case "start":
			require.False(t, drift)
			state = "running"
		case "list":
			data := listJSON(id, state, `[]`)
			if !drift {
				data = strings.Replace(data, `"ID":`, `"Networks":[],"Mounts":[{"Source":"tmpfs","Destination":"/tmp","Options":["nosuid","nodev","noexec","size=64m","mode=1777"]}],"CapDrop":["ALL"],"ReadOnly":true,"ID":`, 1)
			}
			_, _ = io.WriteString(out, data)
		default:
			t.Fatalf("unexpected mutation: %v", args)
		}
		return nil
	}
	c, repo := testClient(t, r)
	p := sandbox.SecurityPolicy{Version: 1, Profile: "compatible", Network: "none", ReadOnly: true, DropAllCapabilities: true, TmpMiB: 64}
	_, err := c.Create(t.Context(), runtimeio.CreateSandboxRequest{Image: "node:24", Security: p})
	require.NoError(t, err)
	defer c.clearTimer(id)
	row, err := repo.FindByID(id)
	require.NoError(t, err)
	require.Equal(t, &p, row.Security)
	drift = true
	_, err = c.Restart(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	state = "stopped"
	_, err = c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
}

func TestAppleIsolationMismatchAfterStartStopsDuringRecovery(t *testing.T) {
	id := "opensbx-eeeeeeeeeeeeeeeeeeeeeeeeeeeeeeee"
	state := "stopped"
	r := &scriptedRunner{t: t}
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		switch args[0] {
		case "list":
			data := listJSON(id, state, `[]`)
			if state == "stopped" {
				data = strings.Replace(data, `"ID":`, `"ReadOnly":true,"ID":`, 1)
			}
			_, _ = io.WriteString(out, data)
		case "start":
			state = "running"
		case "stop":
			state = "stopped"
		default:
			t.Fatalf("unexpected call %v", args)
		}
		return nil
	}
	c, repo := testClient(t, r)
	defer c.recovery.Stop()
	require.NoError(t, repo.Save(database.Sandbox{ID: id, Name: id, Security: &sandbox.SecurityPolicy{ReadOnly: true}}))
	_, err := c.Start(t.Context(), id)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.NoError(t, c.reconcileResource(t.Context(), id))
	require.Equal(t, "stopped", state)
}
