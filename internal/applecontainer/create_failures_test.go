package applecontainer

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"opensbx/internal/runtimeio"
	"opensbx/internal/sandbox"

	"github.com/stretchr/testify/require"
)

func TestCreateRejectsUnsupportedResourcesBeforeInventory(t *testing.T) {
	c, _ := testClient(t, expectCLI(t))
	_, err := c.Create(t.Context(), runtimeio.CreateSandboxRequest{Image: "node:24"})
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	req := appleCreateRequest("node:24")
	req.Resources = &runtimeio.ResourceLimits{Memory: 8193}
	_, err = c.Create(t.Context(), req)
	require.ErrorContains(t, err, "memory")
	req = appleCreateRequest("node:24")
	req.Timeout = -1
	_, err = c.Create(t.Context(), req)
	require.ErrorContains(t, err, "timeout")
	policy := sandbox.SecurityPolicy{PIDs: 8}
	req = appleCreateRequest("node:24")
	req.Security = policy
	_, err = c.Create(t.Context(), req)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, verifySecurity(containerInfo{}, policy), sandbox.ErrUnsupported)
}

func TestMaterializeAndCreateRequireLocalPlatformEvenForDigestHit(t *testing.T) {
	image := sandbox.Image{ManifestDigest: "sha256:" + strings.Repeat("a", 64), Platform: sandbox.Platform{OS: "linux", Architecture: "arm64"}}
	ref, err := CacheReference(image.ManifestDigest)
	require.NoError(t, err)
	list := cliStep{argv: "image list --format json", output: `[{"Configuration":{"Name":"` + ref + `","Descriptor":{"Digest":"sha256:index"}},"Variants":[{"Platform":{"Architecture":"amd64","OS":"linux"}}]}]`}
	c, _ := testClient(t, expectCLI(t, list, list))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = c.Materialize(ctx, image)
	require.ErrorIs(t, err, context.Canceled)
	_, err = c.Materialize(t.Context(), image)
	require.ErrorContains(t, err, "linux/arm64")
	_, err = c.Create(t.Context(), appleCreateRequest("sha256:index"))
	require.ErrorContains(t, err, "linux/arm64")
}

func TestMaterializeRequiresTemporaryStorageBeforeInventory(t *testing.T) {
	c, _ := testClient(t, expectCLI(t))
	missing := filepath.Join(t.TempDir(), "missing")
	for _, key := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(key, missing)
	}
	if filepath.Clean(os.TempDir()) != missing {
		t.Skip("host controls the temporary directory independently of the environment")
	}
	image := sandbox.Image{ManifestDigest: "sha256:" + strings.Repeat("a", 64), Platform: sandbox.Platform{OS: "linux", Architecture: "arm64"}}
	_, err := c.Materialize(t.Context(), image)
	require.ErrorIs(t, err, os.ErrNotExist)
}

func TestCreateAbortsBeforeNativeMutationOnCancellationOrPublicIDConflict(t *testing.T) {
	for _, conflict := range []bool{true, false} {
		row := fixtureOwner()
		ctx, cancel := context.WithCancel(t.Context())
		req := appleCreateRequest("node:24")
		r := &scriptedRunner{t: t}
		c, repo := testClient(t, r)
		if conflict {
			require.NoError(t, repo.CreateOwnership(row))
		}
		r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
			require.True(t, cacheInventory(args, out, req.Image))
			if !conflict {
				cancel()
			}
			return nil
		}
		_, err := c.Create(ctx, req)
		cancel()
		if conflict {
			require.ErrorContains(t, err, "already has ownership")
		} else {
			require.ErrorIs(t, err, context.Canceled)
		}
		ops, err := repo.Operations("container")
		require.NoError(t, err)
		require.Empty(t, ops)
	}
}

func TestCreatePortRetryPersistsOnlySuccessfulMapping(t *testing.T) {
	r := &scriptedRunner{t: t}
	c, repo, _ := lifecycleFixture(t, r)
	var created []string
	var published string
	state := "stopped"
	r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
		if cacheInventory(args, out, "node:24") {
			return nil
		}
		switch args[0] {
		case "create":
			created = append(created, args[4])
			publish := slices.Index(args, "--publish")
			require.Positive(t, publish)
			published = args[publish+1]
			require.Regexp(t, `^127\.0\.0\.1:[0-9]+:80/tcp$`, published)
		case "start":
			require.Equal(t, []string{"start", created[len(created)-1]}, args)
			if len(created) == 1 {
				return errors.New("port in use")
			}
			state = "running"
		case "list":
			require.Equal(t, []string{"list", "--all", "--format", "json"}, args)
			ports := `[{"HostPort":` + strings.Split(published, ":")[1] + `,"ContainerPort":80,"Proto":"tcp"}]`
			_, err := io.WriteString(out, listJSON(created[len(created)-1], state, ports))
			return err
		case "delete":
			require.Equal(t, []string{"delete", "--force", created[0]}, args)
		default:
			t.Fatalf("unexpected argv: %v", args)
		}
		return nil
	}
	req := appleCreateRequest("node:24")
	req.Ports = []string{"80", "80/tcp"}
	result, err := c.Create(t.Context(), req)
	require.NoError(t, err)
	require.Len(t, created, 2)
	require.NotEqual(t, created[0], created[1])
	require.Equal(t, created[1], result.ID)
	require.Equal(t, []string{"80/tcp"}, result.Ports)
	op, err := repo.Pending("container", result.ID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.Equal(t, "create", op.Kind)
	require.Equal(t, req.PublicID, op.PublicID)
	require.Equal(t, result.ID, op.Token)
	row := adoptAppleCreation(t, c, result.ID)
	require.Equal(t, "80/tcp", row.Port)
	require.Equal(t, "127.0.0.1:"+row.Ports[row.Port]+":"+row.Port, published)
	require.NoError(t, repo.RequireIdle("container", result.ID))
	ops, err := repo.Operations("container")
	require.NoError(t, err)
	require.Empty(t, ops)
}

func TestCreateCompensationRetainsEvidenceUntilRollbackIsVerified(t *testing.T) {
	for _, tc := range []struct {
		name, failure         string
		keepIntent, keepOwner bool
	}{
		{"list unavailable", "list failed", true, true},
		{"invalid JSON", "unexpected end", true, true},
		{"foreign label", "ownership label mismatch", true, true},
		{"cancel after create", "context canceled", false, false},
		{"cannot retire intent", "retirement failed", true, false},
		{"cannot persist owner", "ownership failed", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := &scriptedRunner{t: t}
			c, repo, db := lifecycleFixture(t, r)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			switch tc.name {
			case "cannot retire intent":
				require.NoError(t, db.Exec(`CREATE TRIGGER block_retire BEFORE DELETE ON operations
					BEGIN SELECT RAISE(ABORT, 'retirement failed'); END`).Error)
			case "cannot persist owner":
				require.NoError(t, db.Exec(`CREATE TRIGGER block_owner BEFORE INSERT ON sandboxes
					BEGIN SELECT RAISE(ABORT, 'ownership failed'); END`).Error)
			}
			var id string
			deleted := false
			r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
				if cacheInventory(args, out, "node:24") {
					return nil
				}
				switch args[0] {
				case "create":
					require.Empty(t, id, "must not retry an ambiguous creation")
					id = args[4]
					if tc.name == "cannot persist owner" {
						return nil
					}
					if tc.name == "cancel after create" {
						cancel()
					}
					return errors.New("lost response")
				case "start":
					require.Equal(t, "cannot persist owner", tc.name)
					require.Equal(t, []string{"start", id}, args)
				case "list":
					payload := listJSON(id, "running", "[]")
					switch tc.name {
					case "list unavailable":
						return errors.New("unavailable")
					case "invalid JSON":
						payload = "{"
					case "foreign label":
						payload = strings.Replace(payload, ownerLabel, "foreign", 1)
					}
					_, err := io.WriteString(out, payload)
					return err
				case "delete":
					require.Equal(t, []string{"delete", "--force", id}, args)
					deleted = true
				default:
					t.Fatalf("unexpected argv: %v", args)
				}
				return nil
			}
			_, err := c.Create(ctx, appleCreateRequest("node:24"))
			require.ErrorContains(t, err, tc.failure)
			require.Equal(t, !tc.keepOwner, deleted)
			op, err := repo.Pending("container", id)
			require.NoError(t, err)
			require.Equal(t, tc.keepIntent, op != nil)
			row, err := repo.FindByNativeID(id)
			require.NoError(t, err)
			require.Equal(t, tc.keepOwner, row != nil)
			if row != nil {
				require.Equal(t, id, row.AttemptToken)
			}
		})
	}
}

func TestCompatibleCreateVerifiesOwnershipBeforeStartAndRunningConfigurationAfter(t *testing.T) {
	for _, failure := range []string{"foreign", "stopped", "image", "resources", "ports", "duplicate ports"} {
		t.Run(failure, func(t *testing.T) {
			r := &scriptedRunner{t: t}
			c, repo, _ := lifecycleFixture(t, r)
			var id string
			started, deleted := false, false
			r.run = func(args []string, _ io.Reader, out, _ io.Writer) error {
				if cacheInventory(args, out, "node:24") {
					return nil
				}
				switch args[0] {
				case "create":
					require.Empty(t, id)
					id = args[4]
				case "start":
					require.NotEqual(t, "foreign", failure)
					require.Equal(t, []string{"start", id}, args)
					started = true
				case "list":
					data := listJSON(id, "stopped", "[]")
					if failure == "foreign" {
						data = strings.Replace(data, ownerLabel, "other", 1)
					} else if started {
						const port = `{"HostPort":43210,"ContainerPort":80,"Proto":"tcp"}`
						switch failure {
						case "image":
							data = strings.Replace(listJSON(id, "running", "[]"), "node:24", "node:25", 1)
						case "resources":
							data = strings.Replace(listJSON(id, "running", "[]"), `"CPUs":1`, `"CPUs":2`, 1)
						case "ports":
							data = listJSON(id, "running", "["+port+"]")
						case "duplicate ports":
							data = listJSON(id, "running", "["+port+","+port+"]")
						}
					}
					_, err := io.WriteString(out, data)
					return err
				case "delete":
					require.Equal(t, []string{"delete", "--force", id}, args)
					deleted = true
					return errors.New("cleanup unavailable")
				default:
					t.Fatalf("unexpected command %v", args)
				}
				return nil
			}
			created, err := c.Create(t.Context(), appleCreateRequest("node:24"))
			require.Error(t, err)
			require.Zero(t, created)
			require.Equal(t, failure != "foreign", started)
			require.Equal(t, started, deleted)
			require.Nil(t, c.getTimerEntry(id))
			op, err := repo.Pending("container", id)
			require.NoError(t, err)
			require.NotNil(t, op)
			require.Equal(t, "create", op.Kind)
			require.Equal(t, id, op.Token)
		})
	}
}

func TestConstrainedCreationRequiresReadableOwnedInventory(t *testing.T) {
	c, _ := testClient(t, expectCLI(t, inventoryStep("{"), inventoryStep("[]")))
	want := launchConfig{security: sandbox.SecurityPolicy{ReadOnly: true}}
	require.ErrorContains(t, c.verifyLaunch(t.Context(), fixtureID, want, false), "invalid container list")
	require.ErrorIs(t, c.verifyLaunch(t.Context(), fixtureID, want, false), sandbox.ErrNotFound)
}
