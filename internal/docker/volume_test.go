package docker

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"opensbx/internal/database"
	"opensbx/internal/sandbox"

	"github.com/moby/moby/api/types/container"
	"github.com/moby/moby/api/types/mount"
	"github.com/moby/moby/api/types/volume"
	"github.com/stretchr/testify/require"
)

func fixtureVolume(n int) sandbox.VolumeRef {
	return sandbox.VolumeRef{ID: fmt.Sprintf("vol-%032x", n), Token: fmt.Sprintf("%032x", n+100)}
}

func nativeVolume(ref sandbox.VolumeRef) volume.Volume {
	return volume.Volume{Name: volumeName(ref), Driver: "local", Labels: map[string]string{volumeLabel: ref.Token}}
}

func serveJSON(value any) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(value) }
}

func TestDockerVolumeIdentityAndRemoval(t *testing.T) {
	ref := fixtureVolume(1)
	endpoint := "/volumes/" + volumeName(ref)
	for _, tc := range []struct {
		name  string
		drift func(*volume.Volume)
	}{
		{"wrong label", func(v *volume.Volume) { v.Labels[volumeLabel] = "foreign" }},
		{"wrong name", func(v *volume.Volume) { v.Name += "-extra" }},
		{"plugin", func(v *volume.Volume) { v.Driver = "remote" }},
		{"bind", func(v *volume.Volume) { v.Options = map[string]string{"o": "bind"} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, f := newDockerFixture(t)
			f.defaultRuntime = "runc"
			v := nativeVolume(ref)
			tc.drift(&v)
			f.handlers["GET "+endpoint] = serveJSON(v)
			require.ErrorIs(t, c.VerifyVolumeData(t.Context(), ref), sandbox.ErrUnsupported)
			_, err := c.CreateVolumeData(t.Context(), ref, nil)
			require.ErrorIs(t, err, sandbox.ErrUnsupported)
			require.ErrorIs(t, c.RemoveVolumeData(t.Context(), ref), sandbox.ErrUnsupported)
			require.NotContains(t, f.requests, "POST /volumes/create")
			require.NotContains(t, f.requests, "DELETE "+endpoint)
		})
	}
	c, f := newDockerFixture(t)
	ctx := t.Context()
	quota := ref
	quota.SizeMiB = 1
	_, err := c.CreateVolumeData(ctx, quota, nil)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.ErrorIs(t, c.RemoveVolumeData(ctx, sandbox.VolumeRef{ID: "../bad"}), sandbox.ErrInvalidInput)
	require.Empty(t, f.requests)
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	f.defaultRuntime = "runc"
	require.ErrorIs(t, c.VerifyVolumeData(ctx, ref), sandbox.ErrVolumeNotFound)
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
	f.handlers["POST /volumes/create"] = func(w http.ResponseWriter, r *http.Request) {
		var req volume.CreateRequest
		if json.NewDecoder(r.Body).Decode(&req) != nil || req.Driver != "local" || req.Name != volumeName(ref) || req.Labels[volumeLabel] != ref.Token {
			t.Error("volume creation lacks exact name, local driver or token")
		}
		serveJSON(nativeVolume(ref))(w, r)
	}
	capacity, err := c.CreateVolumeData(ctx, ref, nil)
	require.NoError(t, err)
	require.Zero(t, capacity)
	f.handlers["GET "+endpoint] = serveJSON(nativeVolume(ref))
	_, err = c.CreateVolumeData(ctx, ref, nil)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	f.fail["DELETE "+endpoint] = http.StatusConflict
	require.Error(t, c.RemoveVolumeData(ctx, ref))
	f.fail["DELETE "+endpoint] = http.StatusNotFound
	require.NoError(t, c.RemoveVolumeData(ctx, ref))
}

func TestDockerVolumeCreateFailsClosed(t *testing.T) {
	c, f := newDockerFixture(t)
	f.defaultRuntime = "runc"
	src, dst := fixtureVolume(1), fixtureVolume(2)
	ctx := t.Context()
	require.ErrorIs(t, c.VerifyVolumeData(ctx, sandbox.VolumeRef{}), sandbox.ErrInvalidInput)
	_, err := c.CreateVolumeData(ctx, src, &src)
	require.ErrorIs(t, err, sandbox.ErrInvalidInput)
	_, err = c.CreateVolumeData(ctx, dst, &src)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	f.fail["GET /volumes/"+volumeName(src)] = 500
	_, err = c.CreateVolumeData(ctx, dst, &src)
	require.ErrorContains(t, err, "fixture error")
	f.fail["GET /info"] = 500
	_, err = c.CreateVolumeData(ctx, dst, nil)
	require.ErrorContains(t, err, "fixture error")
	require.NotContains(t, f.requests, "POST /volumes/create")
	delete(f.fail, "GET /info")
	f.fail["POST /volumes/create"] = 500
	_, err = c.CreateVolumeData(ctx, dst, nil)
	require.ErrorContains(t, err, "fixture error")
	delete(f.fail, "POST /volumes/create")
	f.handlers["POST /volumes/create"] = serveJSON(nativeVolume(src))
	_, err = c.CreateVolumeData(ctx, dst, nil)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	require.NotContains(t, strings.Join(f.requests, "\n"), "DELETE")
}

func mountedFixture(t *testing.T) (*Client, *dockerAPIFixture, sandbox.ResolvedMount) {
	t.Helper()
	c, f := newDockerFixture(t)
	f.defaultRuntime = "runc"
	f.handlers["GET /images/alpine/json"] = dockerJSON(`{"Id":"sha256:image","Config":{}}`)
	ref := fixtureVolume(1)
	v := database.Volume{ID: ref.ID, Token: ref.Token, Runtime: "docker", Name: "cache"}
	require.NoError(t, c.repo.ReserveVolume(&v))
	require.NoError(t, c.repo.PublishVolume(v))
	f.handlers["GET /volumes/"+volumeName(ref)] = serveJSON(nativeVolume(ref))
	return c, f, sandbox.ResolvedMount{Mount: sandbox.Mount{Volume: v.Name, Destination: "/cache"}, Ref: ref}
}

func TestDockerMountReservationAndDrift(t *testing.T) {
	c, f, m := mountedFixture(t)
	ctx := t.Context()
	req := fixtureCreateRequest(t, "alpine")
	req.Mounts = []sandbox.ResolvedMount{m}
	f.handlers["GET /containers/container-1/json"] = func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		state := "exited"
		if f.running {
			state = "running"
		}
		labels, _ := json.Marshal(f.containerLabels)
		mounts, _ := json.Marshal(f.createHost.Mounts)
		_, _ = fmt.Fprintf(w, `{"Id":"container-1","Config":{"Labels":%s},"State":{"Status":%q,"Running":%t},
			"HostConfig":{"Runtime":"runc","Mounts":%s,"Memory":%d,"NanoCpus":%d},
			"Mounts":[{"Name":%q,"Type":"volume","Driver":"local","Destination":"/cache","RW":true}],"NetworkSettings":{}}`,
			labels, state, f.running, mounts, f.createHost.Memory, f.createHost.NanoCPUs, volumeName(m.Ref))
	}
	created, err := c.Create(ctx, req)
	require.NoError(t, err)
	adoptFixtureCreation(t, ctx, c, created.ID)
	require.Equal(t, []mount.Mount{volumeMount(m.Ref, "/cache", false)}, f.createHost.Mounts)
	require.NoError(t, c.Stop(ctx, created.ID))
	other := fixtureCreateRequest(t, "alpine")
	other.Mounts = req.Mounts
	bounded, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	_, err = c.Create(bounded, other)
	require.ErrorIs(t, err, sandbox.ErrConflict)
	f.handlers["GET /containers/container-1/export"] = dockerJSON("root only")
	var root bytes.Buffer
	_, err = c.ExportRootFS(ctx, created.ID, &root)
	require.NoError(t, err)
	require.Equal(t, "root only", root.String())
	f.fail["GET /volumes/"+volumeName(m.Ref)] = http.StatusNotFound
	_, err = c.ExportRootFS(ctx, created.ID, io.Discard)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	_, err = c.Start(ctx, created.ID)
	require.ErrorIs(t, err, sandbox.ErrUnsupported)
	op, err := c.repo.Pending("docker", created.ID)
	require.NoError(t, err)
	require.NotNil(t, op)
	require.NoError(t, c.recovery.Run(ctx, op.ID))
	require.NoError(t, c.Remove(ctx, created.ID))
	users, err := c.repo.VolumeUsers(m.Ref.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
	require.NotContains(t, f.requests, "DELETE /volumes/"+volumeName(m.Ref))
	require.Equal(t, 1, strings.Count(strings.Join(f.requests, "\n"), "POST /containers/container-1/start"))
}

func TestDockerRefusesUnverifiedMountBeforeStart(t *testing.T) {
	for _, reason := range []string{"declared", "missing", "writable quota", "unconfirmed", "runtime", "reserved path"} {
		t.Run(reason, func(t *testing.T) {
			c, f, m := mountedFixture(t)
			req := fixtureCreateRequest(t, "alpine")
			req.Name = "named"
			req.Mounts = []sandbox.ResolvedMount{m}
			want := sandbox.ErrUnsupported
			switch reason {
			case "declared":
				f.handlers["GET /images/alpine/json"] = dockerJSON(`{"Id":"sha256:image","Config":{"Volumes":{"/cache":{}}}}`)
			case "missing":
				f.fail["GET /volumes/"+volumeName(m.Ref)] = http.StatusNotFound
			case "writable quota":
				req.Security.StorageMiB = 128
			case "runtime":
				f.defaultRuntime = "custom"
			case "reserved path":
				req.Mounts[0].Destination = "/proc"
				want = sandbox.ErrInvalidInput
			}
			_, err := c.Create(t.Context(), req)
			require.ErrorIs(t, err, want)
			require.NotContains(t, f.requests, "POST /containers/container-1/start")
			if reason == "unconfirmed" {
				require.Contains(t, f.requests, "DELETE /containers/container-1")
			} else {
				require.NotContains(t, f.requests, "POST /containers/create")
			}
			users, err := c.repo.VolumeUsers(m.Ref.ID, false)
			require.NoError(t, err)
			require.Empty(t, users)
		})
	}
}

func TestDockerFailedMountRetainsReservationUntilRollback(t *testing.T) {
	c, f, m := mountedFixture(t)
	ctx := t.Context()
	req := fixtureCreateRequest(t, "alpine")
	req.Mounts = []sandbox.ResolvedMount{m}
	f.fail["GET /volumes/"+volumeName(m.Ref)] = http.StatusNotFound
	require.NoError(t, f.db.Exec(`CREATE TRIGGER fail_rollback BEFORE DELETE ON operations BEGIN SELECT RAISE(ABORT,'rollback failed'); END`).Error)
	_, err := c.Create(ctx, req)
	require.ErrorIs(t, err, sandbox.ErrVolumeNotFound)
	require.ErrorContains(t, err, "rollback failed")
	users, err := c.repo.VolumeUsers(m.Ref.ID, false)
	require.NoError(t, err)
	require.Equal(t, []string{req.PublicID}, users)
	ops, err := c.repo.Operations("docker")
	require.NoError(t, err)
	require.Len(t, ops, 1)
	require.NoError(t, f.db.Exec("DROP TRIGGER fail_rollback").Error)
	require.NoError(t, c.recovery.Run(ctx, ops[0].ID))
	users, err = c.repo.VolumeUsers(m.Ref.ID, false)
	require.NoError(t, err)
	require.Empty(t, users)
	require.NotContains(t, f.requests, "POST /containers/create")
}

func TestDockerMountVerificationRequiresReadableAttachmentMetadata(t *testing.T) {
	c, _ := newDockerFixture(t)
	row := fixtureOwner("public", "native", "worker")
	info := container.InspectResponse{
		ID:     row.NativeID,
		Config: &container.Config{Labels: map[string]string{ownerLabel: row.AttemptToken}},
		Mounts: []container.MountPoint{{Name: "other", Type: mount.TypeVolume, Destination: "/cache"}},
	}
	require.ErrorIs(t, verifySecurity(info, *row.Security), sandbox.ErrUnsupported)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, c.verifyOwnerSecurity(ctx, &row, info), context.Canceled)
}

func TestDockerVersionRequiresEffectiveReadOnlyAndNoCopy(t *testing.T) {
	ref := fixtureVolume(1)
	p := sandbox.SecurityPolicy{ReadOnly: true}
	want := volumeMount(ref, "/data", true)
	for _, change := range []func(*container.InspectResponse){
		func(i *container.InspectResponse) { i.Mounts[0].RW = true },
		func(i *container.InspectResponse) { i.Mounts[0].Name = "other" },
		func(i *container.InspectResponse) { i.HostConfig.Mounts[0].VolumeOptions.NoCopy = false },
		func(i *container.InspectResponse) { i.HostConfig.Mounts[0].VolumeOptions.Subpath = "child" },
		func(i *container.InspectResponse) { i.HostConfig.Runtime = "runsc" },
		func(i *container.InspectResponse) { i.Config.Volumes = map[string]struct{}{"/data": {}} },
		func(i *container.InspectResponse) { i.HostConfig.Binds = []string{"/extra:/extra"} },
	} {
		info := container.InspectResponse{
			Config:     &container.Config{},
			HostConfig: &container.HostConfig{Runtime: "runc", ReadonlyRootfs: true, Mounts: []mount.Mount{volumeMount(ref, "/data", true)}},
			Mounts:     []container.MountPoint{{Name: volumeName(ref), Type: mount.TypeVolume, Driver: "local", Destination: "/data"}},
		}
		require.NoError(t, verifySecurity(info, p, want))
		require.ErrorIs(t, verifySecurity(info, p), sandbox.ErrUnsupported)
		change(&info)
		require.ErrorIs(t, verifySecurity(info, p, want), sandbox.ErrUnsupported)
	}
}

func TestDockerVolumeVersionStreamsBetweenStoppedHelpers(t *testing.T) {
	for _, fail := range []string{
		"success", "existing tag", "tag probe", "import", "import transport", "image inspect",
		"source lost", "reader create", "warning", "reader inspect", "writer identity", "mount drift",
		"get", "put", "cleanup",
	} {
		t.Run(fail, func(t *testing.T) {
			c, f := newDockerFixture(t)
			f.defaultRuntime = "runc"
			src, dst := fixtureVolume(1), fixtureVolume(2)
			tag, dstGet := copyTag(dst), "GET /volumes/"+volumeName(dst)
			f.responses = map[string][]int{dstGet: {404}, "GET /images/" + tag + "/json": {404}}
			f.handlers["GET /volumes/"+volumeName(src)] = serveJSON(nativeVolume(src))
			f.handlers[dstGet] = serveJSON(nativeVolume(dst))
			f.handlers["POST /volumes/create"] = serveJSON(nativeVolume(dst))
			f.handlers["POST /images/create"] = func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				data, _ := io.ReadAll(r.Body)
				if q.Get("fromSrc") != "-" || q.Get("repo") != tag || q.Get("fromImage") != "" || !bytes.Equal(data, make([]byte, 1024)) {
					t.Error("expected a local empty image import")
				}
				if fail == "import" {
					_, _ = io.WriteString(w, `{"error":"failed to import"}`)
				}
			}
			f.handlers["GET /images/"+tag+"/json"] = dockerJSON(fmt.Sprintf(`{"Id":"immutable","Config":{"Labels":{%q:%q}}}`, copyLabel, dst.Token))
			f.handlers["DELETE /images/"+tag] = dockerJSON("[]")
			f.handlers["POST /containers/create"] = func(w http.ResponseWriter, r *http.Request) {
				name := r.URL.Query().Get("name")
				var body struct {
					container.Config
					HostConfig container.HostConfig
				}
				if json.NewDecoder(r.Body).Decode(&body) != nil || body.Image != "immutable" || body.Labels[copyLabel] != dst.Token ||
					len(body.HostConfig.Mounts) != 1 || body.HostConfig.Mounts[0].ReadOnly != (name == copyName(dst, true)) {
					t.Error("unsafe volume copy configuration")
				}
				if fail == "warning" {
					_, _ = io.WriteString(w, `{"Id":"created","Warnings":["mount ignored"]}`)
					return
				}
				if fail == "writer identity" && name == copyName(dst, false) {
					_, _ = io.WriteString(w, `{"Id":"foreign"}`)
					return
				}
				_, _ = fmt.Fprintf(w, `{"Id":%q}`, "id-"+name)
			}
			for _, source := range []bool{true, false} {
				name := copyName(dst, source)
				ref := dst
				if source {
					ref = src
					if fail == "mount drift" {
						ref = dst
					}
				}
				f.handlers["GET /containers/"+name+"/json"] = dockerJSON(fmt.Sprintf(`{"Id":%q,"Name":%q,"Image":"immutable",
					"Config":{"Labels":{%q:%q}},"State":{"Status":"created"},
					"HostConfig":{"Runtime":"runc","Mounts":[{"Type":"volume","Source":%q,"Target":"/data","ReadOnly":%t,"VolumeOptions":{"NoCopy":true}}]},
					"Mounts":[{"Type":"volume","Driver":"local","Name":%q,"Destination":"/data","RW":%t}]}`,
					"id-"+name, "/"+name, copyLabel, dst.Token, volumeName(ref), source, volumeName(ref), !source))
				f.handlers["DELETE /containers/id-"+name] = dockerJSON("")
			}
			reader, writer := "id-"+copyName(dst, true), "id-"+copyName(dst, false)
			f.handlers["GET /containers/"+reader+"/archive"] = func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("path") != "/data" {
					t.Error("copy must include directory metadata")
				}
				w.Header().Set("X-Docker-Container-Path-Stat", base64.StdEncoding.EncodeToString([]byte(`{"name":"data"}`)))
				_, _ = io.WriteString(w, "archive bytes")
			}
			put := "PUT /containers/" + writer + "/archive"
			f.handlers[put] = func(w http.ResponseWriter, r *http.Request) {
				b, err := io.ReadAll(r.Body)
				if err != nil || string(b) != "archive bytes" || r.URL.Query().Get("path") != "/" {
					t.Error("archive stream changed")
				}
			}
			switch fail {
			case "existing tag":
				delete(f.responses, "GET /images/"+tag+"/json")
			case "tag probe":
				f.responses["GET /images/"+tag+"/json"] = []int{500}
			case "import transport":
				f.fail["POST /images/create"] = 500
			case "image inspect":
				f.responses["GET /images/"+tag+"/json"] = []int{404, 500}
			case "source lost":
				f.responses["GET /volumes/"+volumeName(src)] = []int{0, 404}
			case "reader create":
				f.fail["POST /containers/create"] = 500
			case "reader inspect":
				f.responses["GET /containers/"+copyName(dst, true)+"/json"] = []int{500}
			case "get":
				f.fail["GET /containers/"+reader+"/archive"] = 500
			case "put":
				f.fail[put] = 500
			case "cleanup":
				f.fail["DELETE /containers/"+reader] = 500
			}
			_, err := c.CreateVolumeData(t.Context(), dst, &src)
			if fail == "success" {
				require.NoError(t, err)
			} else {
				require.Error(t, err)
			}
			if fail == "success" || fail == "put" || fail == "cleanup" {
				require.Contains(t, f.requests, put)
			} else {
				require.NotContains(t, f.requests, put)
			}
			if fail == "existing tag" || fail == "tag probe" {
				require.NotContains(t, f.requests, "POST /images/create")
				require.NotContains(t, strings.Join(f.requests, "\n"), "DELETE")
			} else {
				if fail == "cleanup" {
					// Simulate a new process with only the durable destination
					// reference, after the data itself has already disappeared.
					delete(f.fail, "DELETE /containers/"+reader)
					f.fail[dstGet] = 404
					recovered := &Client{cli: c.cli}
					require.NoError(t, recovered.RemoveVolumeData(t.Context(), dst))
				}
				require.Contains(t, f.requests, "DELETE /containers/"+writer)
				require.Contains(t, f.requests, "DELETE /images/"+tag)
			}
			require.NotContains(t, strings.Join(f.requests, "\n"), "/start")
		})
	}
}

func TestDockerVolumeCleanupRefusesForeignCopyResources(t *testing.T) {
	c, f := newDockerFixture(t)
	ref := fixtureVolume(1)
	helper := copyName(ref, true)
	key := "GET /containers/" + helper + "/json"
	f.handlers[key] = dockerJSON(fmt.Sprintf(`{"Id":"foreign","Name":%q,"Config":{}}`, "/"+helper))
	require.ErrorContains(t, c.RemoveVolumeData(t.Context(), ref), "ownership")
	delete(f.handlers, key)
	f.handlers["GET /images/"+copyTag(ref)+"/json"] = dockerJSON(`{"Id":"foreign","Config":{}}`)
	require.ErrorContains(t, c.RemoveVolumeData(t.Context(), ref), "ownership")
	require.NotContains(t, strings.Join(f.requests, "\n"), "DELETE")
}
